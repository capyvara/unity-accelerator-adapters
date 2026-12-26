//go:build integration

package main

import (
	"net/http"
	"os"
	"testing"

	"github.com/capyvara/unity-accelerator-adapters/internal/lfs"
)

// Only this test binary can substitute the HTTPS origin.
type loopback string

func (addr loopback) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != lfs.ObjectHost || req.URL.Scheme != "https" {
		return nil, os.ErrInvalid
	}
	copy := req.Clone(req.Context())
	copy.URL.Scheme = "http"
	copy.URL.Host = string(addr)
	return http.DefaultTransport.RoundTrip(copy)
}

func TestMain(m *testing.M) {
	addr := os.Getenv("TEST_OBJECT_SERVER")
	if addr == "" {
		os.Exit(m.Run())
	}
	newRelay = func(reads, writes lfs.Store, repo, host, dir string) *lfs.Relay {
		r := lfs.New(reads, writes, repo, host, dir)
		r.Client.Transport = loopback(addr)
		return r
	}
	main()
}
