package lfs

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/capyvara/unity-accelerator-adapters/internal/accelerator"
)

const ObjectHost = "github-cloud.githubusercontent.com"

var objectPath = regexp.MustCompile("^/(?:[A-Za-z0-9_-]+/){5}([0-9a-f]{64})$")
var signature = regexp.MustCompile("^[0-9a-f]{64}$")
var byteRange = regexp.MustCompile("^bytes=[0-9]+-[0-9]*$")

type Relay struct {
	lifecycle          sync.RWMutex
	stopped            bool
	reads              Store
	writes             publisher
	repo, host, prefix string
	Client             http.Client
	slots              chan struct{}
	retry              sync.Map
	Metrics            Metrics
}

func New(reads, writes Store, repo, host, dir string) *Relay {
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
		DisableCompression: true, MaxIdleConnsPerHost: 8, IdleConnTimeout: 60 * time.Second,
		ForceAttemptHTTP2: true,
	}
	r := &Relay{
		reads: reads, repo: repo, host: host,
		prefix: "/" + rand.Text() + "/", slots: make(chan struct{}, 8),
		Client: http.Client{
			Transport: transport, Timeout: 5 * time.Minute,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Metrics: Metrics{counts: make(map[string]int64)},
	}
	r.writes = publisher{store: writes, dir: dir, max: 1 << 30, metrics: &r.Metrics, circuit: &circuit{}}
	r.writes.start()
	return r
}

func (r *Relay) URL() string { return "http://" + r.host + r.prefix }
func (r *Relay) Close() {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	r.stopped = true
	r.Client.CloseIdleConnections()
	r.writes.stop(2 * time.Second)
}

func (r *Relay) parse(req *http.Request) (string, string, bool) {
	if req.Host != r.host || req.Method != "GET" || req.ContentLength != 0 || req.URL.IsAbs() || req.URL.User != nil || !strings.HasPrefix(req.URL.EscapedPath(), r.prefix) {
		return "", "", false
	}
	for _, k := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
		if len(req.Header.Values(k)) != 0 {
			return "", "", false
		}
	}
	// A resumed download must restart with a full 200. A partial response
	// cannot be checked against the object digest on its own.
	if ranges := req.Header.Values("Range"); len(ranges) > 1 || len(ranges) == 1 && !byteRange.MatchString(ranges[0]) {
		return "", "", false
	}
	path := req.URL.EscapedPath()[len(r.prefix)-1:]
	match := objectPath.FindStringSubmatch(path)
	q, err := url.ParseQuery(req.URL.RawQuery)
	if match == nil || err != nil || q.Get("repo_id") != r.repo || q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || !signature.MatchString(q.Get("X-Amz-Signature")) {
		return "", "", false
	}
	seen := make(map[string]bool)
	for k, v := range q {
		name := strings.ToLower(k)
		if len(v) != 1 || seen[name] || name == "" {
			return "", "", false
		}
		seen[name] = true
	}
	return path, match[1], true
}

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.lifecycle.RLock()
	defer r.lifecycle.RUnlock()
	if r.stopped {
		w.WriteHeader(503)
		return
	}
	path, oid, valid := r.parse(req)
	if !valid {
		r.Metrics.add("rejected", 1)
		w.WriteHeader(403)
		return
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-req.Context().Done():
		return
	}
	key := "/v1/" + r.repo + "/" + oid
	_, repair := r.retry.Load(key)
	if repair {
		r.Metrics.add("retry", 1)
	}
	cache := r.writes.circuit
	fill := repair
	if !repair && cache.allow() {
		start := time.Now()
		out := &stream{dst: w, oid: oid}
		err := r.reads.Get(req.Context(), key, func(n uint64) (io.Writer, error) {
			if n > 1<<63-1 {
				return nil, errors.New("invalid size")
			}
			out.begin(int64(n))
			return out, nil
		})
		switch {
		case err == nil && out.finish():
			cache.record(true)
			r.transfer("hit", out.n, start)
			return
		case errors.Is(err, accelerator.ErrMiss):
			cache.record(true)
			fill = true
			r.Metrics.add("miss", 1)
		default:
			if err == nil {
				r.Metrics.add("corrupt", 1)
				repair = true
				fill = true
			} else {
				r.Metrics.add("read_error", 1)
			}
			if cache.record(false) {
				r.Metrics.add("breaker_open", 1)
			}
			if out.sent {
				r.retry.Store(key, true)
				panic(http.ErrAbortHandler)
			}
		}
	} else if !repair {
		r.Metrics.add("bypass", 1)
	}
	w.Header().Del("Content-Length")
	if req.Context().Err() != nil {
		return
	}
	r.direct(w, req, path, oid, key, fill, repair)
}

