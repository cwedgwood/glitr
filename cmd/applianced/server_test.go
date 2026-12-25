package main

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cwedgwood/glitr/appliance"
	"github.com/cwedgwood/glitr/applog"
)

// TestRESTServerDropsASilentClient: a client that connects and sends nothing, as
// after a network partition, must not hold its connection until a restart.
func TestRESTServerDropsASilentClient(t *testing.T) {
	srv := newRESTServer("127.0.0.1:0", http.NotFoundHandler(), testLogHandler(t))
	if srv.ReadHeaderTimeout <= 0 {
		t.Fatal("no ReadHeaderTimeout: a client that never sends a request line " +
			"holds this connection forever")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go srv.Serve(ln)
	defer srv.Close()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	slack := 3 * time.Second
	if err := conn.SetReadDeadline(time.Now().Add(srv.ReadHeaderTimeout + slack)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	_, err = conn.Read(buf)
	if err == nil {
		t.Fatalf("the server sent data to a client that never made a request")
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection was still open %v after opening it without sending a "+
			"request; ReadHeaderTimeout is %v but nothing enforced it",
			srv.ReadHeaderTimeout+slack, srv.ReadHeaderTimeout)
	}
	// Any other error (EOF / connection reset) means the server hung up, which
	// is the required behaviour.
}

// TestRESTServerStillServesRealRequests: the limits are not in their way.
func TestRESTServerStillServesRealRequests(t *testing.T) {
	srv := newRESTServer("127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"ok"}`))
	}), testLogHandler(t))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go srv.Serve(ln)
	defer srv.Close()

	resp, err := http.Get("http://" + ln.Addr().String() + appliance.APIPrefix + "/health")
	if err != nil {
		t.Fatalf("an ordinary request must still succeed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("got HTTP %d", resp.StatusCode)
	}
	if srv.WriteTimeout < 10*time.Second {
		t.Errorf("WriteTimeout is %v, tight enough to risk truncating a real response; "+
			"the reason it can be generous is that no endpoint here streams or blocks",
			srv.WriteTimeout)
	}
}

// TestRunServerWaitsForInFlightHandlers: the process ends when runServer returns,
// and a handler can be in the middle of changing the kernel.
func TestRunServerWaitsForInFlightHandlers(t *testing.T) {
	var finished atomic.Bool
	const handlerWork = 300 * time.Millisecond

	started := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(handlerWork)
		finished.Store(true)
		w.WriteHeader(http.StatusOK)
	})}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runServer(slog.Default(), func() error { return srv.Serve(ln) }, srv, stop, closed(), 5*time.Second)
	}()

	// Put a request in flight, then signal shutdown while it is still running.
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler never started; the fixture is wrong")
	}
	close(stop)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("clean shutdown must not error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServer never returned")
	}

	if !finished.Load() {
		t.Error("runServer returned while a handler was still running: the drain was " +
			"started but never joined, so the process would exit mid-reconcile")
	}
}

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// TestRunServerWaitsForARecheck: it can be in the middle of changing the kernel,
// and can be stuck there.
func TestRunServerWaitsForARecheck(t *testing.T) {
	for _, tc := range []struct{ check, want time.Duration }{
		{3 * time.Second, 3 * time.Second},
		{time.Hour, 5 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			rechecked := make(chan struct{})
			time.AfterFunc(tc.check, func() { close(rechecked) })
			var log strings.Builder
			start := time.Now()
			if err := runServer(slog.New(slog.NewTextHandler(&log, nil)), func() error { return http.ErrServerClosed },
				&http.Server{}, closed(), rechecked, 5*time.Second); err != nil {
				t.Error(err)
			}
			if got := time.Since(start); got != tc.want {
				t.Errorf("a check of %s: waited %s, want %s", tc.check, got, tc.want)
			}
			if got := strings.Contains(log.String(), "lifecycle.drain_failed"); got != (tc.check > tc.want) {
				t.Errorf("a check of %s: logged %q", tc.check, log.String())
			}
		})
	}
}

// TestNoRecheckAfterStop: a tick can be waiting when the one that is running ends.
func TestNoRecheckAfterStop(t *testing.T) {
	for range 50 { // select picks at random
		synctest.Test(t, func(t *testing.T) {
			stop, checks := make(chan struct{}), 0
			recheck(time.Second, stop, func() {
				if checks++; checks == 2 {
					close(stop)
					time.Sleep(3 * time.Second)
				}
			})
			if checks != 2 {
				t.Fatalf("%d checks, want none after the second, which stopped them", checks)
			}
		})
	}
}

// TestRunServerReturnsAListenerError: nothing closes stop then.
func TestRunServerReturnsAListenerError(t *testing.T) {
	srv := &http.Server{Handler: http.NotFoundHandler()}
	want := errors.New("listener exploded")

	done := make(chan error, 1)
	go func() {
		done <- runServer(slog.Default(), func() error { return want }, srv,
			make(chan struct{}), closed(), time.Second)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Errorf("got %v, want the serve error propagated", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a serve error must not block on the drain: nothing will close stop")
	}
}

// TestStartedMeansTheAddressIsBound: "started" must not be logged by a daemon
// that is about to exit because the port is taken.
func TestStartedMeansTheAddressIsBound(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Addr: ln.Addr().String()}
	if err := listenAndServe(srv, func() { t.Error("started although the port is taken") }); err == nil {
		t.Fatal("serving on a taken port must fail")
	}

	ln.Close()
	bound := false
	err = listenAndServe(srv, func() {
		conn, err := net.Dial("tcp", srv.Addr)
		if err == nil {
			bound = true
			conn.Close()
		}
		srv.Close()
	})
	if !errors.Is(err, http.ErrServerClosed) || !bound {
		t.Errorf("started with the address bound = %v, then %v", bound, err)
	}
}

// testLogHandler gives newRESTServer a handler for http.Server.ErrorLog
// without putting net/http's internal chatter on the test output.
func testLogHandler(t *testing.T) slog.Handler {
	t.Helper()
	_, h, err := applog.New(applog.Options{Out: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	return h
}
