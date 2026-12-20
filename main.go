package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

type cache interface {
	Get(context.Context, string) ([]byte, error)
	Put(context.Context, string, []byte) error
}

// Hold each object until its checksum or write acknowledgement is verified.
// Limit concurrent buffers so a busy compiler cannot exhaust the host's memory.
func handler(store cache) http.Handler {
	slots := make(chan struct{}, 4)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" && r.Method != "PUT" {
			w.Header().Set("Allow", "GET, HEAD, PUT")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		key := r.URL.EscapedPath()
		if len(key) < 2 || len(key) > 4096 || r.URL.RawQuery != "" {
			http.Error(w, "invalid cache path", http.StatusBadRequest)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-r.Context().Done():
			return
		}
		var err error
		if r.Method == "PUT" {
			if r.ContentLength > maxObject {
				http.Error(w, "object too large", http.StatusRequestEntityTooLarge)
				return
			}
			body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxObject))
			if readErr != nil {
				var limit *http.MaxBytesError
				if errors.As(readErr, &limit) {
					http.Error(w, "object too large", http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, "invalid body", http.StatusBadRequest)
				}
				return
			}
			err = store.Put(r.Context(), key, body)
			if err == nil {
				w.WriteHeader(http.StatusCreated)
				return
			}
		} else {
			var data []byte
			data, err = store.Get(r.Context(), key)
			if errors.Is(err, errMiss) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if err == nil {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				if r.Method == "GET" {
					w.Write(data)
				}
				return
			}
		}
		log.Printf("%s: %v", r.Method, err)
		http.Error(w, "Accelerator request failed", http.StatusBadGateway)
	})
}

func main() {
	port := flag.Int("port", 19090, "HTTP port on 127.0.0.1")
	backend := flag.Int("accelerator-port", 21080, "Accelerator TCP port on 127.0.0.1")
	ns := flag.String("namespace", "sccache-prototype", "dedicated Accelerator namespace")
	flag.Parse()
	if *ns == "" || *port < 0 || *port > 65535 || *backend < 1 || *backend > 65535 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	addr := func(p int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(p)) }
	server := http.Server{
		Addr:              addr(*port),
		Handler:           handler(accelerator{address: addr(*backend), namespace: *ns}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ln, err := net.Listen("tcp", server.Addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("http://%s -> Accelerator %s (%s)", ln.Addr(), addr(*backend), *ns)
	log.Fatal(server.Serve(ln))
}
