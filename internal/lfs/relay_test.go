package lfs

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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
)

type memory struct {
	sync.Mutex
	data              []byte
	reads, puts       int
	failure, writeErr error
	partial, stall    bool
}

func (m *memory) Get(ctx context.Context, key string, begin accelerator.BeginObject) error {
	m.Lock()
	defer m.Unlock()
	m.reads++
	if m.failure != nil {
		return m.failure
	}
	if m.data == nil {
		return accelerator.ErrMiss
	}
	dst, err := begin(uint64(len(m.data)))
	if err != nil {
		return err
	}
	if m.partial {
		dst.Write(m.data[:len(m.data)/2])
		return io.ErrUnexpectedEOF
	}
	_, err = dst.Write(m.data)
	return err
}

func (m *memory) Head(ctx context.Context, key string) (uint64, error) {
	m.Lock()
	defer m.Unlock()
	if m.data == nil {
		return 0, accelerator.ErrMiss
	}
	return uint64(len(m.data)), nil
}

func (m *memory) Put(ctx context.Context, key string, n int64, src io.Reader) error {
	if m.stall {
		<-ctx.Done()
		return ctx.Err()
	}
	m.Lock()
	defer m.Unlock()
	m.puts++
	if m.writeErr != nil {
		return m.writeErr
	}
	var err error
	m.data, err = io.ReadAll(src)
	return err
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

const payload = "a test object with a digest"

func fixture(t *testing.T, m *memory) (*Relay, string, *atomic.Int32) {
	t.Helper()
	r := New(m, m, "123", "127.0.0.1:12345", t.TempDir())
	count := new(atomic.Int32)
	path := fmt.Sprintf("a/b/c/d/1/%x?repo_id=123&X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=%s&test=a%%2Bb%%2Fc", sha256.Sum256([]byte(payload)), strings.Repeat("a", 64))
	r.Client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://"+ObjectHost+"/"+path || req.Method != "GET" || len(req.Header) != 1 || req.Header.Get("Accept-Encoding") != "identity" {
			t.Error("changed signed request or leaked headers")
		}
		count.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), ContentLength: -1}, nil
	})
	return r, r.URL() + path, count
}

func request(target string) *http.Request {
	req := httptest.NewRequest("GET", target, nil)
	req.URL.Scheme = ""
	req.URL.Host = ""
	return req
}

func TestScope(t *testing.T) {
	m := &memory{}
	r, target, count := fixture(t, m)
	defer r.Close()
	for _, change := range []func(*http.Request){
		func(q *http.Request) { q.Method = "PUT" },
		func(q *http.Request) { q.Host = "other" },
		func(q *http.Request) { q.URL.Path += "/other" },
		func(q *http.Request) { q.URL.Path = strings.Replace(q.URL.Path, "/a/", "/../", 1) },
		func(q *http.Request) { q.URL.Path = strings.Replace(q.URL.Path, r.prefix, "/other/", 1) },
		func(q *http.Request) { q.URL.RawQuery += "&repo_id=123" },
		func(q *http.Request) { q.URL.RawQuery += "&Repo_ID=123" },
		func(q *http.Request) { q.URL.RawQuery = strings.Replace(q.URL.RawQuery, "123", "321", 1) },
		func(q *http.Request) { q.URL.RawQuery = "" }, func(q *http.Request) { q.URL.Scheme = "https" },
		func(q *http.Request) { q.Header.Set("Cookie", "x") }, func(q *http.Request) { q.Header.Set("Authorization", "x") },
		func(q *http.Request) { q.Header.Set("Proxy-Authorization", "x") }, func(q *http.Request) { q.Header.Set("Range", "bytes=1-2,3-4") },
	} {
		req := request(target)
		change(req)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 403 {
			t.Error("unsafe request accepted")
		}
	}
	if count.Load() != 0 || m.reads != 0 {
		t.Fatal("invalid request touched backend")
	}
}