func (r *Relay) transfer(kind string, n int64, start time.Time) {
	size := "small"
	if n >= large {
		size = "large"
	} else if n >= 64<<10 {
		size = "medium"
	}
	r.Metrics.add(kind, 1)
	r.Metrics.add(kind+"_bytes", n)
	r.Metrics.add(kind+"_"+size+"_count", 1)
	r.Metrics.add(kind+"_"+size+"_ms", time.Since(start).Milliseconds())
}

func (r *Relay) direct(w http.ResponseWriter, req *http.Request, path, oid, key string, fill, repair bool) {
	start := time.Now()
	// Build from scratch. Never relay headers, credentials, redirects or error bodies.
	dest := url.URL{Scheme: "https", Host: ObjectHost, Path: path, RawQuery: req.URL.RawQuery}
	upstream, err := http.NewRequestWithContext(req.Context(), "GET", dest.String(), nil)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	upstream.Header.Set("Accept-Encoding", "identity")
	res, err := r.Client.Do(upstream)
	if err != nil {
		r.Metrics.add("upstream_error", 1)
		w.WriteHeader(502)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		code := res.StatusCode
		if code < 400 || code > 599 {
			code = 502
		}
		r.Metrics.add("upstream_"+strconv.Itoa(code), 1)
		if code == 429 {
			if n, e := strconv.Atoi(res.Header.Get("Retry-After")); e == nil && n > 0 && n <= 60 {
				w.Header().Set("Retry-After", strconv.Itoa(n))
			}
		}
		w.WriteHeader(code)
		return
	}
	out := &stream{dst: w, oid: oid}
	out.begin(res.ContentLength)
	if fill && res.ContentLength <= r.writes.max {
		out.file = r.writes.create(key, repair)
		defer func() {
			if out.file != nil {
				out.file.discard()
			}
		}()
	}
	_, err = io.CopyBuffer(out, res.Body, make([]byte, 64<<10))
	if err != nil || !out.finish() {
		r.Metrics.add("upstream_incomplete", 1)
		if out.sent {
			panic(http.ErrAbortHandler)
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(502)
		return
	}
	r.transfer("direct", out.n, start)
	if out.file != nil {
		select {
		case r.writes.queue <- out.file:
			out.file = nil
			r.Metrics.peak("queue_peak", int64(len(r.writes.queue)))
			return
		default:
			r.Metrics.add("queue_full", 1)
		}
	}
	if fill {
		r.Metrics.add("skipped", 1)
	}
}

// Hold back one byte so a failed hash or late frame error cannot complete a
// response. Git LFS independently checks the pointer's expected size and OID.
type stream struct {
	dst     http.ResponseWriter
	oid     string
	hash    hash.Hash
	size, n int64
	tail    [1]byte
	sent    bool
	file    *fill
}

func (s *stream) begin(n int64) {
	s.hash = sha256.New()
	s.size = n
	if n >= 0 {
		s.dst.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	} else {
		s.dst.Header().Del("Content-Length")
	}
}

func (s *stream) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if s.file != nil && !s.file.append(b) {
		s.file.discard()
		s.file = nil
	}
	s.hash.Write(b)
	if s.n != 0 {
		s.sent = true
		if _, err := s.dst.Write(s.tail[:]); err != nil {
			return 0, err
		}
	}
	s.tail[0] = b[len(b)-1]
	s.n += int64(len(b))
	if len(b) > 1 {
		s.sent = true
		if _, err := s.dst.Write(b[:len(b)-1]); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (s *stream) finish() bool {
	if s.hash == nil || s.size >= 0 && s.n != s.size || hex.EncodeToString(s.hash.Sum(nil)) != s.oid {
		return false
	}
	if s.n == 0 {
		s.dst.WriteHeader(200)
		return true
	}
	s.sent = true
	_, err := s.dst.Write(s.tail[:])
	return err == nil
}
