package setup

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	// Both ports are in use on a healthy host that is serving.
	if status, detail := checkPort(addr); status != Warn || !strings.Contains(detail, "in use") {
		t.Errorf("in use: %s %q", status, detail)
	}
	ln.Close()
	if status, detail := checkPort(addr); status != OK {
		t.Errorf("free: %s %q", status, detail)
	}
	for _, addr := range []string{"192.0.2.1:3260", "8080"} { // not this host's; no port
		if status, detail := checkPort(addr); status != Fatal {
			t.Errorf("%s: %s %q", addr, status, detail)
		}
	}
}

// TestCheckHealth: the appliance answers 200 while a reservation is not in
// effect, and so does an unrelated web server on the port.
func TestCheckHealth(t *testing.T) {
	var code int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/health" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		w.WriteHeader(code)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		code   int
		body   string
		status Status
		detail string
	}{
		{"ok", 200, `{"status":"ok"}`, OK, "HTTP 200"},
		{"warning", 200, `{"status":"warning","pr_unbound":["v"]}`, Warn, "pr_unbound"},
		{"degraded", 503, `{"status":"degraded","error":"x"}`, Fatal, `"error":"x"`},
		{"not an appliance", 200, `<html>`, Fatal, "not as an appliance"},
		{"no verdict", 200, `{}`, Fatal, "HTTP 200"},
		{"unknown verdict", 200, `{"status":"fine"}`, Fatal, "fine"},
		{"contradiction", 500, `{"status":"ok"}`, Fatal, "HTTP 500"},
		{"trailing data", 200, `{"status":"ok"} {"status":"degraded"}`, Fatal, "not as an appliance"},
	} {
		code, body = tc.code, tc.body
		status, detail := checkHealth("127.0.0.1:" + port)
		if status != tc.status || !strings.Contains(detail, tc.detail) {
			t.Errorf("%s: %s %q", tc.name, status, detail)
		}
	}
	code, body = 200, `{"status":"ok"}`
	for _, listen := range []string{":" + port, "0.0.0.0:" + port} {
		if status, detail := checkHealth(listen); status != OK {
			t.Errorf("%s: %s %q", listen, status, detail)
		}
	}
	for _, listen := range []string{"", "8080"} {
		if status, detail := checkHealth(listen); status != Fatal {
			t.Errorf("%q: %s %q", listen, status, detail)
		}
	}
	srv.Close()
	if status, detail := checkHealth("127.0.0.1:" + port); status != Fatal {
		t.Errorf("nothing there: %s %q", status, detail)
	}

	six, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 here: %v", err)
	}
	srv = &httptest.Server{Listener: six, Config: &http.Server{Handler: srv.Config.Handler}}
	srv.Start()
	defer srv.Close()
	_, port, _ = net.SplitHostPort(six.Addr().String())
	if status, detail := checkHealth("[::]:" + port); status != OK {
		t.Errorf("wildcard on an IPv6-only listener: %s %q", status, detail)
	}
}

func TestReport(t *testing.T) {
	for _, tc := range []struct {
		status Status
		failed bool
		result string
	}{
		{OK, false, "RESULT: READY."},
		{Warn, false, "READY with 1 warning(s)"},
		{Fatal, true, "NOT READY"},
	} {
		var b strings.Builder
		if failed := (Report{{"a", OK, ""}, {"b", tc.status, ""}}).Fprint(&b); failed != tc.failed || !strings.Contains(b.String(), tc.result) {
			t.Errorf("%s: failed=%v\n%s", tc.status, failed, b.String())
		}
	}
}
