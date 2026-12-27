package appliance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// blockedLog is a log writer that never returns until release is closed.
type blockedLog struct{ release chan struct{} }

func (b blockedLog) Write(p []byte) (int, error) { <-b.release; return len(p), nil }

// TestABlockedAccessLogDoesNotHoldUpAProbe: a degraded probe is logged as an
// error, and must be answered first. Two probes, because the first one's
// connection stays blocked and must not be reused.
func TestABlockedAccessLogDoesNotHoldUpAProbe(t *testing.T) {
	c := bareCoordinator(t)
	c.lastReconcileErr = errors.New("configfs is unreachable")
	c.publish(context.Background(), nil)
	log := blockedLog{make(chan struct{})}
	l, _, err := applog.New(applog.Options{Out: log})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(applog.AccessLog(l, Handler(c)))
	defer srv.Close()
	defer close(log.release)

	client := &http.Client{Timeout: 5 * time.Second}
	for i := range 2 {
		resp, err := client.Get(srv.URL + APIPrefix + "/health")
		if err != nil {
			t.Fatalf("probe %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("probe %d: HTTP %d %q, %v", i, resp.StatusCode, body, err)
		}
	}
}

// TestHealthSnapshotIsAtomic: a verdict must never be served with warnings
// from another generation. An "ok" beside the previous generation's warnings
// would hide a reservation that is no longer in effect.
//
// Each generation is a good reconcile, which publishes its number in every
// warning, then a failed one, which publishes it as the detail and leaves the
// warnings alone. So the numbers in a snapshot always agree, and once a
// generation has been seen degraded only a later one can be ok.
func TestHealthSnapshotIsAtomic(t *testing.T) {
	// Every publish carries a newly-seen warning, and each is logged.
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	c := &Coordinator{}
	publish := func(gen int) {
		s := []string{strconv.Itoa(gen)}
		c.noteReconciled(context.Background(), "full", lio.Report{}, nil, s, s, nil)
		c.noteReconciled(context.Background(), "full", lio.Report{}, errors.New(s[0]), nil, nil, nil)
	}
	publish(1)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for gen := 2; ; gen++ {
			select {
			case <-stop:
				return
			default:
				publish(gen)
			}
		}
	})
	defer wg.Wait()
	defer close(stop)

	degradedAt := 0
	for range 20000 {
		h := c.HealthSnapshot()
		if len(h.PRUnbound) != 1 || !slices.Equal(h.PRUnbound, h.PRStranded) {
			t.Fatalf("torn snapshot: unbound %v with stranded %v", h.PRUnbound, h.PRStranded)
		}
		gen, err := strconv.Atoi(h.PRUnbound[0])
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case h.Degraded && h.Detail != h.PRUnbound[0]:
			t.Fatalf("torn snapshot: verdict of generation %s with the warnings of %d", h.Detail, gen)
		case h.Degraded:
			degradedAt = gen
		case h.Detail != "" || gen <= degradedAt:
			t.Fatalf("torn snapshot: ok (detail %q) with the warnings of generation %d, "+
				"already seen degraded at %d", h.Detail, gen, degradedAt)
		}
	}
}

// Every caller owns the lists it is given.
func TestChangingAHealthSnapshotChangesNoOther(t *testing.T) {
	c := &Coordinator{}
	eachList := func(h *Health, do func(name string, l reflect.Value)) {
		v := reflect.ValueOf(h).Elem()
		for i := range v.NumField() {
			if v.Field(i).Kind() == reflect.Slice {
				do(v.Type().Field(i).Name, v.Field(i))
			}
		}
	}
	var h Health
	// text is what an element says: itself, or its first field.
	text := func(l reflect.Value) reflect.Value {
		if e := l.Index(0); e.Kind() == reflect.Struct {
			return e.Field(0)
		}
		return l.Index(0)
	}
	eachList(&h, func(_ string, l reflect.Value) {
		l.Set(reflect.MakeSlice(l.Type(), 1, 1))
		text(l).SetString("as published")
	})
	c.health.Store(&h)

	got := c.HealthSnapshot()
	eachList(&got, func(_ string, l reflect.Value) { text(l).SetString("changed") })
	again := c.HealthSnapshot()
	eachList(&again, func(name string, l reflect.Value) {
		if s := text(l).String(); s != "as published" {
			t.Errorf("%s of the next snapshot is %q", name, s)
		}
	})
}

// TestRecheckPRSkipsWhenBusy: the periodic re-verify must not queue behind an
// in-flight mutation. c.mu is held across reconcile, whose configfs work can
// block uncancellably in the kernel, so a blocking ticker would pile up
// goroutines on a lock that may never be released -- and the reconcile
// publishes its own fresher result on the way out anyway.
func TestRecheckPRSkipsWhenBusy(t *testing.T) {
	c := &Coordinator{}
	c.mu.Lock() // stand in for a reconcile in flight

	done := make(chan struct{})
	go func() {
		c.RecheckPR(context.Background()) // must return immediately, not block on c.mu
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RecheckPR blocked while a mutation held c.mu; it must skip the tick")
	}
	c.mu.Unlock()
}

