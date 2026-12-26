// git-lfs-accelerator is a filter-process launcher, never a Git LFS remote.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
	"github.com/capyvara/unity-accelerator-adapters/internal/lfs"
)

var newRelay = lfs.New

type config struct {
	origin, repo, backend, namespace, work string
	dogstatsd                              bool
}

func main() {
	var c config
	flag.StringVar(&c.origin, "origin", "", "exact HTTPS origin including .git")
	flag.StringVar(&c.repo, "repo-id", "", "numeric repository ID")
	flag.StringVar(&c.backend, "accelerator", "", "native host:port")
	flag.StringVar(&c.namespace, "namespace", "", "cache namespace")
	flag.StringVar(&c.work, "work", "", "absolute allowed worktree")
	flag.BoolVar(&c.dogstatsd, "dogstatsd", false, "send aggregate counters to local UDP 8125")
	flag.Parse()
	if flag.NArg() != 0 {
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, c)
	cancel()
	os.Exit(code)
}

// Keep the caller's Git environment, credential helper and askpass. Trace output
// may contain action URLs even when filter stderr is discarded.
func environment() []string {
	var env []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(k, "GIT_TRACE") || k == "GIT_CURL_VERBOSE" || k == "GIT_TRANSFER_TRACE" || k == "GIT_LFS_PROGRESS" {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func git(ctx context.Context, args ...string) string {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = environment()
	result, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(result), "\n")
}

func field(info, name string) string {
	var value string
	for line := range strings.SplitSeq(info, "\n") {
		if v, ok := strings.CutPrefix(line, name+"="); ok {
			if value != "" {
				return ""
			}
			value = v
		}
	}
	return value
}

func (c config) eligible(ctx context.Context, info string) bool {
	id, err := strconv.ParseUint(c.repo, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != c.repo || c.namespace == "" || c.origin == "" || !filepath.IsAbs(c.work) {
		return false
	}
	if host, port, err := net.SplitHostPort(c.backend); err != nil || host == "" || port == "" {
		return false
	}
	work, err := filepath.EvalSymlinks(c.work)
	if err != nil {
		return false
	}
	current, err := filepath.EvalSymlinks(field(info, "LocalWorkingDir"))
	if err != nil || work != current {
		return false
	}
	endpoint, _, _ := strings.Cut(field(info, "Endpoint"), " (auth=")
	return endpoint == c.origin+"/info/lfs" && git(ctx, "remote") == "origin" && git(ctx, "remote", "get-url", "--all", "origin") == c.origin
}

// Put all transient diagnostics outside the persistent object store. Block
// logs/ even on a kill. Keep tmp and objects on the same filesystem for rename.
func privateStorage(media string) (string, error) {
	if !filepath.IsAbs(media) || filepath.Base(media) != "objects" {
		return "", os.ErrInvalid
	}
	if err := os.MkdirAll(media, 0755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(filepath.Dir(media), ".filter-")
	if err != nil {
		return "", err
	}
	if err = os.Symlink(media, filepath.Join(dir, "objects")); err == nil {
		err = os.WriteFile(filepath.Join(dir, "logs"), nil, 0600)
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func run(ctx context.Context, c config) int {
	started := time.Now()
	info := git(ctx, "lfs", "env")
	dir, err := privateStorage(field(info, "LocalMediaDir"))
	if err != nil {
		return stock(ctx)
	}
	defer os.RemoveAll(dir)
	args := []string{"-c", "lfs.storage=" + dir}
	if !c.eligible(ctx, info) {
		return stock(ctx, args...)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return stock(ctx, args...)
	}
	reads := accelerator.New(c.backend, c.namespace, 8, 10*time.Second)
	writes := accelerator.New(c.backend, c.namespace, 2, 30*time.Second)
	defer reads.Close()
	defer writes.Close()
	relay := newRelay(reads, writes, c.repo, ln.Addr().String(), dir)
	active, cancel := context.WithCancel(ctx)
	server := &http.Server{Handler: relay, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return active },
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, WriteTimeout: 6 * time.Minute, MaxHeaderBytes: 32 << 10}
	go server.Serve(ln)
	base := relay.URL()
	args = append(args,
		"-c", "lfs.transfer.enablehrefrewrite=true",
		"-c", "url."+base+".insteadOf=https://"+lfs.ObjectHost+"/",
		"-c", "http."+base+".proxy=",
	)
	ready := time.Now()
	result := stock(ctx, args...)
	finished := time.Now()
	cancel()
	// Stop handlers before closing the publication queue.
	deadline, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if server.Shutdown(deadline) != nil {
		server.Close()
	}
	relay.Close()
	relay.Metrics.Timing(ready.Sub(started), finished.Sub(ready))
	relay.Metrics.Report(os.Stderr, c.dogstatsd)
	return result
}

func stock(ctx context.Context, args ...string) int {
	cmd := exec.CommandContext(ctx, "git", append(args, "lfs", "filter-process")...)
	cmd.Env = environment()
	cmd.Stdin, cmd.Stdout = os.Stdin, os.Stdout
	// Never forward child diagnostics. They can include signed URLs and headers.
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "git-lfs-accelerator: filter failed")
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() > 0 {
			return cmd.ProcessState.ExitCode()
		}
		return 1
	}
	return 0
}
