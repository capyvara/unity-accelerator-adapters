package accelerator

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func echoPool(t *testing.T) *pool {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				var hello, reply [20]byte
				if _, err := io.ReadFull(c, hello[:]); err != nil {
					return
				}
				copy(reply[:], "OK")
				c.Write(reply[:])
				io.Copy(c, c)
			}(c)
		}
	}()
	p := newPool(ln.Addr().String(), 1, 2*time.Second)
	t.Cleanup(p.Close)
	return p
}

func TestSequentialRequestsReuseOneSocket(t *testing.T) {
	server := echoPool(t)
	p := newPool(server.address, 8, time.Second)
	defer p.Close()
	for i := range 16 {
		if err := p.exchange(t.Context(), false, func(s *session) error {
			if s.id != uint32(i+1) {
				t.Errorf("request %d got id %d", i, s.id)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if p.Opened.Load() != 1 || p.Reused.Load() != 15 {
		t.Fatal("sequential requests Opened extra connections")
	}
}

func TestPoolDisconnect(t *testing.T) {
	for _, retry := range []bool{false, true} {
		p := echoPool(t)
		err := p.exchange(t.Context(), false, func(*session) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		err = p.exchange(t.Context(), retry, func(s *session) error {
			calls++
			if calls == 1 {
				return io.EOF
			}
			if s.id != 1 {
				t.Error("expected a fresh connection")
			}
			return nil
		})
		if retry && (err != nil || calls != 2) {
			t.Errorf("retry %v, calls %d", err, calls)
		}
		if !retry && (!errors.Is(err, io.EOF) || calls != 1) {
			t.Errorf("unsafe retry %v, calls %d", err, calls)
		}
	}
}

func TestPoolCancellation(t *testing.T) {
	p := echoPool(t)
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.exchange(ctx, false, func(s *session) error {
			close(started)
			_, err := s.Read(make([]byte, 1))
			return err
		})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatal(err)
	}
	waiting, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	err := p.exchange(waiting, false, func(*session) error { t.Error("exceeded connection bound"); return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := p.exchange(t.Context(), false, func(*session) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if p.Opened.Load() != 2 {
		t.Error("recycled cancelled stream")
	}
}

func TestNoReplayAfterPublishing(t *testing.T) {
	p := echoPool(t)
	if err := p.exchange(t.Context(), false, func(*session) error { return nil }); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := p.exchange(t.Context(), true, func(s *session) error {
		calls++
		s.published = true
		return io.ErrUnexpectedEOF
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) || calls != 1 {
		t.Fatalf("partial response replayed: %v, calls %d", err, calls)
	}
}
