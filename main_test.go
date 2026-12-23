package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type testCache struct {
	key  string
	data []byte
	err  error
}

func (c *testCache) Put(_ context.Context, key string, size int64, r io.Reader) error {
	c.key = key
	c.data, _ = io.ReadAll(r)
	return c.err
}
func (c *testCache) Head(_ context.Context, key string) (uint64, error) {
	if c.err != nil {
		return 0, c.err
	}
	if key != c.key {
		return 0, errMiss
	}
	return uint64(len(c.data)), nil
}
func (c *testCache) Get(ctx context.Context, key string, begin beginObject) error {
	size, err := c.Head(ctx, key)
	if err != nil {
		return err
	}
	w, err := begin(size)
	if err != nil {
		return err
	}
	_, err = w.Write(c.data)
	return err
}

func TestCacheHTTP(t *testing.T) {
	store := new(testCache)
	h := handler(store, 4)
	const path = "/prefix/a/b/c/stuff%2Fencoded"
	data := []byte{0, 255, 13, 10}
	request := func(method, path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(data)))
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d", method, path, w.Code, want)
		}
		return w
	}
	request("GET", path, 404)
	request("PUT", path, 201)
	if store.key != path || !bytes.Equal(store.data, data) {
		t.Fatal("changed path or payload")
	}
	request("GET", "/other/a/b/c/stuff%2Fencoded", 404)
	if got := request("GET", path, 200); !bytes.Equal(got.Body.Bytes(), data) {
		t.Fatal("changed response")
	}
	if got := request("HEAD", path, 200); got.Header().Get("Content-Length") != "4" || got.Body.Len() != 0 {
		t.Fatal("invalid HEAD")
	}
	request("DELETE", path, 405)
	request("PUT", "/", 400)
	request("GET", path+"?foo=bar", 400)
	store.err = errors.New("backend failure")
	request("GET", path, 502)
	request("PUT", path, 502)
}

func TestRejectOversize(t *testing.T) {
	store := new(testCache)
	w := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/large", nil)
	req.ContentLength = 5
	handler(store, 4).ServeHTTP(w, req)
	if w.Code != 413 || store.key != "" {
		t.Fatal("oversized upload reached backend")
	}
}

type brokenStream struct{ testCache }

func (brokenStream) Get(_ context.Context, _ string, begin beginObject) error {
	w, err := begin(10)
	if err != nil {
		return err
	}
	w.Write([]byte("abc"))
	return io.ErrUnexpectedEOF
}

func TestInterruptedResponse(t *testing.T) {
	w := httptest.NewRecorder()
	defer func() {
		if recover() != http.ErrAbortHandler || w.Body.String() != "abc" {
			t.Fatal("partial stream must abort without appending an error body")
		}
	}()
	handler(&brokenStream{}, 0).ServeHTTP(w, httptest.NewRequest("GET", "/partial", nil))
}

func TestLengthPolicy(t *testing.T) {
	store := &testCache{key: "/key", data: []byte("abc")}
	for _, tc := range []struct {
		method string
		limit  int64
		status int
	}{
		{"HEAD", 2, 413}, {"GET", 2, 413}, {"GET", 0, 200}, {"GET", 3, 200}, {"PUT", 0, 411},
	} {
		req := httptest.NewRequest(tc.method, "/key", nil)
		req.ContentLength = -1
		w := httptest.NewRecorder()
		handler(store, tc.limit).ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s limit %d: %d", tc.method, tc.limit, w.Code)
		}
	}
}

func handler(c cache, limit int64) http.Handler { return objectHandler(c, limit, new(counters)) }

func TestServiceAuthorization(t *testing.T) {
	a := accelerator{newPool("127.0.0.1:0", 1, time.Second), "test"}
	defer a.close()
	h := service(a, 0, "local-token")
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{"/-/stats", "", 401}, {"/object", "other", 401}, {"/-/stats", "local-token", 200},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want || strings.Contains(w.Body.String(), "local-token") {
			t.Errorf("%s: %v", tc.path, w)
		}
	}
	if a.opened.Load() != 0 {
		t.Fatal("unexpected backend access")
	}
}

func TestOverload(t *testing.T) {
	a := accelerator{newPool("127.0.0.1:0", 1, time.Second), "test"}
	defer a.close()
	// Hold the only connection while four requests wait for a slot.
	slot := <-a.slots
	defer func() { a.slots <- slot }()
	h := service(a, 0, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/key", nil))
		})
	}
	deadline := time.Now().Add(time.Second)
	for {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/-/stats", nil))
		var snapshot stats
		if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
			t.Fatal(err)
		}
		if snapshot.InFlight == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("requests failed to queue")
		}
		time.Sleep(time.Millisecond)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/overflow", nil))
	cancel()
	group.Wait()
	if w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("overload response %d", w.Code)
	}
}

func TestPilotListener(t *testing.T) {
	for address, allowed := range map[string]bool{
		"127.0.0.1": true, "10.0.2.3": true, "172.21.8.3": true, "192.168.1.1": true,
		"0.0.0.0": false, "::": false, "8.8.8.8": false, "localhost": false,
	} {
		if allowedListener(address) != allowed {
			t.Error(address)
		}
	}
}

func TestLatencyBuckets(t *testing.T) {
	a := accelerator{newPool("127.0.0.1:0", 1, time.Second), "test"}
	defer a.close()
	h := service(a, 0, "")
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("DELETE", "/object", nil))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/-/stats", nil))
	var snapshot stats
	if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	var total uint64
	for _, count := range snapshot.LatencyBuckets {
		total += count
	}
	if total != 1 || snapshot.LatencyUpperMS != latencyBounds {
		t.Fatal(snapshot)
	}
}

func TestUploadHistogram(t *testing.T) {
	var c counters
	store := new(testCache)
	h := objectHandler(store, 0, &c)
	for _, n := range []int{0, 1024, 1025} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("PUT", "/key", bytes.NewReader(make([]byte, n))))
		if w.Code != http.StatusCreated {
			t.Fatal(w.Code)
		}
	}
	store.err = errUpload
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/key", strings.NewReader("failed")))
	const large = (256 << 20) + 1
	c.recordPut(large)
	s := c.uploadSnapshot()
	if s.Puts != 4 || s.WrittenBytes != 2049+large || s.MaxPutBytes != large ||
		s.PutSizeBuckets[0] != 2 || s.PutSizeBuckets[1] != 1 || s.PutSizeBuckets[len(sizeBounds)] != 1 ||
		s.PutBytesByBucket[0] != 1024 || s.PutBytesByBucket[1] != 1025 || s.PutBytesByBucket[len(sizeBounds)] != large {
		t.Fatalf("unexpected PUT statistics: %+v", s)
	}
}
