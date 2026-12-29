package main

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

func TestMultiListener(t *testing.T) {
	lnA := newMockListener()
	lnB := newMockListener()
	mln := newMultiListener(lnA, lnB)
	defer mln.Close()

	close(lnA.blockClose)
	close(lnB.blockClose)

	var (
		conns []net.Conn
		err   error
	)
	done := make(chan struct{})
	go func() {
		conns, err = collectAccept(mln)
		close(done)
	}()

	connA := &mockConn{name: "A"}
	lnA.ch <- connA

	connB := &mockConn{name: "B"}
	lnB.ch <- connB

	if err := mln.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}

	<-done
	wantConns := []net.Conn{connA, connB}
	if !connListEqual(conns, wantConns) {
		t.Errorf("got conns %v, want %v", conns, wantConns)
	}
	if wantErr := net.ErrClosed; err != wantErr {
		t.Errorf("got error %v, want %v", err, wantErr)
	}
}

func TestMultiListener_halfClosed(t *testing.T) {
	lnA := newMockListener()
	lnB := newMockListener()
	mln := newMultiListener(lnA, lnB)
	defer mln.Close()

	ch := make(chan net.Conn)
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		for {
			var c net.Conn
			c, err = mln.Accept()
			if err != nil {
				break
			}
			ch <- c
		}
	}()

	connA := &mockConn{name: "A"}
	lnA.ch <- connA

	lnErr := fmt.Errorf("listener A error")
	lnA.closeWithError(lnErr)

	if c := <-ch; c != connA {
		t.Errorf("Accept() = %v, want %v", c, connA)
	}

	connB := &mockConn{name: "B"}
	lnB.ch <- connB

	if c := <-ch; c != connB {
		t.Errorf("Accept() = %v, want %v", c, connB)
	}

	close(lnA.blockClose)
	close(lnB.blockClose)

	if err := mln.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}

	<-done
	if !errors.Is(err, lnErr) {
		t.Errorf("got error %q, want %q", err, lnErr)
	}
}

func collectAccept(ln net.Listener) ([]net.Conn, error) {
	var conns []net.Conn
	for {
		c, err := ln.Accept()
		if err != nil {
			return conns, err
		}
		conns = append(conns, c)
	}
}

func connListEqual(la []net.Conn, lb []net.Conn) bool {
	if len(la) != len(lb) {
		return false
	}

	ma := make(map[net.Conn]struct{}, len(la))
	for _, c := range la {
		ma[c] = struct{}{}
	}

	for _, c := range lb {
		if _, ok := ma[c]; !ok {
			return false
		}
	}

	return true
}

type mockListener struct {
	ch         chan net.Conn
	blockClose chan struct{}
	err        error
	closeOnce  sync.Once
}

func newMockListener() *mockListener {
	return &mockListener{
		ch:         make(chan net.Conn),
		blockClose: make(chan struct{}),
	}
}

func (ln *mockListener) Accept() (net.Conn, error) {
	conn, ok := <-ln.ch
	if !ok {
		return nil, ln.err
	}
	return conn, nil
}

func (ln *mockListener) Close() error {
	ln.closeWithError(nil)
	<-ln.blockClose
	return nil
}

func (ln *mockListener) closeWithError(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	ln.closeOnce.Do(func() {
		ln.err = err
		close(ln.ch)
	})
}

func (*mockListener) Addr() net.Addr {
	panic("unimplemented")
}

type mockConn struct {
	name string
}

func (c *mockConn) String() string {
	return fmt.Sprintf("mockConn<%v>", c.name)
}

func (*mockConn) Read([]byte) (int, error) {
	panic("unimplemented")
}

func (*mockConn) Write([]byte) (int, error) {
	panic("unimplemented")
}

func (*mockConn) LocalAddr() net.Addr {
	panic("unimplemented")
}

func (*mockConn) RemoteAddr() net.Addr {
	panic("unimplemented")
}

func (*mockConn) SetDeadline(time.Time) error {
	panic("unimplemented")
}

func (*mockConn) SetReadDeadline(time.Time) error {
	panic("unimplemented")
}

func (*mockConn) SetWriteDeadline(time.Time) error {
	panic("unimplemented")
}

func (*mockConn) Close() error {
	return nil
}
