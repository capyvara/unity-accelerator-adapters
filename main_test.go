package main

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"testing"
)

type testCache struct {
	key  string
	data []byte
	err  error
}

func (c *testCache) Put(_ context.Context, key string, value []byte) error {
	c.key, c.data = key, value
	return c.err
}

func (c *testCache) Get(_ context.Context, key string) ([]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	if key != c.key {
		return nil, errMiss
	}
	return c.data, nil
}

func TestCacheHTTP(t *testing.T) {
	store := new(testCache)
	h := handler(store)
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
	req.ContentLength = maxObject + 1
	handler(store).ServeHTTP(w, req)
	if w.Code != 413 || store.key != "" {
		t.Fatal("oversized upload reached backend")
	}
}
