package appliance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/applianceclient"
	"github.com/cwedgwood/glitr/applog"
)

// TestAnAbandonedRequestChangesNothing: its client was told that it failed, and may
// have undone it since, so it must not run once it gets the lock.
func TestAnAbandonedRequestChangesNothing(t *testing.T) {
	c, e := eventCoordinator(t)
	ctx := context.Background()
	for _, name := range []string{"free", "used"} {
		if _, _, err := c.Create(ctx, KindVolume, CreateRequest{Name: name, Size: MinVolumeSize}); err != nil {
			t.Fatal(err)
		}
		c.st.Hosts = append(c.st.Hosts, &Host{UUID: newUUID(), Name: name,
			Bindings: Bindings{IQNs: []string{"iqn.2026-01.test:" + name}}})
	}
	used, host := c.objectByName(KindVolume, "used"), c.hostByName("used")
	c.st.Connections = append(c.st.Connections, &Connection{ObjectUUID: used.UUID, HostUUID: host.UUID, LUN: 1})
	state := func() []byte {
		b, err := json.Marshal(c.st)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := state()

	gone, cancel := context.WithCancel(ctx)
	cancel()
	h := Handler(c)
	for _, tc := range []struct{ route, path, body string }{
		{"PUT /target/portals", "", `{"portals":["10.9.9.9"]}`},
		{"POST /volumes", "", `{"name":"new","size":1048576}`},
		{"PATCH /volumes/{name}", "/volumes/free", `{"name":"other"}`},
		{"DELETE /volumes/{name}", "/volumes/free", ""},
		{"POST /volumes/{name}/resize", "/volumes/free/resize", `{"size":2097152}`},
		{"POST /volumes/{name}/clear-reservation", "/volumes/free/clear-reservation", `{"confirm":"free"}`},
		{"POST /volumes/{name}/connections", "/volumes/free/connections", `{"host":"free","lun":2}`},
		{"DELETE /volumes/{name}/connections/{host}", "/volumes/used/connections/used", ""},
		{"POST /hosts", "", `{"name":"new"}`},
		{"PATCH /hosts/{name}", "/hosts/free", `{"name":"other"}`},
		{"PUT /hosts/{name}/iqns", "/hosts/free/iqns", `{"iqns":[]}`},
		{"PATCH /hosts/{name}/iqns", "/hosts/free/iqns", `{"add":["iqn.2026-01.test:more"]}`},
		{"DELETE /hosts/{name}", "/hosts/free", ""},
	} {
		method, path, _ := strings.Cut(tc.route, " ")
		if tc.path != "" {
			path = tc.path
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(gone, method, APIPrefix+path, strings.NewReader(tc.body)))
		var body struct{ Code string }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != CodeRequestAbandoned {
			t.Errorf("%s: HTTP %d %s", tc.route, rec.Code, rec.Body)
		}
		if !bytes.Equal(state(), before) {
			t.Fatalf("%s: changed the database", tc.route)
		}
	}
	// It is the client's doing, so not an error of the appliance.
	last := e.find(t, eventHostDelete)
	want(t, last[len(last)-1], "level", "INFO")
	want(t, last[len(last)-1], "outcome", outcomeFailed)
}

// TestAClientThatGivesUpWhileItWaits, with a real connection: a body must not keep
// the server from noticing that the client has gone.
func TestAClientThatGivesUpWhileItWaits(t *testing.T) {
	c, _ := eventCoordinator(t)
	ctx := context.Background()
	v, _, err := c.Create(ctx, KindVolume, CreateRequest{Name: "v", Size: MinVolumeSize})
	if err != nil {
		t.Fatal(err)
	}
	c.st.Hosts = append(c.st.Hosts, &Host{UUID: newUUID(), Name: "h"})
	inner := Handler(c)
	arrived, finished := make(chan context.Context, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- r.Context()
		inner.ServeHTTP(w, r)
		finished <- struct{}{}
	}))
	defer srv.Close()
	cl, err := applianceclient.New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func(context.Context) error{
		"delete": func(ctx context.Context) error { return cl.Delete(ctx, applianceclient.KindVolume, "v") },
		"connect": func(ctx context.Context) error {
			_, _, err := cl.Connect(ctx, applianceclient.KindVolume, "v", "h", 1)
			return err
		},
	} {
		c.mu.Lock() // another operation
		callCtx, giveUp := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() { result <- call(callCtx) }()
		served := <-arrived
		giveUp()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", name, err)
		}
		<-served.Done()
		c.mu.Unlock()
		<-finished
		if _, err := c.Get(KindVolume, v.UUID); err != nil || len(c.st.Connections) != 0 {
			t.Errorf("%s ran after its client had gone: %v, %d connections", name, err, len(c.st.Connections))
		}
	}
}

// TestAStartedOperationIsNotAbandoned: it must not stop halfway.
func TestAStartedOperationIsNotAbandoned(t *testing.T) {
	c := &Coordinator{}
	parent, cancel := context.WithCancel(applog.WithRequestID(context.Background(), "abc"))
	ctx, err := c.lockFor(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer c.mu.Unlock()
	cancel()
	if ctx.Err() != nil || applog.RequestID(ctx) != "abc" {
		t.Errorf("err %v, request id %q", ctx.Err(), applog.RequestID(ctx))
	}
}
