package tunnel

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func finishesWithin(t *testing.T, d time.Duration, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", name, d)
	}
}

func TestStopAllReturnsWithIdleListener(t *testing.T) {
	m := NewManager()
	port := freePort(t)
	if _, err := m.CreateLocal(context.Background(), port, "127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}

	finishesWithin(t, 2*time.Second, "StopAll", m.StopAll)

	if len(m.List()) != 0 {
		t.Errorf("tunnels after StopAll = %d, want 0", len(m.List()))
	}
	// The port must be released so the command can be re-run.
	l, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("port %d still in use after StopAll: %v", port, err)
	}
	_ = l.Close()
}

func TestStopReturnsWithIdleListener(t *testing.T) {
	m := NewManager()
	port := freePort(t)
	if _, err := m.CreateLocal(context.Background(), port, "127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}

	finishesWithin(t, 2*time.Second, "Stop", func() {
		if err := m.Stop(port); err != nil {
			t.Error(err)
		}
	})
}
