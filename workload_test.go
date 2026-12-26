//go:build integration

package adapters_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type unit struct {
	source string
	bytes  int64
}

func setting(t *testing.T, name string, fallback int) int {
	t.Helper()
	if os.Getenv(name) == "" {
		return fallback
	}
	v, err := strconv.Atoi(os.Getenv(name))
	if err != nil || v < 1 {
		t.Fatalf("invalid %s", name)
	}
	return v
}

// Size strata keep tiny glue files and large generated methods in the sample.
// Tie-breaking by path makes the selection repeatable for a fixed build.
func sample(units []unit, n int) []unit {
	slices.SortFunc(units, func(a, b unit) int {
		if d := cmp.Compare(a.bytes, b.bytes); d != 0 {
			return d
		}
		return strings.Compare(a.source, b.source)
	})
	if n >= len(units) {
		return units
	}
	if n == 1 {
		return units[len(units)/2 : len(units)/2+1]
	}
	selected := make([]unit, n)
	for i := range selected {
		selected[i] = units[i*(len(units)-1)/(n-1)]
	}
	return selected
}

func TestUnityWorkload(t *testing.T) {
	project := os.Getenv("UNITY_PROJECT")
	if project == "" {
		t.Skip("set UNITY_PROJECT to a Unity project built for macOS with IL2CPP")
	}
	project, err := filepath.Abs(project)
	check(t, err)
	root := filepath.Join(project, "Library/Bee/artifacts/MacStandalonePlayerBuildProgram/il2cppOutput/cpp")
	entries, err := os.ReadDir(root)
	check(t, err)
	var units []unit
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".cpp") {
			continue
		}
		info, err := e.Info()
		check(t, err)
		units = append(units, unit{filepath.Join(root, e.Name()), info.Size()})
	}
	total := len(units)
	if total == 0 {
		t.Fatal("no generated C++ translation units")
	}
	units = sample(units, setting(t, "WORKLOAD_SAMPLE", 128))
	jobs := setting(t, "WORKLOAD_JOBS", 8)
	if jobs > 32 {
		t.Fatal("WORKLOAD_JOBS must be at most 32")
	}
	compiler, err := exec.LookPath("clang++")
	check(t, err)
	args := compilerFlags(t, project, root)
	var bytes int64
	for _, u := range units {
		bytes += u.bytes
	}
	t.Logf("%d/%d units, %d source bytes, %d jobs, largest %s (%d bytes)", len(units), total, bytes, jobs, filepath.Base(units[len(units)-1].source), units[len(units)-1].bytes)

	dir, _, adapter, _, port := localServer(t)
	configureCache(t, dir)
	// Use a disk-first write policy. Wait for the asynchronous remote
	// writes in readStats before discarding the first daemon.
	t.Setenv("SCCACHE_MULTILEVEL_WRITE_ERROR_POLICY", "l0")
	t.Setenv("SCCACHE_SKIP_CACHE_CHECK", "true")
	t.Setenv("SCCACHE_IDLE_TIMEOUT", "0")
	var reference string
	for _, phase := range []string{"cold", "restore"} {
		if !t.Run(phase, func(t *testing.T) {
			endpoint := startPhase(t, dir, phase, adapter, port)
			defer run(t, "sccache", "--stop-server")
			start := time.Now()
			check(t, compileBatch(t.Context(), jobs, compiler, args, units))
			s := readStats(t, len(units), phase == "cold")
			elapsed := time.Since(start)
			a := adapterStats(t, endpoint)
			t.Logf("elapsed=%v compilations=%d disk_misses=%d webdav_hits=%d webdav_writes=%d adapter=%+v",
				elapsed.Round(time.Millisecond), s.Compilations, s.Levels[0].Misses, s.Levels[1].Hits, s.Levels[1].Writes, a)
			if phase == "cold" {
				if a.Puts != uint64(len(units)) || s.Compilations != len(units) || s.Levels[1].Writes != len(units) || s.Levels[1].Misses != len(units) {
					t.Fatalf("cold cache mismatch: %+v", s)
				}
			} else if a.Hits != uint64(len(units)) || s.Compilations != 0 || s.Hits.Counts["C/C++"] != len(units) || s.Levels[1].Hits != len(units) {
				t.Fatalf("restore mismatch: %+v", s)
			}
			if len(units) > 8 && a.Reuses == 0 {
				t.Fatal("connection pool invariant failed")
			}
			digest := sha256.New()
			var objectBytes int64
			for i := range units {
				path := objectPath(i)
				f, err := os.Open(path)
				check(t, err)
				hash := sha256.New()
				n, err := io.Copy(hash, f)
				f.Close()
				check(t, err)
				if n == 0 {
					t.Fatal("empty object", path)
				}
				digest.Write(hash.Sum(nil))
				objectBytes += n
				check(t, os.Remove(path))
			}
			sum := hex.EncodeToString(digest.Sum(nil))
			t.Logf("%d object bytes, digest of ordered object hashes %s", objectBytes, sum)
			if phase == "cold" {
				reference = sum
			} else if reference != sum {
				t.Fatal("restored objects differ")
			}
		}) {
			return
		}
	}
}