func TestRelay(t *testing.T) {
	for _, mode := range []string{"cold", "warm", "refused", "capacity", "no disk", "denied", "superseded", "write failure", "corrupt", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			m := &memory{}
			r, target, count := fixture(t, m)
			switch mode {
			case "warm":
				m.data = []byte(payload)
			case "capacity":
				r.writes.max = 2
			case "no disk":
				r.writes.dir += "/absent"
			case "refused":
				m.failure = context.DeadlineExceeded
			case "denied":
				m.writeErr = accelerator.ErrDenied
			case "superseded":
				m.writeErr = accelerator.ErrSuperseded
			case "write failure":
				m.writeErr = io.EOF
			case "corrupt", "interrupted":
				m.data = bytes.Repeat([]byte{'x'}, len(payload))
				m.partial = mode == "interrupted"
				func() {
					defer func() {
						if recover() != http.ErrAbortHandler {
							t.Error("stream not aborted")
						}
					}()
					w := httptest.NewRecorder()
					r.ServeHTTP(w, request(target))
				}()
			}
			w := httptest.NewRecorder()
			req := request(target)
			req.Header.Set("Range", "bytes=2-")
			r.ServeHTTP(w, req)
			r.Close()
			if w.Code != 200 || w.Body.String() != payload || r.writes.bytes.Load() != 0 || m.reads != 1 {
				t.Fatal("failed complete recovery")
			}
			if mode == "warm" && count.Load() != 0 || mode != "warm" && count.Load() != 1 {
				t.Fatal("wrong upstream count")
			}
			if (mode == "cold" || mode == "interrupted" || mode == "corrupt") && string(m.data) != payload {
				t.Fatal("wrong cached bytes")
			}
			if (mode == "capacity" || mode == "no disk" || mode == "refused") && m.puts != 0 {
				t.Fatal("unexpected publish")
			}
			if m.writeErr != nil && (m.puts != 1 || r.Metrics.counts["published"] != 0) {
				t.Error("failed PUT counted")
			}
			if files, err := os.ReadDir(r.writes.dir); err == nil && len(files) > 0 {
				t.Error("spool residue")
			}
		})
	}
}

func TestBadUpstream(t *testing.T) {
	for _, code := range []int{0, 200, 302, 403, 429, 503} {
		m := &memory{}
		r, target, _ := fixture(t, m)
		r.Client.Transport = roundTrip(func(q *http.Request) (*http.Response, error) {
			if code == 0 {
				return nil, errors.New("private marker")
			}
			return &http.Response{StatusCode: code, Header: http.Header{"Location": []string{"https://invalid.test/"}}, Body: io.NopCloser(strings.NewReader("private marker")), ContentLength: 14}, nil
		})
		w := httptest.NewRecorder()
		func() {
			defer func() {
				if e := recover(); e != nil && (e != http.ErrAbortHandler || code != 200) {
					t.Fatal(e)
				}
			}()
			r.ServeHTTP(w, request(target))
		}()
		r.Close()
		var log bytes.Buffer
		r.Metrics.Report(&log, false)
		if strings.Contains(log.String(), "marker") || m.puts != 0 || (code != 200 && w.Body.Len() != 0) {
			t.Fatal("unsafe error handling")
		}
		if code >= 400 && w.Code != code {
			t.Fatal("status changed")
		}
	}
}

func TestCircuit(t *testing.T) {
	m := &memory{failure: io.EOF}
	r, target, count := fixture(t, m)
	defer r.Close()
	for range 5 {
		r.ServeHTTP(httptest.NewRecorder(), request(target))
	}
	if m.reads != 2 || count.Load() != 5 {
		t.Fatal("circuit stayed closed")
	}
	c := r.writes.circuit
	c.retry = time.Now().Add(-time.Second)
	if !c.allow() || c.allow() {
		t.Fatal("unbounded probes")
	}
	c.record(true)
	if !c.allow() {
		t.Fatal("no recovery")
	}
}

func TestBoundedQueue(t *testing.T) {
	m := &memory{stall: true}
	r, target, _ := fixture(t, m)
	var group sync.WaitGroup
	for range 80 {
		group.Go(func() {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, request(target))
			if w.Body.String() != payload {
				t.Error("dropped foreground request")
			}
		})
	}
	group.Wait()
	r.writes.stop(time.Millisecond)
	if r.writes.bytes.Load() != 0 || r.Metrics.counts["queue_full"] == 0 {
		t.Error("shutdown leaked fills or queue unbounded")
	}
}

func TestRedundant(t *testing.T) {
	m := &memory{data: make([]byte, large)}
	r, _, _ := fixture(t, m)
	f := r.writes.create("key", false)
	if f == nil || !f.append(m.data) {
		t.Fatal("spool")
	}
	r.writes.queue <- f
	r.Close()
	if m.puts != 0 || r.Metrics.counts["redundant"] != 1 {
		t.Error("duplicate large upload")
	}
}
