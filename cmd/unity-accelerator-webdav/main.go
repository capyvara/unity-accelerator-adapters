package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
	"github.com/capyvara/unity-accelerator-adapters/internal/webdav"
)

func allowedListener(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && addr.Is4() && (addr.IsLoopback() || addr.IsPrivate())
}

func main() {
	listen := flag.String("listen-ip", "127.0.0.1", "loopback or private IPv4 address for HTTP")
	port := flag.Int("port", 19090, "HTTP port")
	backend := flag.Int("accelerator-port", 21080, "Accelerator TCP port")
	ns := flag.String("namespace", "sccache-prototype", "dedicated Accelerator namespace")
	workers := flag.Int("concurrency", 8, "maximum parallel Accelerator connections")
	host := flag.String("accelerator-host", "127.0.0.1", "trusted plaintext Accelerator host")
	timeout := flag.Duration("timeout", 60*time.Second, "queue and operation deadline")
	limit := flag.Int64("max-object-bytes", 0, "optional size cap for reads and writes (0 disables)")
	flag.Parse()
	if !allowedListener(*listen) || *limit < 0 || *workers < 1 || *workers > 1024 || *timeout <= 0 || *host == "" || *ns == "" || *port < 0 || *port > 65535 || *backend < 1 || *backend > 65535 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	addr := func(p int) string { return net.JoinHostPort(*listen, strconv.Itoa(p)) }
	pool := accelerator.New(net.JoinHostPort(*host, strconv.Itoa(*backend)), *ns, *workers, *timeout)
	server := http.Server{
		Addr:              addr(*port),
		Handler:           webdav.NewHandler(pool, *limit, os.Getenv("ACCELERATOR_WEBDAV_TOKEN")),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       *timeout,
		WriteTimeout:      *timeout + 5*time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ln, err := net.Listen("tcp", server.Addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("http://%s -> Accelerator %s (%s)", ln.Addr(), net.JoinHostPort(*host, strconv.Itoa(*backend)), *ns)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	select {
	case err := <-done:
		log.Fatal(err)
	case <-ctx.Done():
	}
	deadline, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := server.Shutdown(deadline); err != nil {
		server.Close()
		log.Fatal(err)
	}
	pool.Close()
	log.Printf("Accelerator connections opened=%d reused=%d", pool.Opened.Load(), pool.Reused.Load())
}