func objectPath(i int) string { return fmt.Sprintf("unit-%05d.o", i) }

func compileBatch(ctx context.Context, jobs int, compiler string, flags []string, units []unit) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan int, len(units))
	for i := range units {
		work <- i
	}
	close(work)
	var group sync.WaitGroup
	failed := make(chan error, 1)
	for range jobs {
		group.Go(func() {
			for i := range work {
				if ctx.Err() != nil {
					return
				}
				args := append([]string{compiler}, flags...)
				args = append(args, "-c", units[i].source, "-o", objectPath(i))
				cmd := exec.CommandContext(ctx, "sccache", args...)
				if out, err := cmd.CombinedOutput(); err != nil {
					select {
					case failed <- fmt.Errorf("%s: %w\n%.3000s", filepath.Base(units[i].source), err, out):
						cancel()
					default:
					}
					return
				}
			}
		})
	}
	group.Wait()
	select {
	case err := <-failed:
		return err
	default:
		return ctx.Err()
	}
}

// Only consume generated sources and known Unity include paths. Don't execute
// commands recorded in Bee's graph or reuse its object and dependency paths.
func compilerFlags(t *testing.T, project, root string) []string {
	t.Helper()
	version, err := os.ReadFile(filepath.Join(project, "ProjectSettings/ProjectVersion.txt"))
	check(t, err)
	line, _, _ := strings.Cut(string(version), "\n")
	editor := strings.TrimSpace(strings.TrimPrefix(line, "m_EditorVersion:"))
	if editor == "" || filepath.Base(editor) != editor || strings.HasPrefix(editor, ".") {
		t.Fatal("invalid Unity editor version")
	}
	contents := filepath.Join("/Applications/Unity/Hub/Editor", editor, "Unity.app/Contents")
	dir := filepath.Join(contents, "Resources/Scripting/il2cpp")
	// Use macOS arm64 codegen options. Generated units include
	// pch-cpp.hpp directly, so the replay needs no build-specific PCH file.
	flags := []string{
		"-std=c++17", "-stdlib=libc++", "-arch", "arm64", "-mmacosx-version-min=11.0",
		"-fvisibility=hidden", "-fexceptions", "-frtti", "-g", "-O3", "-fno-strict-overflow",
		"-ffunction-sections", "-fdata-sections", "-pipe", "-DBASELIB_INLINE_NAMESPACE=il2cpp_baselib",
		"-DIL2CPP_MONO_DEBUGGER_DISABLED", "-DRUNTIME_IL2CPP", "-DTARGET_ARM64",
		"-DIL2CPP_ENABLE_WRITE_BARRIERS=1", "-DIL2CPP_INCREMENTAL_TIME_SLICE=3",
		"-DHAVE_BDWGC_GC", "-DNDEBUG", "-I" + root,
	}
	for _, path := range []string{
		"libil2cpp/pch", "libil2cpp", "external/baselib/Include",
		"libil2cpp/os/ClassLibraryPAL/brotli/include", "external/baselib/Platforms/OSX/Include",
	} {
		inc := filepath.Join(dir, path)
		if _, err := os.Stat(inc); err != nil {
			t.Fatal(err)
		}
		flags = append(flags, "-I"+inc)
	}
	return flags
}
