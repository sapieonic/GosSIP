package app

import (
	"net"
	"testing"
	"time"
)

// The listener closes connections over its total cap at accept and gives a slot back when
// a connection closes (audit DOS-3).
func TestLimitListenerTotalCapAndRelease(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := newLimitListener(inner, 3, 10)
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 10)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	var clients []net.Conn
	for range 5 {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		clients = append(clients, c)
	}
	t.Cleanup(func() {
		for _, c := range clients {
			_ = c.Close()
		}
	})
	var held []net.Conn
	for range 3 {
		select {
		case c := <-accepted:
			held = append(held, c)
		case <-time.After(2 * time.Second):
			t.Fatal("connection within the cap not accepted")
		}
	}
	closed := 0
	for _, c := range clients {
		if closedSoon(c, 50*time.Millisecond) {
			closed++
		}
	}
	if closed != 2 {
		t.Fatalf("%d connections closed at accept, want 2", closed)
	}
	_ = held[0].Close()
	_ = held[0].Close() // a second Close does not give a second slot back
	c, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	select {
	case a := <-accepted:
		_ = a.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("slot not given back after Close")
	}
	if ln.total != 2 {
		t.Fatalf("total %d after a release and an accept-and-close, want 2", ln.total)
	}
}