// TestRecheckPRKeepsWarningsWhileDegraded: the failed reconcile kept the last
// established warnings, and a tree that does not match the db cannot refute them.
func TestRecheckPRKeepsWarningsWhileDegraded(t *testing.T) {
	c, _, _ := stageHolderAt(t, "")
	ctx := context.Background()
	c.noteReconciled(ctx, "full", lio.Report{}, nil, []string{"vol-1: not in effect"}, nil, nil)
	checked := c.HealthSnapshot().CheckedAt
	c.noteReconciled(ctx, "full", lio.Report{}, errors.New("configfs write failed"), nil, nil, nil)

	c.RecheckPR(ctx)
	h := c.HealthSnapshot()
	if len(h.PRUnbound) != 1 {
		t.Errorf("pr_unbound = %q, want the warning kept", h.PRUnbound)
	}
	if !h.CheckedAt.Equal(checked) {
		t.Error("nothing was established, so pr_checked_at must not advance")
	}

	c.lastReconcileErr = nil
	c.RecheckPR(ctx)
	if got := c.HealthSnapshot(); len(got.PRUnbound) != 0 {
		t.Errorf("pr_unbound = %q after recovery, want it rechecked", got.PRUnbound)
	}
}

// TestHealthSnapshotReportsCheckTime: "no pr_unbound" is ambiguous between
// "checked, nothing wrong" and "never successfully checked" once the check is
// periodic rather than per-request, so the timestamp has to be exposed.
func TestHealthSnapshotReportsCheckTime(t *testing.T) {
	c := &Coordinator{}
	if got := c.HealthSnapshot(); !got.CheckedAt.IsZero() {
		t.Errorf("a coordinator that has never checked must report a zero time, got %v", got.CheckedAt)
	}
	now := time.Now()
	c.publish(context.Background(), func(h *Health) { h.CheckedAt = now })
	if got := c.HealthSnapshot(); !got.CheckedAt.Equal(now) {
		t.Errorf("CheckedAt = %v, want %v", got.CheckedAt, now)
	}
}

// TestHealthCheckedAtDiscriminatesWithinASecond pins the resolution of
// pr_checked_at AS THE HANDLER RENDERS IT.
//
// The field exists so a caller can tell "checked, nothing wrong" from "never
// successfully checked", and so a test can tell a fresh computation from a
// stale one re-served. Rendered as RFC3339 it had SECOND resolution, and a
// reconcile plus the /health read that follows it routinely land in the same
// second -- so two genuinely distinct checks stamped identically and the
// distinction the field exists for was unavailable.
//
// The first version of this test called time.Format itself and compared the
// two strings. That tested the standard library: reverting rest.go to
// time.RFC3339 left it passing. All three reviewers of the fix caught it --
// a regression test for a product change that never touches the product is
// the same fail-open shape as the assertion that prompted the change.
//
// It now drives Handler and reads pr_checked_at out of the response body.
func TestHealthCheckedAtDiscriminatesWithinASecond(t *testing.T) {
	base := time.Date(2026, 8, 1, 17, 40, 45, 0, time.UTC)
	// 94ms apart: the same second, so a second-resolution rendering cannot
	// tell them apart, which is precisely the case that broke.
	times := []time.Time{base.Add(3 * time.Millisecond), base.Add(97 * time.Millisecond)}

	var rendered []string
	for _, at := range times {
		c := &Coordinator{}
		c.publish(context.Background(), func(h *Health) { h.CheckedAt = at })

		rec := httptest.NewRecorder()
		Handler(c).ServeHTTP(rec, httptest.NewRequest("GET", APIPrefix+"/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("/health returned %d", rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decoding /health: %v (body %q)", err, rec.Body.String())
		}
		v, ok := body["pr_checked_at"].(string)
		if !ok {
			t.Fatalf("pr_checked_at missing or not a string in %v", body)
		}
		if _, err := time.Parse(time.RFC3339, v); err != nil {
			t.Errorf("pr_checked_at %q is not valid RFC3339: %v -- existing "+
				"consumers parse it with that layout", v, err)
		}
		rendered = append(rendered, v)
	}

	if rendered[0] == rendered[1] {
		t.Errorf("two checks %v apart both render as %q -- /health cannot "+
			"distinguish a fresh computation from a stale one re-served, which "+
			"is the only question this field exists to answer",
			times[1].Sub(times[0]), rendered[0])
	}

	// The negative control: these two instants MUST be indistinguishable at
	// second resolution, or the test would pass without the handler having
	// changed anything.
	if times[0].UTC().Format(time.RFC3339) != times[1].UTC().Format(time.RFC3339) {
		t.Fatal("the two sample times differ at second resolution, so this test " +
			"would pass against the old rendering too -- its premise is wrong")
	}
}

