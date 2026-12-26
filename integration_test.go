//go:build integration

package adapters_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
	"github.com/capyvara/unity-accelerator-adapters/internal/webdav"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, bin string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, stderr.Bytes())
	}
	return out
}

// Wait for the child to confirm its own listener. A successful port probe
// alone could send test writes to a different process.
func start(t *testing.T, ready string, bin string, args ...string) string {
	t.Helper()
	log, err := os.CreateTemp(".", "child-*.log")
	check(t, err)
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = log, log
	err = cmd.Start()
	log.Close()
	check(t, err)
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	})
	re := regexp.MustCompile(ready)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		output, err := os.ReadFile(log.Name())
		check(t, err)
		if match := re.Find(output); match != nil {
			return string(match)
		}
		select {
		case <-done:
			t.Fatalf("%s exited: %s", bin, output)
		case <-time.After(25 * time.Millisecond):
		}
	}
	output, _ := os.ReadFile(log.Name())
	t.Fatalf("%s never became ready: %s", bin, output)
	return ""
}

func localServer(t *testing.T) (dir, cli, adapter, addr, port string) {
	t.Helper()
	t.Setenv("ACCELERATOR_WEBDAV_TOKEN", "")
	root, err := os.Getwd()
	check(t, err)
	cli = os.Getenv("ACCELERATOR_BIN")
	if cli == "" {
		cli = filepath.Join(root, ".local/accelerator-1.6.19/unity-accelerator")
	}
	if _, err := os.Stat(cli); err != nil || !filepath.IsAbs(cli) {
		t.Fatal("run mise run setup-macos or set ACCELERATOR_BIN to an absolute file path")
	}
	adapter = filepath.Join(root, ".local/unity-accelerator-webdav")
	cfg, err := os.ReadFile("accelerator.local.json")
	check(t, err)
	dir, err = os.MkdirTemp(filepath.Join(root, ".local"), "it-")
	check(t, err)
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	t.Chdir(dir)
	check(t, os.WriteFile("unity-accelerator.cfg", cfg, 0600))
	// Accelerator treats port zero as its default (10080/8080). Ask the OS
	// for two distinct ports and verify the child's own startup message.
	rpc, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err)
	web, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		rpc.Close()
		t.Fatal(err)
	}
	addr = rpc.Addr().String()
	port = strconv.Itoa(rpc.Addr().(*net.TCPAddr).Port)
	webPort := strconv.Itoa(web.Addr().(*net.TCPAddr).Port)
	rpc.Close()
	web.Close()
	start(t, regexp.QuoteMeta("protobuf://"+addr)+`\b`, cli, "tool", "wrun", "--persist", dir, "--log-stdout", "--protobuf-port", port, "--http-port", webPort)
	version := run(t, cli, "cache", "info", addr)
	if !bytes.Contains(version, []byte("v1.6.19+g101b198b")) {
		t.Fatalf("unexpected Accelerator: %s", version)
	}
	t.Logf("Accelerator %s %s", addr, bytes.TrimSpace(version))

	return
}

