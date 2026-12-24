package benchmark

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// serve accepts connections on a local port and hands each one to handle.
func serve(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); handle(c) }()
		}
	}()
	return l.Addr().String()
}

func redisAnswering(reply string) func(net.Conn) {
	return func(c net.Conn) {
		r := bufio.NewReader(c)
		for {
			// "*1\r\n$4\r\nPING\r\n" is three lines.
			for i := 0; i < 3; i++ {
				if _, err := r.ReadString('\n'); err != nil {
					return
				}
			}
			if _, err := c.Write([]byte(reply)); err != nil {
				return
			}
		}
	}
}

var quick = Options{Duration: 200 * time.Millisecond, Concurrency: 2}

func withTarget(o Options, target string) Options { o.Target = target; return o }

func TestRedisPongIsHealthy(t *testing.T) {
	r, _ := BenchmarkRedis(context.Background(), withTarget(quick, serve(t, redisAnswering("+PONG\r\n"))))
	if r.SuccessOps == 0 || r.FailedOps != 0 || !r.Healthy() {
		t.Errorf("result = %+v, want only successes", r)
	}
}

func TestRedisErrorRepliesAreFailures(t *testing.T) {
	r, _ := BenchmarkRedis(context.Background(), withTarget(quick, serve(t, redisAnswering("-NOAUTH Authentication required.\r\n"))))
	if r.SuccessOps != 0 || r.FailedOps == 0 || r.Healthy() {
		t.Errorf("result = %+v, want -NOAUTH counted as failures", r)
	}
}

func TestUnreachableServiceIsNotHealthy(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	_ = l.Close() // nothing listens there now

	r, _ := BenchmarkRedis(context.Background(), withTarget(quick, addr))
	if r.Healthy() || r.FailedOps == 0 {
		t.Errorf("result = %+v, want failures and not healthy (it used to report 0%% errors)", r)
	}
	if !strings.Contains(FormatResult(r), "✗ No successful operations") {
		t.Errorf("verdict:\n%s", FormatResult(r))
	}
}

func TestPostgresNeedsAHandshakeReply(t *testing.T) {
	postgres := serve(t, func(c net.Conn) {
		buf := make([]byte, 8)
		if _, err := c.Read(buf); err == nil && string(buf) == string(pgSSLRequest) {
			_, _ = c.Write([]byte("N"))
		}
	})
	r, _ := BenchmarkPostgres(context.Background(), withTarget(quick, postgres))
	if r.SuccessOps == 0 || r.FailedOps != 0 {
		t.Errorf("real handshake: %+v, want successes", r)
	}

	// A proxy whose backend is down accepts TCP connections and closes them.
	deadProxy := serve(t, func(net.Conn) {})
	r, _ = BenchmarkPostgres(context.Background(), withTarget(quick, deadProxy))
	if r.SuccessOps != 0 || r.Healthy() {
		t.Errorf("accept-and-close proxy: %+v, want no successes (it used to report thousands)", r)
	}
}

func TestHTTPServerErrorsAreFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound) // a client error is still an answer
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	o := withTarget(quick, host)
	o.Path = "/broken"
	if r, _ := BenchmarkHTTP(context.Background(), o); r.SuccessOps != 0 || r.Healthy() {
		t.Errorf("5xx: %+v, want failures", r)
	}
	o.Path = "/missing"
	if r, _ := BenchmarkHTTP(context.Background(), o); r.SuccessOps == 0 || r.FailedOps != 0 {
		t.Errorf("4xx: %+v, want successes", r)
	}
}
