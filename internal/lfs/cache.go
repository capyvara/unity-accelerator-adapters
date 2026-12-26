// Package lfs serves a single stock filter process. It never calls the Batch API.
package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
)

type Store interface {
	Get(context.Context, string, accelerator.BeginObject) error
	Head(context.Context, string) (uint64, error)
	Put(context.Context, string, int64, io.Reader) error
}

const large = 16 << 20

// The circuit is local to one filter. Only one request probes after cooldown.
type circuit struct {
	sync.Mutex
	failures int
	retry    time.Time
}

func (c *circuit) allow() bool {
	c.Lock()
	defer c.Unlock()
	if c.retry.IsZero() {
		return true
	}
	if time.Now().Before(c.retry) {
		return false
	}
	c.retry = time.Now().Add(30 * time.Second)
	return true
}

func (c *circuit) record(healthy bool) bool {
	c.Lock()
	defer c.Unlock()
	if healthy {
		c.failures = 0
		c.retry = time.Time{}
		return false
	}
	c.failures++
	if c.failures >= 2 {
		c.retry = time.Now().Add(15 * time.Second)
	}
	return c.failures == 2
}

// Fixed counter names only. Report once per filter, never per object.
type Metrics struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (m *Metrics) add(name string, n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts == nil {
		m.counts = make(map[string]int64)
	}
	m.counts[name] += n
}

func (m *Metrics) peak(name string, n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > m.counts[name] {
		m.counts[name] = n
	}
}

func (m *Metrics) Report(w io.Writer, dogstatsd bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return
	}
	if dogstatsd {
		if conn, err := net.DialTimeout("udp4", "127.0.0.1:8125", time.Second); err == nil {
			defer conn.Close()
			conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
			for _, k := range keys {
				fmt.Fprintf(conn, "git_lfs.cache.%s:%d|c", k, m.counts[k])
			}
		}
	}
	fmt.Fprint(w, "git-lfs-accelerator")
	for _, k := range keys {
		fmt.Fprintf(w, " %s=%d", k, m.counts[k])
	}
	fmt.Fprintln(w)
}

type fill struct {
	*os.File
	owner  *publisher
	key    string
	size   int64
	repair bool
}

type publisher struct {
	store   Store
	dir     string
	max     int64
	bytes   atomic.Int64
	queue   chan *fill
	workers sync.WaitGroup
	cancel  context.CancelFunc
	metrics *Metrics
	circuit *circuit
}

func (p *publisher) start() {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.queue = make(chan *fill, 64)
	for range 2 {
		p.workers.Go(func() {
			for f := range p.queue {
				if ctx.Err() != nil {
					p.metrics.add("canceled", 1)
				} else {
					p.publish(ctx, f)
				}
				f.discard()
			}
		})
	}
}

// Unlink immediately. The descriptor survives until PUT, even after a crash
// the kernel releases the space without a scavenger touching another filter.
func (p *publisher) create(key string, repair bool) *fill {
	// Leave room for Git LFS's own copy and the materialized worktree.
	var fs syscall.Statfs_t
	if syscall.Statfs(p.dir, &fs) != nil || uint64(fs.Bavail)*uint64(fs.Bsize) < 2<<30 {
		return nil
	}
	file, err := os.CreateTemp(p.dir, "fill-")
	if err != nil {
		return nil
	}
	if os.Remove(file.Name()) != nil {
		file.Close()
		return nil
	}
	return &fill{File: file, owner: p, key: key, repair: repair}
}

func (f *fill) append(data []byte) bool {
	n := int64(len(data))
	used := f.owner.bytes.Add(n)
	if used > f.owner.max {
		f.owner.bytes.Add(-n)
		return false
	}
	f.owner.metrics.peak("spool_peak_bytes", used)
	f.size += n
	_, err := f.File.Write(data)
	return err == nil
}

func (f *fill) discard() {
	f.Close()
	f.owner.bytes.Add(-f.size)
}

func (p *publisher) publish(parent context.Context, f *fill) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	if !p.circuit.allow() {
		p.metrics.add("write_bypass", 1)
		return
	}
	if f.size >= large && !f.repair {
		size, err := p.store.Head(ctx, f.key)
		if err == nil && size == uint64(f.size) {
			p.circuit.record(true)
			p.metrics.add("redundant", 1)
			return
		}
		if err != nil && !errors.Is(err, accelerator.ErrMiss) {
			p.failure()
			return
		}
	}
	err := p.store.Put(ctx, f.key, f.size, io.NewSectionReader(f, 0, f.size))
	switch {
	case err == nil:
		p.metrics.add("published", 1)
		p.metrics.add("published_bytes", f.size)
	case errors.Is(err, accelerator.ErrSuperseded):
		p.metrics.add("superseded", 1)
	case errors.Is(err, accelerator.ErrDenied):
		p.metrics.add("denied", 1)
	case parent.Err() != nil:
		p.metrics.add("canceled", 1)
		return
	default:
		p.failure()
		return
	}
	p.circuit.record(true)
}

func (p *publisher) failure() {
	p.metrics.add("write_error", 1)
	if p.circuit.record(false) {
		p.metrics.add("breaker_open", 1)
	}
}

// Stop only after all request handlers have returned.
func (p *publisher) stop(drain time.Duration) {
	start := time.Now()
	close(p.queue)
	timer := time.AfterFunc(drain, p.cancel)
	p.workers.Wait()
	timer.Stop()
	p.cancel()
	p.metrics.add("drain_ms", time.Since(start).Milliseconds())
}

func (m *Metrics) Timing(startup, filter time.Duration) {
	m.add("startup_ms", startup.Milliseconds())
	m.add("filter_ms", filter.Milliseconds())
}