func TestIntegration(t *testing.T) {
	dir, cli, adapter, addr, port := localServer(t)
	t.Run("lfs", func(t *testing.T) { exerciseFilter(t, filepath.Join(filepath.Dir(adapter), "filter-test"), addr) })
	t.Run("concurrent-fills", func(t *testing.T) { exerciseWriters(t, addr) })
	a := accelerator.New(addr, "sccache-prototype", 1, 20*time.Second)
	t.Cleanup(a.Close)
	if err := a.Get(t.Context(), "/missing", nil); !errors.Is(err, accelerator.ErrMiss) {
		t.Fatalf("missing key: %v", err)
	}
	for _, n := range []int{1, accelerator.ChunkSize - 1, accelerator.ChunkSize, accelerator.ChunkSize + 1, accelerator.ChunkSize * 2, accelerator.ChunkSize*3 + 7} {
		key := fmt.Sprintf("/binary/%d", n)
		data := make([]byte, n)
		for i := range data {
			data[i] = byte(i*37 + i/127)
		}
		check(t, a.Put(t.Context(), key, int64(n), bytes.NewReader(data)))
		if got := run(t, cli, "cache", "get", addr, a.Namespace, key); !bytes.Equal(got, data) {
			t.Fatalf("CLI read mismatch for %d bytes", n)
		}
		check(t, os.WriteFile("fixture", data, 0600))
		run(t, cli, "cache", "put", addr, a.Namespace, key+"-cli", "fixture")
		size, err := a.Head(t.Context(), key+"-cli")
		check(t, err)
		if size != uint64(n) {
			t.Fatal("HEAD size mismatch")
		}
		var out bytes.Buffer
		err = a.Get(t.Context(), key+"-cli", func(uint64) (io.Writer, error) { return &out, nil })
		got := out.Bytes()
		check(t, err)
		if !bytes.Equal(got, data) {
			t.Fatalf("Go read mismatch for %d bytes", n)
		}
		t.Logf("Go ↔ Unity CLI: %d bytes", n)
	}

	if a.Opened.Load() != 1 || a.Reused.Load() < 18 {
		t.Fatalf("expected one persistent socket, opened=%d reused=%d", a.Opened.Load(), a.Reused.Load())
	}
	t.Run("concurrency", func(t *testing.T) { exercisePool(t, adapter, port) })
	t.Run("stream", func(t *testing.T) {
		endpoint := start(t, `http://127\.0\.0\.1:[0-9]+`, adapter, "-port", "0", "-accelerator-port", port)
		const size = 65 << 20
		want := sha256.New()
		req, err := http.NewRequestWithContext(t.Context(), "PUT", endpoint+"/large", io.TeeReader(io.LimitReader(pattern{}, size), want))
		check(t, err)
		req.ContentLength = size
		client := http.Client{Timeout: 45 * time.Second}
		resp, err := client.Do(req)
		check(t, err)
		resp.Body.Close()
		if resp.StatusCode != 201 {
			t.Fatal(resp.Status)
		}
		resp, err = client.Get(endpoint + "/large")
		check(t, err)
		defer resp.Body.Close()
		got := sha256.New()
		n, err := io.Copy(got, resp.Body)
		check(t, err)
		if resp.StatusCode != 200 || n != size || !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
			t.Fatal("large transfer mismatch")
		}
		t.Logf("verified %d bytes over HTTP", n)
	})

	// Keep compilation inputs identical, including the absolute output path.
	check(t, os.WriteFile("sample.cpp", []byte("int twice(int n) { return n * 2; }\n"), 0600))
	compiler, err := exec.LookPath("clang++")
	check(t, err)
	configureCache(t, dir)
	var original []byte
	for _, phase := range []string{"cold", "restore"} {
		ok := t.Run(phase, func(t *testing.T) {
			endpoint := startPhase(t, dir, phase, adapter, port)
			defer run(t, "sccache", "--stop-server")
			run(t, "sccache", compiler, "-c", "sample.cpp", "-o", "sample.o")
			stats := readStats(t, 1, phase == "cold")
			snapshot := adapterStats(t, endpoint)
			if (phase == "cold" && snapshot.Puts == 0) || (phase == "restore" && snapshot.Hits == 0) {
				t.Fatal(snapshot)
			}
			object, err := os.ReadFile("sample.o")
			check(t, err)
			if len(object) == 0 {
				t.Fatal("empty object")
			}
			t.Logf("%s: %d bytes, compilations=%d, disk misses=%d, WebDAV writes=%d hits=%d", endpoint, len(object), stats.Compilations, stats.Levels[0].Misses, stats.Levels[1].Writes, stats.Levels[1].Hits)
			if phase == "cold" {
				if stats.Compilations != 1 || stats.Levels[1].Writes != 1 || stats.Levels[1].Misses != 1 {
					t.Fatalf("expected cold write: %+v", stats)
				}
				original = object
				check(t, os.Remove("sample.o"))
			} else {
				if stats.Compilations != 0 || stats.Hits.Counts["C/C++"] != 1 || stats.Levels[1].Hits != 1 {
					t.Fatalf("expected compiler and remote hits: %+v", stats)
				}
				if !bytes.Equal(original, object) {
					t.Fatal("restored object differs")
				}
				t.Log("restored object matches byte for byte")
			}
		})
		if !ok {
			return
		}
	}
	t.Run("outage", func(t *testing.T) {
		testOutage(t, dir, adapter, compiler)
	})
}

