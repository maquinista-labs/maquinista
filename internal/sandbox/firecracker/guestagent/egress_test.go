//go:build linux

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// waitUntil polls check until it holds or the shared test timeout expires.
func waitUntil(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition did not hold in time")
}

// serveEgressTest starts the real forwarder on an ephemeral loopback address
// (the fixed 3128 belongs to production wiring and may be owned by a real
// proxy on the dev host); each host dial hands the test the host end of a
// real loopback TCP pair so the test plays the host side without a VM. It
// returns the address to dial.
//
// TCP, not net.Pipe: the half-close contract (a client that finished sending
// must still receive its reply) rides on CloseWrite, and net.Pipe has no
// half-close at all — a pipe-based fake would pass while the property it is
// supposed to prove goes untested.
func serveEgressTest(t *testing.T, dial egressDialer, dials chan<- net.Conn) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	addr := ln.Addr().String()
	t.Cleanup(func() { ln.Close() })
	go serveEgressForwarder(ln, func(ctx context.Context) (net.Conn, error) {
		up, host, err := tcpPair()
		if err != nil {
			return nil, err
		}
		// The channel is diagnostic, never a backpressure point: a retrying
		// dialer may create more than the buffer holds before the test reads.
		select {
		case dials <- host:
		default:
			host.Close()
		}
		if dial == nil {
			return up, nil
		}
		return dial(ctx)
	})
	return addr
}

// tcpPair returns two connected loopback TCP conns: (forwarder side, host side).
func tcpPair() (net.Conn, net.Conn, error) {
	pairLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	defer pairLn.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, aerr := pairLn.Accept()
		if aerr != nil {
			return
		}
		accepted <- c
	}()

	up, err := net.Dial("tcp", pairLn.Addr().String())
	if err != nil {
		return nil, nil, err
	}
	select {
	case host := <-accepted:
		return up, host, nil
	case <-time.After(testTimeout):
		up.Close()
		return nil, nil, errors.New("tcpPair: accept timed out")
	}
}

// TestEgressForwarderRoundTrip is the core contract: one guest connection
// maps to exactly one host connection, bytes flow both ways, and a closed
// client tears both ends down instead of leaking the vsock conn.
func TestEgressForwarderRoundTrip(t *testing.T) {
	dials := make(chan net.Conn, 4)
	addr := serveEgressTest(t, nil, dials)

	client, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial loopback: %v", err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	var host net.Conn
	select {
	case host = <-dials:
	case <-time.After(testTimeout):
		t.Fatal("forwarder did not dial the host for the client conn")
	}
	defer host.Close()

	buf := make([]byte, 4)
	host.SetReadDeadline(time.Now().Add(testTimeout))
	if _, err := io.ReadFull(host, buf); err != nil {
		t.Fatalf("read ping: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("host read %q, want ping", buf)
	}

	host.SetWriteDeadline(time.Now().Add(testTimeout))
	if _, err := host.Write([]byte("pong")); err != nil {
		t.Fatalf("host write: %v", err)
	}
	client.SetReadDeadline(time.Now().Add(testTimeout))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("client read: %v", err)
	}
	if string(buf) != "pong" {
		t.Fatalf("client read %q, want pong", buf)
	}

	// Exactly one host dial per client connection — no retry storm.
	select {
	case extra := <-dials:
		t.Fatalf("unexpected extra host dial: %v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// Closing the client tears both ends down: the forwarder must drop its
	// host-side conn (a read on our pipe end fails) instead of parking on
	// it forever.
	client.Close()
	waitUntil(t, func() bool {
		host.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, err := host.Read(buf)
		return err != nil
	})
}

// TestEgressForwarderHalfClose: a client half-close must reach the host as
// end-of-stream on the forwarder's write side AND must not tear down the
// reverse direction — the reply still has to get back. The naive "wait for
// both io.Copy" proxy deadlocks exactly here.
func TestEgressForwarderHalfClose(t *testing.T) {
	dials := make(chan net.Conn, 4)
	addr := serveEgressTest(t, nil, dials)

	client, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial loopback: %v", err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("req")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	tcp := client.(*net.TCPConn)
	if err := tcp.CloseWrite(); err != nil {
		t.Fatalf("client half-close: %v", err)
	}

	host := <-dials
	buf := make([]byte, 3)
	host.SetReadDeadline(time.Now().Add(testTimeout))
	if _, err := io.ReadFull(host, buf); err != nil {
		t.Fatalf("read req: %v", err)
	}
	if string(buf) != "req" {
		t.Fatalf("host read %q, want req", buf)
	}

	// Half-close propagated: after draining the request, the host side sees
	// EOF (not a hang, not a reset).
	host.SetReadDeadline(time.Now().Add(testTimeout))
	n, err := host.Read(buf)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("host read after half-close = (%d, %v), want (0, EOF)", n, err)
	}

	// The reverse direction survives the half-close.
	host.SetWriteDeadline(time.Now().Add(testTimeout))
	if _, err := host.Write([]byte("resp")); err != nil {
		t.Fatalf("host write: %v", err)
	}
	client.SetReadDeadline(time.Now().Add(testTimeout))
	rb := make([]byte, 4)
	if _, err := io.ReadFull(client, rb); err != nil {
		t.Fatalf("client read: %v", err)
	}
	if string(rb) != "resp" {
		t.Fatalf("client read %q, want resp", rb)
	}
}

// TestEgressForwarderDialFailureClosesClient: a failed host dial (the probe
// run-log showed FC answers a dead port by closing without OK) must close
// the client conn promptly — the proxied client sees refused-proxy
// semantics, not a hang.
func TestEgressForwarderDialFailureClosesClient(t *testing.T) {
	dials := make(chan net.Conn, 4)
	addr := serveEgressTest(t, func(context.Context) (net.Conn, error) {
		return nil, errors.New("host listener down")
	}, dials)

	client, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial loopback: %v", err)
	}
	defer client.Close()

	client.SetReadDeadline(time.Now().Add(testTimeout))
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("client read err = %v, want EOF from prompt forwarder close", err)
	}
}