// TestStrandedReservationIsReportedButNotDegraded pins both halves of the
// contract.
//
// A stranded reservation is one that IS in effect, whose holder can no longer
// address it because its session identifier rotated. It must be visible --
// otherwise an operator waits for a holder that can never release -- but it
// must NOT read as degraded, because the fence is working. Marking it degraded
// would put a healthy appliance into a 503 for doing its job correctly.
//
// The field was added to the healthy body deliberately: unlike rejected db
// records, this condition does not set Degraded, so a field placed only on the
// degraded path would be unreachable. That mistake has been made in this file
// before.
func TestStrandedReservationIsReportedButNotDegraded(t *testing.T) {
	c := &Coordinator{}
	c.noteReconciled(context.Background(), "full", lio.Report{}, nil, nil, []string{
		"backstore/fileio/vol_x: reservation held by iqn.1993-08.org.debian:01:a " +
			"cannot be released by it",
	}, nil)

	h := c.HealthSnapshot()
	if len(h.PRStranded) != 1 {
		t.Fatalf("the stranded reservation must be reported, got %v", h.PRStranded)
	}
	if h.Degraded {
		t.Error("a stranded reservation is still ENFORCING, so the appliance is not " +
			"degraded; reporting it as such would 503 a healthy appliance for " +
			"fencing correctly")
	}

	rec := httptest.NewRecorder()
	Handler(c).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, APIPrefix+"/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["pr_stranded"]; !ok {
		t.Errorf("the healthy body must carry pr_stranded, or the field is unreachable "+
			"for a condition that never sets Degraded: %s", rec.Body.String())
	}
	if _, ok := body["pr_unbound"]; ok {
		t.Error("pr_unbound means a fence is NOT in effect and must not be conflated " +
			"with pr_stranded, which means it is")
	}
}

// TestHealthReportsFencingSignalsOnEveryPath pins two defects that made the
// fencing signals invisible in exactly the conditions they exist for.
//
// The verdict used to be "ok" with pr_unbound sitting in the same object: an
// ordinary monitor reads the status code or the status field, not every
// optional key, so the appliance reported itself healthy while a reservation
// somebody relied on was not in effect. And the degraded branch built its own
// body from scratch, dropping the fencing fields entirely -- a failed
// reconcile establishes nothing new about fencing, which is why
// noteReconciled KEEPS the previous warnings, and the
// handler then threw them away.
func TestHealthReportsFencingSignalsOnEveryPath(t *testing.T) {
	get := func(c *Coordinator) (int, map[string]any) {
		t.Helper()
		srv := httptest.NewServer(Handler(c))
		defer srv.Close()
		resp, err := http.Get(srv.URL + APIPrefix + "/health")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body
	}

	t.Run("unbound reservations are not reported as ok", func(t *testing.T) {
		c := &Coordinator{}
		// Through the production publisher, not by setting fields: a test that
		// stages state its own way can pass while the real path is broken.
		c.noteReconciled(context.Background(), "full", lio.Report{}, nil, []string{"vol0: saved registration did not bind"}, nil, nil)
		code, body := get(c)
		if body["status"] == "ok" {
			t.Error("a reservation that is not in effect was reported as status ok")
		}
		if body["pr_unbound"] == nil {
			t.Error("pr_unbound missing from the body")
		}
		// Still 200: the appliance is alive and serving, and a 503 would have
		// a liveness probe restart a working daemon without restoring
		// anything.
		if code != http.StatusOK {
			t.Errorf("status code %d, want 200 -- the appliance is serving", code)
		}
	})

	t.Run("degraded keeps the fencing fields", func(t *testing.T) {
		c := &Coordinator{}
		// Establish the warnings, THEN fail a reconcile. That is the real
		// sequence: noteReconciled keeps the previous
		// warnings because a failed reconcile learned nothing new about
		// fencing.
		c.noteReconciled(context.Background(), "full", lio.Report{}, nil, []string{"vol0: saved registration did not bind"}, []string{"vol1: holder cannot release"}, nil)
		c.noteReconciled(context.Background(), "full", lio.Report{}, errors.New("reconcile failed"), nil, nil, nil)
		code, body := get(c)
		if code != http.StatusServiceUnavailable {
			t.Errorf("status code %d, want 503", code)
		}
		if body["pr_unbound"] == nil {
			t.Error("pr_unbound was dropped from the degraded body -- the failure " +
				"that degrades the appliance is when fencing state matters most")
		}
		if body["pr_stranded"] == nil {
			t.Error("pr_stranded was dropped from the degraded body")
		}
	})

	t.Run("a clean appliance is still ok", func(t *testing.T) {
		if _, body := get(&Coordinator{}); body["status"] != "ok" {
			t.Errorf("a healthy appliance reported %v, want ok", body["status"])
		}
	})
}