// A remote outage should still allow compilation and a subsequent disk hit
// with a disk-first policy. Break just this test's backend connection.
func testOutage(t *testing.T, dir, adapter, compiler string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	check(t, err)
	t.Setenv("SCCACHE_MULTILEVEL_WRITE_ERROR_POLICY", "l0")
	t.Setenv("SCCACHE_SKIP_CACHE_CHECK", "true")
	startPhase(t, dir, "outage", adapter, port)
	defer run(t, "sccache", "--stop-server")
	var original []byte
	for i := range 2 {
		run(t, "sccache", compiler, "-c", "sample.cpp", "-o", "outage.o")
		got, err := os.ReadFile("outage.o")
		check(t, err)
		if len(got) == 0 || (i == 1 && !bytes.Equal(original, got)) {
			t.Fatal("outage changed compiler output")
		}
		original = got
		check(t, os.Remove("outage.o"))
	}
	var result struct{ Stats cacheStats }
	deadline := time.Now().Add(5 * time.Second)
	for {
		check(t, json.Unmarshal(run(t, "sccache", "--show-stats", "--stats-format=json"), &result))
		s := result.Stats
		if len(s.Levels) != 2 || s.Compilations != 1 || s.Levels[0].Hits != 1 {
			t.Fatalf("expected a compile followed by a disk hit: %+v", s)
		}
		if s.Levels[1].Failures > 0 {
			t.Logf("unreachable Accelerator: %+v", s)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no remote write failure reported: %+v", s)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type cacheStats struct {
	Compilations int
	Hits         struct{ Counts map[string]int } `json:"cache_hits"`
	Levels       []struct {
		Name                 string
		Hits, Misses, Writes int
		Failures             int `json:"write_failures"`
	} `json:"multi_level"`
}

func readStats(t *testing.T, total int, waitForWrite bool) cacheStats {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var result struct {
			Version string
			Stats   cacheStats
		}
		check(t, json.Unmarshal(run(t, "sccache", "--show-stats", "--stats-format=json"), &result))
		s := result.Stats
		if result.Version != "0.21.0" || len(s.Levels) != 2 || s.Levels[0].Name != "L0 (disk)" || s.Levels[1].Name != "L1 (webdav)" || s.Levels[0].Misses != total || s.Levels[1].Failures != 0 {
			t.Fatalf("unexpected sccache statistics: %+v", result)
		}
		if !waitForWrite || s.Levels[1].Writes >= total || time.Now().After(deadline) {
			return s
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type pattern struct{}

func (pattern) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = byte(i * 17)
	}
	return len(b), nil
}

func configureCache(t *testing.T, dir string) {
	t.Helper()
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		if strings.HasPrefix(k, "SCCACHE_") {
			t.Setenv(k, "")
			check(t, os.Unsetenv(k))
		}
	}
	t.Setenv("SCCACHE_CONF", filepath.Join(dir, "empty-config"))
	t.Setenv("SCCACHE_MULTILEVEL_CHAIN", "disk,webdav")
	t.Setenv("SCCACHE_WEBDAV_DISABLE_CREATE_DIR", "true")
	t.Setenv("SCCACHE_WEBDAV_KEY_PREFIX", filepath.Base(dir)+"/")

	t.Setenv("ACCELERATOR_WEBDAV_TOKEN", "isolated-test")
	t.Setenv("SCCACHE_WEBDAV_TOKEN", os.Getenv("ACCELERATOR_WEBDAV_TOKEN"))
}

func startPhase(t *testing.T, dir, phase, adapter, port string) string {
	t.Helper()
	endpoint := start(t, `http://127\.0\.0\.1:[0-9]+`, adapter, "-port", "0", "-accelerator-port", port)
	t.Setenv("SCCACHE_WEBDAV_ENDPOINT", endpoint)
	t.Setenv("SCCACHE_SERVER_UDS", filepath.Join(dir, phase+".sock"))
	t.Setenv("SCCACHE_DIR", filepath.Join(dir, phase))
	run(t, "sccache", "--start-server")

	return endpoint
}

func adapterStats(t *testing.T, endpoint string) webdav.Stats {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", endpoint+"/-/stats", nil)
	check(t, err)
	req.Header.Set("Authorization", "Bearer "+os.Getenv("ACCELERATOR_WEBDAV_TOKEN"))
	client := http.Client{Timeout: 5 * time.Second}
	res, err := client.Do(req)
	check(t, err)
	defer res.Body.Close()
	var snapshot webdav.Stats
	check(t, json.NewDecoder(res.Body).Decode(&snapshot))
	if snapshot.Errors != 0 || snapshot.Rejected != 0 {
		t.Fatalf("adapter failures: %+v", snapshot)
	}
	return snapshot
}

// Concurrent clients reuse the same small pool, including misses immediately
// followed by chunked writes. No handler may consume another key's response.
func exercisePool(t *testing.T, adapter, port string) {
	endpoint := start(t, `http://127\.0\.0\.1:[0-9]+`, adapter, "-port", "0", "-accelerator-port", port, "-concurrency", "4")
	client := http.Client{Timeout: 20 * time.Second}
	t.Run("parallel", func(t *testing.T) {
		for i := range 12 {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				for j := range 4 {
					url := fmt.Sprintf("%s/test/%d/%d", endpoint, i, j)
					data := bytes.Repeat([]byte{byte(i), byte(j), 0, 255}, (j+1)*accelerator.ChunkSize/4+1)
					for _, step := range []struct {
						verb   string
						status int
					}{{"GET", 404}, {"PUT", 201}, {"HEAD", 200}, {"GET", 200}} {
						var src io.Reader
						if step.verb == "PUT" {
							src = bytes.NewReader(data)
						}
						req, err := http.NewRequestWithContext(t.Context(), step.verb, url, src)
						check(t, err)
						res, err := client.Do(req)
						check(t, err)
						got, err := io.ReadAll(res.Body)
						res.Body.Close()
						check(t, err)
						if res.StatusCode != step.status {
							t.Fatalf("%s %s", step.verb, res.Status)
						}
						if step.status == 200 && (res.ContentLength != int64(len(data)) || (step.verb == "GET" && !bytes.Equal(data, got))) {
							t.Fatal("wrong object")
						}
					}
				}
			})
		}
	})
	a := adapterStats(t, endpoint)
	if a.Connections > 4 || a.Puts != 48 || a.Hits != 48 || a.Misses != 48 || a.ReadBytes != a.WrittenBytes || a.Reuses < 188 {
		t.Fatalf("pool statistics %+v", a)
	}
	t.Logf("concurrent HTTP requests: %+v", a)
}
