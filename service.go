package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"sync/atomic"
)

// Counters contain no object names, URLs, headers, or credentials.
type counters struct {
	hits, misses, puts, errors, rejected, readBytes, writtenBytes atomic.Uint64
}

type stats struct {
	Connections, Reuses                  uint64
	Hits, Misses, Puts, Errors, Rejected uint64
	ReadBytes, WrittenBytes              uint64
	InFlight                             int
}

func service(a accelerator, limit int64, token string) http.Handler {
	var c counters
	objects := objectHandler(a, limit, &c)
	// Bound waiting callers as well as active transfers. A slow backend
	// shouldn't leave an unbounded queue of compiler requests.
	admitted := make(chan struct{}, 4*cap(a.slots))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.EscapedPath() == "/-/stats" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(stats{
				Connections: a.opened.Load(), Reuses: a.reused.Load(),
				Hits: c.hits.Load(), Misses: c.misses.Load(), Puts: c.puts.Load(),
				Errors: c.errors.Load(), Rejected: c.rejected.Load(),
				ReadBytes: c.readBytes.Load(), WrittenBytes: c.writtenBytes.Load(),
				InFlight: len(admitted),
			})
			return
		}
		select {
		case admitted <- struct{}{}:
			defer func() { <-admitted }()
			objects.ServeHTTP(w, r)
		default:
			c.rejected.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "cache busy", http.StatusServiceUnavailable)
		}
	})
}
