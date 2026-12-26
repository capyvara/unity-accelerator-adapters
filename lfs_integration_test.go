//go:build integration

package adapters_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
)

func exerciseFilter(t *testing.T, binary, addr string) {
	t.Chdir(t.TempDir())
	work, err := os.Getwd()
	check(t, err)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	run(t, "git", "init", "-q")
	run(t, "git", "lfs", "install", "--local", "--skip-repo")
	var downloads, batches atomic.Int32
	var size atomic.Int64
	var deny atomic.Bool
	var direct atomic.Value
	direct.Store("https://github-cloud.githubusercontent.com")
	marker := strings.Repeat("abcdef12", 8)
	digest := func(n int64) string {
		h := sha256.New()
		io.CopyN(h, pattern{}, n)
		return fmt.Sprintf("%x", h.Sum(nil))
	}
	query := "?repo_id=123&X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=" + marker + "&test=a%2Fb%3D"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := size.Load()
		if r.Method == "POST" && r.URL.Path == "/sample.git/info/lfs/objects/batch" {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "fixture" || pass != "synthetic-secret" {
				w.Header().Set("WWW-Authenticate", "Basic realm=\"fixture\"")
				w.WriteHeader(401)
				return
			}
			batches.Add(1)
			oid := digest(n)
			w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
			fmt.Fprintf(w, `{"transfer":"basic","objects":[{"oid":"%s","size":%d,"actions":{"download":{"href":"%s/a/b/c/d/1/%s%s"}}}]}`, oid, n, direct.Load(), oid, query)
			return
		}
		if r.Method != "GET" || !strings.HasSuffix(r.RequestURI, query) || r.Header.Get("Authorization") != "" {
			t.Error("unexpected upstream request")
			w.WriteHeader(400)
			return
		}
		downloads.Add(1)
		if deny.Load() {
			http.Error(w, marker, 403)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(n))
		io.CopyN(w, pattern{}, n)
	}))
	defer srv.Close()
	t.Setenv("TEST_OBJECT_SERVER", srv.Listener.Addr().String())
	origin := srv.URL + "/sample.git"
	run(t, "git", "remote", "add", "origin", origin)
	run(t, "git", "config", "credential.helper", "!f() { echo username=fixture; echo password=synthetic-secret; }; f")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	run(t, "git", "config", "lfs.transfer.maxretries", "1")
	configure := func(backend string) {
		run(t, "git", "config", "filter.lfs.process", fmt.Sprintf("'%s' -origin %s -repo-id 123 -namespace filter-test -accelerator %s -work '%s'", binary, origin, backend, work))
	}
	configure(addr)
	check(t, os.WriteFile(".gitattributes", []byte("*.bin filter=lfs -text\n"), 0600))
	setup := func(n int64) string {
		size.Store(n)
		oid := digest(n)
		pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, n)
		check(t, os.WriteFile("pointer", []byte(pointer), 0600))
		id := strings.TrimSpace(string(run(t, "git", "hash-object", "-w", "pointer")))
		run(t, "git", "update-index", "--add", "--cacheinfo", "100644,"+id+",sample.bin")
		return oid
	}
	checkout := func(mirror string, success bool) string {
		t.Helper()
		run(t, "git", "config", "lfs.storage", filepath.Join(work, mirror))
		cmd := exec.CommandContext(t.Context(), "git", "checkout-index", "--force", "--", "sample.bin")
		data, err := cmd.CombinedOutput()
		if bytes.Contains(data, []byte(marker)) || bytes.Contains(data, []byte("synthetic-secret")) {
			t.Fatal("signed query leaked")
		}
		if (err == nil) != success {
			t.Fatalf("checkout result %v, diagnostics %s", err, data)
		}
		entries, e := os.ReadDir(mirror)
		check(t, e)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".filter-") || entry.Name() == "logs" {
				t.Fatal("filter residue")
			}
		}
		return string(data)
	}
	for _, n := range []int64{68, 60<<10 - 1, 60 << 10, 60<<10 + 1, 64 << 10, 1 << 20, 65 << 20, 256 << 20} {
		oid := setup(n)
		before := downloads.Load()
		for i, mirror := range []string{"first", "second", "second"} {
			start := time.Now()
			log := checkout(mirror, true)
			t.Logf("%d pass %d in %v %s", n, i, time.Since(start), log)
			f, e := os.Open("sample.bin")
			check(t, e)
			h := sha256.New()
			got, e := io.Copy(h, f)
			f.Close()
			check(t, e)
			if got != n || fmt.Sprintf("%x", h.Sum(nil)) != oid || downloads.Load() != before+1 {
				t.Fatal("wrong materialization or extra upstream download")
			}
			if i == 1 && !strings.Contains(log, "hit=1") {
				t.Fatal("no shared hit")
			}
			if i == 2 && strings.Contains(log, "hit=1") {
				t.Fatal("local mirror bypassed")
			}
			check(t, os.Remove("sample.bin"))
		}
	}
	if batches.Load() != 16 {
		t.Fatalf("expected two batches per object, got %d", batches.Load())
	}
	// A corrupt response must force a complete retry, including when Git LFS
	// has an incomplete file and asks for a byte range.
	oid := setup(1<<20 + 1)
	cache := accelerator.New(addr, "filter-test", 1, 5*time.Second)
	defer cache.Close()
	check(t, cache.Put(t.Context(), "/v1/123/"+oid, size.Load(), bytes.NewReader(make([]byte, size.Load()))))
	if log := checkout("corrupt", true); !strings.Contains(log, "corrupt=1") || !strings.Contains(log, "direct=1") {
		t.Fatalf("no direct recovery %s", log)
	}
	check(t, os.Remove("sample.bin"))
	configure("127.0.0.1:0")
	setup(70)
	if log := checkout("offline", true); !strings.Contains(log, "read_error=1") || !strings.Contains(log, "direct=1") {
		t.Fatalf("failed outage fallback %s", log)
	}
	check(t, os.Remove("sample.bin"))
	configure(addr)
	deny.Store(true)
	setup(69)
	if log := checkout("failed", false); !strings.Contains(log, "upstream_403=") {
		t.Fatalf("missing denial diagnostic %s", log)
	}
	// Unmatched action hosts stay direct. Also exercise the no-rewrite
	// path with two remotes. Neither may expose Git LFS diagnostics.
	for _, mode := range []string{"host", "multiple"} {
		if mode == "multiple" {
			run(t, "git", "remote", "add", "other", srv.URL+"/other.git")
		}
		for i, host := range []string{srv.URL, "https://" + srv.Listener.Addr().String(), "http://127.0.0.1:1"} {
			direct.Store(host)
			log := checkout(fmt.Sprintf("%s-%d", mode, i), false)
			if strings.Contains(log, "startup_ms=") != (mode == "host") {
				t.Fatal("unexpected filter activation")
			}
		}
	}
}

