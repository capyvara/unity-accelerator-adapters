package webdav

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
)

// Counters contain no object names, URLs, headers, or credentials.
// Exclusive buckets plus overflow. Include time waiting for a pool slot.
var latencyBounds = [...]int64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 5000}

type counters struct {
	latency                                                       [len(latencyBounds) + 1]atomic.Uint64
	hits, misses, puts, errors, rejected, readBytes, writtenBytes atomic.Uint64
}

// Stats is the snapshot returned by GET /-/stats.
type Stats struct {
	Namespace                            string
	LatencyUpperMS                       [len(latencyBounds)]int64
	LatencyBuckets                       [len(latencyBounds) + 1]uint64
	Connections, Reuses                  uint64
	Hits, Misses, Puts, Errors, Rejected uint64
	ReadBytes, WrittenBytes              uint64
	InFlight                             int
}

// NewHandler serves compiler cache objects and statistics using the given client.
func NewHandler(a accelerator.Client, limit int64, token string) http.Handler {
	var c counters
	objects := objectHandler(a, limit, &c)
	// Bound waiting callers as well as active transfers. A slow backend
	// shouldn't leave an unbounded queue of compiler requests.
	admitted := make(chan struct{}, 4*a.Capacity())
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
			json.NewEncoder(w).Encode(Stats{
				Namespace:      a.Namespace,
				LatencyUpperMS: latencyBounds, LatencyBuckets: latency,
				Connections: a.Opened.Load(), Reuses: a.Reused.Load(),
				Hits: c.hits.Load(), Misses: c.misses.Load(), Puts: c.puts.Load(),
				Errors: c.errors.Load(), Rejected: c.rejected.Load(),
				ReadBytes: c.readBytes.Load(), WrittenBytes: c.writtenBytes.Load(),
				InFlight: len(admitted),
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
