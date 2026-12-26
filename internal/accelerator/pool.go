package accelerator

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"
)

// Acquire a slot before borrowing or dialing a connection. Keeping idle
// sessions separate lets sequential requests share one socket regardless
// of the concurrency limit.
type pool struct {
	address        string
	timeout        time.Duration
	slots          chan struct{}
	idle           chan *session
	Opened, Reused atomic.Uint64
}

type session struct {
	net.Conn
	id        uint32
	idleSince time.Time
	published bool
}

func newPool(address string, n int, timeout time.Duration) *pool {
	p := &pool{address: address, timeout: timeout, slots: make(chan struct{}, n), idle: make(chan *session, n)}
	for range n {
		p.slots <- struct{}{}
	}
	return p
}

// Close after HTTP shutdown, once no new work can enter the pool.
func (p *pool) Close() {
	for range cap(p.slots) {
		<-p.slots
	}
	close(p.idle)
	for s := range p.idle {
		s.Close()
	}
}

func (p *pool) connect(ctx context.Context) (*session, error) {
	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", p.address)
	if err != nil {
		return nil, err
	}
	p.Opened.Add(1)
	return &session{Conn: c}, nil
}

func handshake(c net.Conn) error {
	var hello, reply [20]byte
	copy(hello[:16], "UNITY_CACHE")
	binary.LittleEndian.PutUint32(hello[16:], 1)
	if _, err := c.Write(hello[:]); err != nil {
		return err
	}
	if _, err := io.ReadFull(c, reply[:]); err != nil {
		return err
	}
	if string(reply[:3]) != "OK\x00" {
		return fmt.Errorf("unexpected handshake %q", reply)
	}
	return nil
}

func (p *pool) exchange(ctx context.Context, retryRead bool, fn func(*session) error) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var s *session
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.slots:
	}
	defer func() {
		// A panic in the caller must not recycle a partially consumed stream.
		if s != nil {
			s.Close()
		}
		p.slots <- struct{}{}
	}()
borrow:
	for {
		select {
		case s = <-p.idle:
			if time.Since(s.idleSince) <= 30*time.Second && s.id != ^uint32(0) {
				break borrow
			}
			s.Close()
			s = nil
		default:
			break borrow
		}
	}
	for {
		reused := s != nil
		if reused {
			p.Reused.Add(1)
		} else {
			var err error
			s, err = p.connect(ctx)
			if err != nil {
				return err
			}
		}
		conn := s.Conn
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		deadline, _ := ctx.Deadline()
		err := s.SetDeadline(deadline)
		if err == nil && !reused {
			err = handshake(s.Conn)
		}
		if err == nil {
			s.id++
			s.published = false
			err = fn(s)
		}
		// Never return a cancelled or partially consumed stream to another caller.
		stopped := stop()
		if stopped && (err == nil || errors.Is(err, ErrMiss)) {
			s.idleSince = time.Now()
			p.idle <- s
			s = nil
			return err
		}
		published := s.published
		s.Close()
		s = nil
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !reused || published || !retryRead || !isDisconnect(err) {
			return err
		}
		// A peer can close an idle socket before we reuse it. Only replay
		// reads that haven't published any bytes, once on a new connection.
	}
}

func isDisconnect(err error) bool {
	var op *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &op)
}

func New(address, namespace string, workers int, timeout time.Duration) Client {
	return Client{newPool(address, workers, timeout), namespace}
}

func (a Client) Capacity() int { return cap(a.slots) }
