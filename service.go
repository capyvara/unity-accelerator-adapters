package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Counters contain no object names, URLs, headers, or credentials.
// Exclusive buckets plus overflow. Include time waiting for a pool slot.
var latencyBounds = [...]int64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 5000}

// Successful PUTs describe traffic, including rewrites of the same key.
var sizeBounds = [...]uint64{1 << 10, 2 << 10, 4 << 10, 8 << 10, 16 << 10, 32 << 10, 64 << 10, 128 << 10, 256 << 10, 512 << 10,
	1 << 20, 2 << 20, 4 << 20, 8 << 20, 16 << 20, 32 << 20, 64 << 20, 128 << 20, 256 << 20}

type uploadStats struct {
	Puts, WrittenBytes, MaxPutBytes  uint64
	PutSizeBuckets, PutBytesByBucket [len(sizeBounds) + 1]uint64
}

func (c *counters) recordPut(size uint64) {
	i := 0
	for i < len(sizeBounds) && size > sizeBounds[i] {
		i++
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.uploads.Puts++
	c.uploads.WrittenBytes += size
	c.uploads.MaxPutBytes = max(size, c.uploads.MaxPutBytes)
	c.uploads.PutSizeBuckets[i]++
	c.uploads.PutBytesByBucket[i] += size
}

func (c *counters) uploadSnapshot() uploadStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.uploads
}

type counters struct {
	mu                                        sync.Mutex
	uploads                                   uploadStats
	latency                                   [len(latencyBounds) + 1]atomic.Uint64
	hits, misses, errors, rejected, readBytes atomic.Uint64
}

type stats struct {
	uploadStats
	Namespace                      string
	PutSizeUpperBytes              [len(sizeBounds)]uint64
	LatencyUpperMS                 [len(latencyBounds)]int64
	LatencyBuckets                 [len(latencyBounds) + 1]uint64
	Connections, Reuses            uint64
	Hits, Misses, Errors, Rejected uint64
	ReadBytes                      uint64
	InFlight                       int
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
			var latency [len(latencyBounds) + 1]uint64
			for i := range latency {
				latency[i] = c.latency[i].Load()
			}
			json.NewEncoder(w).Encode(stats{
				Namespace: a.namespace, PutSizeUpperBytes: sizeBounds, uploadStats: c.uploadSnapshot(),
				LatencyUpperMS: latencyBounds, LatencyBuckets: latency,
				Connections: a.opened.Load(), Reuses: a.reused.Load(),
				Hits: c.hits.Load(), Misses: c.misses.Load(),
				Errors: c.errors.Load(), Rejected: c.rejected.Load(),
				ReadBytes: c.readBytes.Load(),
				InFlight:  len(admitted),
			})
			return
		}
		select {
		case admitted <- struct{}{}:
			start := time.Now()
			defer func() {
				<-admitted
				elapsed := time.Since(start)
				i := 0
				for i < len(latencyBounds) && elapsed > time.Duration(latencyBounds[i])*time.Millisecond {
					i++
				}
				c.latency[i].Add(1)
			}()
			objects.ServeHTTP(w, r)
		default:
			c.rejected.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "cache busy", http.StatusServiceUnavailable)
		}
	})
}