// TestEgressForwarderDialRetrySucceeds: the MAQ-357 failure class — the host
// side of the egress channel resets a dial (listener re-served, transient
// muxer reset) — must NOT kill the client request. The forwarder retries the
// host dial with backoff and the request completes on the later attempt.
func TestEgressForwarderDialRetrySucceeds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()

	hosts := make(chan net.Conn, 1)
	attempts := 0
	go serveEgressForwarder(ln, func(context.Context) (net.Conn, error) {
		attempts++
		if attempts < 3 {
			return nil, errors.New("connection reset by peer")
		}
		up, host, err := tcpPair()
		if err != nil {
			return nil, err
		}
		hosts <- host
		return up, nil
	})

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial loopback: %v", err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	var host net.Conn
	select {
	case host = <-hosts:
	case <-time.After(testTimeout):
		t.Fatalf("forwarder did not recover the host dial after transient failures (attempts=%d)", attempts)
	}
	defer host.Close()
	if attempts != 3 {
		t.Fatalf("host dial attempts = %d, want 3 (two resets then success)", attempts)
	}

	buf := make([]byte, 4)
	host.SetReadDeadline(time.Now().Add(testTimeout))
	if _, err := io.ReadFull(host, buf); err != nil {
		t.Fatalf("read ping: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("host read %q, want ping", buf)
	}

	host.SetWriteDeadline(time.Now().Add(testTimeout))
	if _, err := host.Write([]byte("pong")); err != nil {
		t.Fatalf("host write: %v", err)
	}
	client.SetReadDeadline(time.Now().Add(testTimeout))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("client read after retry: %v", err)
	}
	if string(buf) != "pong" {
		t.Fatalf("client read %q, want pong", buf)
	}
}

// TestEgressStartFailureNonFatal: boot wiring must tolerate a broken
// forwarder — with the port already taken, startEgressForwarder logs and
// returns, keeping PID 1 (and the dialer, which must never fire) intact.
func TestEgressStartFailureNonFatal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("squat loopback: %v", err)
	}
	defer ln.Close()

	startEgressForwarderOn(ln.Addr().String(), func(context.Context) (net.Conn, error) {
		t.Error("dialer called despite bind failure")
		return nil, nil
	})
	// Returning without panicking is the assertion: PID 1 survives.
}
