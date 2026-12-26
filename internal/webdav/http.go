package webdav

import (
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
)

type cache interface {
	Get(context.Context, string, accelerator.BeginObject) error
	Head(context.Context, string) (uint64, error)
	Put(context.Context, string, int64, io.Reader) error
}

var errLarge = errors.New("object too large")

func objectHandler(store cache, limit int64, counts *counters) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.EscapedPath()
		if len(key) < 2 || len(key) > 4096 || r.URL.RawQuery != "" {
			http.Error(w, "invalid cache path", http.StatusBadRequest)
			return
		}
		committed := false
		var length uint64
		begin := func(size uint64) (io.Writer, error) {
			if size > math.MaxInt64 || (limit > 0 && size > uint64(limit)) {
				return nil, errLarge
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.FormatUint(size, 10))
			w.WriteHeader(http.StatusOK)
			committed = true
			length = size
			return w, nil
		}
		var err error
		switch r.Method {
		case http.MethodGet:
			err = store.Get(r.Context(), key, begin)
		case http.MethodHead:
			var size uint64
			size, err = store.Head(r.Context(), key)
			if err == nil {
				_, err = begin(size)
			}
		case http.MethodPut:
			// Accelerator needs the final size in the very first segment.
			if r.ContentLength < 0 {
				http.Error(w, "Content-Length required", http.StatusLengthRequired)
				return
			}
			if limit > 0 && r.ContentLength > limit {
				err = errLarge
			} else {
				err = store.Put(r.Context(), key, r.ContentLength, r.Body)
				if err == nil {
					counts.puts.Add(1)
					counts.writtenBytes.Add(uint64(r.ContentLength))
					w.WriteHeader(http.StatusCreated)
				}
			}
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch {
		case err == nil:
			if r.Method == http.MethodGet {
				counts.hits.Add(1)
				counts.readBytes.Add(length)
			}
			return
		case committed:
			counts.errors.Add(1)
			log.Printf("aborting partial GET: %v", err)
			panic(http.ErrAbortHandler)
		case errors.Is(err, accelerator.ErrMiss):
			counts.misses.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case errors.Is(err, errLarge):
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		case errors.Is(err, accelerator.ErrUpload):
			http.Error(w, "invalid upload", http.StatusBadRequest)
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
			counts.errors.Add(1)
			http.Error(w, "Accelerator timeout", http.StatusGatewayTimeout)
		default:
			counts.errors.Add(1)
			log.Printf("%s: %v", r.Method, err)
			http.Error(w, "Accelerator request failed", http.StatusBadGateway)
		}
	})
}