// Three independent uploaders can race after the same cold miss. Pause all
// writers after the first chunk and interrupt one. No partial bytes may be
// visible to a reader and a subsequent fresh client must get the whole object.
func exerciseWriters(t *testing.T, addr string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	data := bytes.Repeat([]byte("abc123"), 1<<19)
	key := fmt.Sprintf("/v1/123/%x", sha256.Sum256(data))
	const ns = "race-test"
	first := accelerator.ChunkSize
	var writers []*io.PipeWriter
	results := make(chan error, 3)
	for range 3 {
		reader, writer := io.Pipe()
		t.Cleanup(func() { writer.Close() })
		writers = append(writers, writer)
		go func() {
			cache := accelerator.New(addr, ns, 1, 10*time.Second)
			defer cache.Close()
			err := cache.Put(ctx, key, int64(len(data)), reader)
			reader.CloseWithError(err)
			results <- err
		}()
		// The first byte of chunk two is requested only after frame one is sent.
		_, err := writer.Write(data[:first+1])
		check(t, err)
	}
	view := accelerator.New(addr, ns, 1, 5*time.Second)
	defer view.Close()
	if err := view.Get(ctx, key, func(uint64) (io.Writer, error) { return io.Discard, nil }); !errors.Is(err, accelerator.ErrMiss) {
		t.Fatal("early publication", err)
	}
	writers[0].Close()
	if err := <-results; !errors.Is(err, accelerator.ErrUpload) {
		t.Fatalf("interrupted PUT: %v", err)
	}
	for _, writer := range writers[1:] {
		go func() { writer.Write(data[first+1:]); writer.Close() }()
	}
	successes := 0
	for range 2 {
		if err := <-results; err == nil {
			successes++
		} else if !errors.Is(err, accelerator.ErrSuperseded) {
			t.Fatal(err)
		}
	}
	if successes == 0 {
		t.Fatal("no confirmed write")
	}
	fresh := accelerator.New(addr, ns, 1, 5*time.Second)
	defer fresh.Close()
	var out bytes.Buffer
	check(t, fresh.Get(ctx, key, func(uint64) (io.Writer, error) { return &out, nil }))
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatal("concurrent fill mismatch")
	}
}
