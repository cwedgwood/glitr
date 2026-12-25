package appliance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
)

// Tests for the operation, reconcile and health events.
//
// Each asserts on a JSON stream from a logger the test owns, which is the same
// path a daemon takes -- Config.Logger with applog's handler -- rather than a
// bespoke recorder that could pass while the real wiring is broken.

// events captures records emitted to a logger under test.
type events struct {
	buf bytes.Buffer
	log *slog.Logger
}

func newEvents(t *testing.T) *events {
	t.Helper()
	e := &events{}
	l, _, err := applog.New(applog.Options{Format: "json", Level: "debug", Out: &e.buf})
	if err != nil {
		t.Fatal(err)
	}
	e.log = l
	return e
}

// find returns every record with the given event name.
func (e *events) find(t *testing.T, name string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(e.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("a record was not valid JSON: %v\n%s", err, line)
		}
		if m["event"] == name {
			out = append(out, m)
		}
	}
	return out
}

// one returns the single record with the given name, failing otherwise.
func (e *events) one(t *testing.T, name string) map[string]any {
	t.Helper()
	got := e.find(t, name)
	if len(got) != 1 {
		t.Fatalf("want exactly one %s event, got %d\nstream:\n%s", name, len(got), e.buf.String())
	}
	return got[0]
}

func (e *events) none(t *testing.T, name string) {
	t.Helper()
	if got := e.find(t, name); len(got) != 0 {
		t.Fatalf("want no %s event, got %d\nstream:\n%s", name, len(got), e.buf.String())
	}
}

func want(t *testing.T, m map[string]any, key string, val any) {
	t.Helper()
	if got, ok := m[key]; !ok {
		t.Errorf("field %q is absent; a consumer cannot branch on a field that is not there\nrecord: %v", key, m)
	} else if got != val {
		t.Errorf("field %q = %v (%T), want %v (%T)", key, got, got, val, val)
	}
}

func eventCoordinator(t *testing.T) (*Coordinator, *events) {
	t.Helper()
	e := newEvents(t)
	c := bareCoordinator(t)
	c.log = e.log
	return c, e
}

// TestCreateEmitsAnOperationEvent covers the ordinary success shape, including
// the three fields that exist to describe the commit/reconcile split.
//
// reconcile_outcome is "not-required" rather than reconciled=false alone: a
// create genuinely never reconciles, and a consumer that read the boolean by
// itself could not tell that steady state from a reconcile that failed.
func TestCreateEmitsAnOperationEvent(t *testing.T) {
	c, e := eventCoordinator(t)

	o, created, err := c.Create(context.Background(), KindVolume,
		CreateRequest{Name: "vol-1", Size: MinVolumeSize})
	if err != nil || !created {
		t.Fatalf("create: %v (created=%v)", err, created)
	}

	m := e.one(t, "volume.create")
	want(t, m, "outcome", outcomeSucceeded)
	want(t, m, "created", true)
	want(t, m, "durable", true)
	want(t, m, "durable_proven", true)
	want(t, m, "reconciled", false)
	want(t, m, "reconcile_outcome", reconcileNotRequired)
	want(t, m, "resource_name", "vol-1")
	want(t, m, "resource_id", o.UUID)
	want(t, m, "wwn", o.WWN)
	want(t, m, "service", "applianced")
	if _, ok := m["error"]; ok {
		t.Errorf("a successful create carried an error field: %v", m)
	}
}

// TestASnapshotReportsItsOwnEvent. The two kinds share an implementation, and
// flattening them into one event name would make a consumer parse a field to
// learn what happened.
//
// Deliberately creates the snapshot with NO source, so it needs no reflink and
// runs everywhere. The claim under test is that the event name follows the
// kind; making it depend on FICLONE would mean this passed locally and was
// skipped on the CI that actually gates the merge -- which is the same as not
// asserting it.
func TestASnapshotReportsItsOwnEvent(t *testing.T) {
	c, e := eventCoordinator(t)

	if _, _, err := c.Create(context.Background(), KindVolume,
		CreateRequest{Name: "vol-1", Size: MinVolumeSize}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Create(context.Background(), KindSnapshot,
		CreateRequest{Name: "snap", Size: MinVolumeSize}); err != nil {
		t.Fatal(err)
	}

	want(t, e.one(t, "snapshot.create"), "resource_name", "snap")
	want(t, e.one(t, "volume.create"), "resource_name", "vol-1")
}

// TestACloneNamesItsSource covers the provenance fields, which only a real
// copy produces.
//
// This one genuinely needs a reflink filesystem, so it skips where there is
// none -- CI runs on ext4. Kept separate from the test above precisely so that
// skip costs only the provenance assertions and not the event-naming claim.
func TestACloneNamesItsSource(t *testing.T) {
	c, e := eventCoordinator(t)

	src, _, err := c.Create(context.Background(), KindVolume,
		CreateRequest{Name: "src", Size: MinVolumeSize})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Create(context.Background(), KindSnapshot,
		CreateRequest{Name: "snap", Source: "src", SourceKind: KindVolume}); err != nil {
		t.Skipf("a clone needs a reflink filesystem: %v", err)
	}

	m := e.one(t, "snapshot.create")
	want(t, m, "source_name", "src")
	want(t, m, "source_kind", string(KindVolume))
	// The uuid too: a source can be renamed, or deleted, after the copy is
	// made, and then the name in this record resolves to nothing or to
	// something else.
	want(t, m, "source_id", src.UUID)
}

// TestAdoptionIsNotACreation. created=false is the same distinction the
// 200-vs-201 status carries, and it is what a controller replaying an
// uncertain request needs.
func TestAdoptionIsNotACreation(t *testing.T) {
	c, e := eventCoordinator(t)
	req := CreateRequest{Name: "vol-1", Size: MinVolumeSize}

	if _, _, err := c.Create(context.Background(), KindVolume, req); err != nil {
		t.Fatal(err)
	}
	o, created, err := c.Create(context.Background(), KindVolume, req)
	if err != nil || created {
		t.Fatalf("the replay should have adopted: created=%v err=%v", created, err)
	}

	got := e.find(t, "volume.create")
	if len(got) != 2 {
		t.Fatalf("want two create events, got %d", len(got))
	}
	want(t, got[0], "created", true)
	want(t, got[1], "created", false)
	// The adoption still identifies what it returned, or a caller learns
	// nothing from the event it most needs to read.
	want(t, got[1], "resource_id", o.UUID)
	want(t, got[1], "outcome", outcomeSucceeded)
}

// TestARefusedRequestIsLoggedAtInfoWithItsCode.
//
// A 4xx is the caller's request being refused and is already visible in
// rest.access; logging it at error would flood the stream an operator watches
// for the appliance's own problems. The machine-readable code is what makes
// the record actionable without parsing prose.
func TestARefusedRequestIsLoggedAtInfoWithItsCode(t *testing.T) {
	c, e := eventCoordinator(t)

	_, _, err := c.Create(context.Background(), KindVolume,
		CreateRequest{Name: "vol-1", Size: 1})
	if err == nil {
		t.Fatal("a size below the minimum should have been refused")
	}

	m := e.one(t, "volume.create")
	want(t, m, "outcome", outcomeFailed)
	want(t, m, "durable", false)
	want(t, m, "error_code", CodeInvalidInput)
	want(t, m, "level", "INFO")
}

// TestAnAppliancesOwnFailureIsLoggedAtError, in contrast: a 5xx, or an error
// carrying no status at all, is the appliance's problem.
func TestAnAppliancesOwnFailureIsLoggedAtError(t *testing.T) {
	c, e := eventCoordinator(t)
	// No database path: persist refuses rather than writing relative to the
	// process's working directory.
	c.dbPath = ""

	if _, _, err := c.Create(context.Background(), KindVolume,
		CreateRequest{Name: "vol-1", Size: MinVolumeSize}); err == nil {
		t.Fatal("a create with no db path should have failed")
	}

	m := e.one(t, "volume.create")
	want(t, m, "outcome", outcomeFailed)
	want(t, m, "level", "ERROR")
	want(t, m, "error_code", CodeInternal)
}

// TestTheRequestIDReachesTheOperationEvent. Correlation is the whole point of
// phase 1; an operation event that cannot be joined to the request that caused
// it leaves a consumer no better off.
func TestTheRequestIDReachesTheOperationEvent(t *testing.T) {
	c, e := eventCoordinator(t)
	ctx := applog.WithRequestID(context.Background(), "abc123")

	if _, _, err := c.Create(ctx, KindVolume,
		CreateRequest{Name: "vol-1", Size: MinVolumeSize}); err != nil {
		t.Fatal(err)
	}
	want(t, e.one(t, "volume.create"), "request_id", "abc123")
}

// TestRenameNamesBothNames. An event about two names must say which is which:
// a polymorphic "name" would make a consumer know the verb before it could
// read the record.
func TestRenameNamesBothNames(t *testing.T) {
	c, e := eventCoordinator(t)
	if _, _, err := c.Create(context.Background(), KindVolume,
		CreateRequest{Name: "before", Size: MinVolumeSize}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Rename(context.Background(), KindVolume, "before", "after"); err != nil {
		t.Fatal(err)
	}

	m := e.one(t, "volume.rename")
	want(t, m, "old_name", "before")
	want(t, m, "new_name", "after")
	want(t, m, "outcome", outcomeSucceeded)
}

// TestBackupPostureIsEdgeTriggered.
//
// A backup is attempted on every mutation, so a record per success would
// drown the stream in the case where nothing is wrong. Both edges are logged
// and the steady state is silent.
func TestBackupPostureIsEdgeTriggered(t *testing.T) {
	c, e := eventCoordinator(t)

	// Steady state: a persist whose backup works says nothing.
	if err := c.persist(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	e.none(t, eventBackupFailed)
	e.none(t, eventBackupRecovered)

	// A remembered failure, as a previous persist would have left it, then a
	// persist that succeeds: the falling edge.
	c.publish(context.Background(), func(h *Health) { h.BackupErr = "link /db.bak: no space left on device" })
	e.one(t, eventBackupFailed)
	e.buf.Reset()
	if err := c.persist(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	e.one(t, eventBackupRecovered)
	e.none(t, eventBackupFailed)
}

// TestReconcileReportsBothEdges.
//
// The falling edge is the one that justifies the event: without it the log's
// last word on a resolved outage is still the failure, and an operator reading
// back cannot see that it ended.
func TestReconcileReportsBothEdges(t *testing.T) {
	c, e := eventCoordinator(t)
	boom := errors.New("configfs is unreachable")

	// Rise.
	c.noteReconciled(context.Background(), "full", lio.Report{Changes: []string{"a", "b"}}, boom, nil, nil, nil)
	m := e.one(t, eventReconcileFailed)
	want(t, m, "level", "ERROR")
	// ApplyDelta is fail-stop and not transactional, so how far it got is a
	// fact about the kernel, not a statistic.
	want(t, m, "changes_applied", float64(2))

	// Still broken: no second record. A wedged kernel must not become a log
	// flood, and the condition is already standing in /health.
	c.noteReconciled(context.Background(), "full", lio.Report{}, boom, nil, nil, nil)
	if got := e.find(t, eventReconcileFailed); len(got) != 1 {
		t.Errorf("a repeated failure logged again (%d records); the edge is the event", len(got))
	}

	// Fall.
	c.noteReconciled(context.Background(), "full", lio.Report{}, nil, nil, nil, nil)
	if got := e.find(t, eventReconcileRecovered); len(got) != 1 {
		t.Fatalf("want one recovery record, got %d\n%s", len(got), e.buf.String())
	} else if msg := fmt.Sprint(got[0]["msg"]); strings.Contains(msg, "match") {
		// A reconcile also succeeds while a volume is held back.
		t.Errorf("recovery claims more than that the reconcile succeeded: %q", msg)
	}
}

// TestChangesAppliedCountsOnlyChanges: a real Apply that sets one attribute,
// skips one this kernel lacks, and has one declined.
func TestChangesAppliedCountsOnlyChanges(t *testing.T) {
	const iqn = "iqn.2026-01.example:t"
	root := t.TempDir()
	tpg := filepath.Join(root, "iscsi", iqn, "tpgt_1")
	for _, d := range []string{"attrib", "np", "lun", "acls", "param"} {
		if err := os.MkdirAll(filepath.Join(tpg, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"enable", "attrib/authentication"} {
		if err := os.WriteFile(filepath.Join(tpg, f), []byte("0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Writes are accepted and discarded, as some TPG setters do.
	if err := os.Symlink("/dev/null", filepath.Join(tpg, "attrib", "cache_dynamic_acls")); err != nil {
		t.Fatal(err)
	}
	rep, err := lio.New(configfs.New(root)).Apply(lio.Config{Targets: []lio.Target{{IQN: iqn,
		TPGs: []lio.TPG{{Tag: 1, Attributes: map[string]string{
			"authentication": "1", "cache_dynamic_acls": "0", "login_keys_workaround": "1",
		}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Drift) != 2 {
		t.Fatalf("want two attributes not applied, got %q", rep.Drift)
	}
	c, e := eventCoordinator(t)
	c.logReplayApplied(context.Background(), rep)
	got := e.find(t, eventReconcileApplied)
	if len(got) != 1 || got[0]["changes_applied"] != 1.0 || got[0]["held"] != 0.0 {
		t.Errorf("logged %v, want 1 change of %q", got, rep.Changes)
	}
}

// The kernel lacks a volume that is held, so it doesn't match the database.
func TestReplayAppliedCountsWhatIsHeld(t *testing.T) {
	r := newHoldRig(t)
	for holder, held := range map[string]float64{rigHolder: 0, "": 1} {
		r.boot(holder)
		want(t, r.e.one(t, eventReconcileApplied), "held", held)
	}
}

// TestAnUnknownReservationIsNotLoggedAsAbsent: pr_unbound also reports
// reservations whose state could not be read.
func TestAnUnknownReservationIsNotLoggedAsAbsent(t *testing.T) {
	c, e := eventCoordinator(t)
	c.publish(context.Background(), func(h *Health) {
		h.PRUnbound, h.PRStranded = []string{"vol-1: whether it is in effect is UNKNOWN"}, nil
	})
	if msg, _ := e.one(t, eventPRUnbound)["msg"].(string); !strings.Contains(msg, "not confirmed") {
		t.Errorf("msg = %q claims more than was established", msg)
	}
}

// TestReconcileFailureCarriesTheKernelErrorAsFields.
//
// Unwrapped at the coordinator boundary, deliberately not by logging inside
// lio: that package is silent by design.
func TestReconcileFailureCarriesTheKernelErrorAsFields(t *testing.T) {
	c, e := eventCoordinator(t)

	c.noteReconciled(context.Background(), "full", lio.Report{}, &lio.Error{
		Kind: lio.KindKernelRejected, Op: "apply", Obj: "backstore/fileio/vol-1",
		Err: errors.New("device busy"),
	}, nil, nil, nil)

	m := e.one(t, eventReconcileFailed)
	want(t, m, "error_kind", lio.KindKernelRejected.String())
	want(t, m, "error_op", "apply")
	want(t, m, "error_object", "backstore/fileio/vol-1")
}

// healthProbe records what /health says when each event is logged.
type healthProbe struct {
	slog.Handler
	c    *Coordinator
	seen map[string][]Health
}

func (h healthProbe) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == applog.FieldEvent {
			h.seen[a.Value.String()] = append(h.seen[a.Value.String()], h.c.HealthSnapshot())
		}
		return true
	})
	return nil
}

// TestABlockedLogWriterCannotHoldBackHealth: a log writer can block for good, so
// whatever is logged is on /health already.
func TestABlockedLogWriterCannotHoldBackHealth(t *testing.T) {
	c := bareCoordinator(t)
	seen := map[string][]Health{}
	c.log = slog.New(healthProbe{slog.NewTextHandler(io.Discard, nil), c, seen})
	c.started = true
	ctx := context.Background()

	c.noteReconciled(ctx, "full", lio.Report{}, nil, []string{"u1"}, []string{"s1"}, []lio.AttrDrift{{}})
	c.publish(ctx, func(h *Health) { h.PRUnbound, h.PRStranded = []string{"u2"}, []string{"s2"} })
	c.publish(ctx, func(h *Health) { h.BackupErr = "no space left on device" })
	if err := c.persist(ctx, nil); err != nil {
		t.Fatal(err)
	}
	c.noteReconciled(ctx, "full", lio.Report{}, errors.New("no"), nil, nil, nil)

	for event, shows := range map[string][]func(Health) bool{
		eventPRUnbound: {func(h Health) bool { return slices.Equal(h.PRUnbound, []string{"u1"}) },
			func(h Health) bool { return slices.Equal(h.PRUnbound, []string{"u2"}) }},
		eventPRStranded: {func(h Health) bool { return slices.Equal(h.PRStranded, []string{"s1"}) },
			func(h Health) bool { return slices.Equal(h.PRStranded, []string{"s2"}) }},
		eventAttributeDrift:  {func(h Health) bool { return len(h.Drift) == 1 }},
		eventBackupFailed:    {func(h Health) bool { return h.BackupErr != "" }},
		eventBackupRecovered: {func(h Health) bool { return h.BackupErr == "" }},
		eventReconcileFailed: {func(h Health) bool { return h.Degraded }},
	} {
		if len(seen[event]) != len(shows) {
			t.Errorf("%s logged %d times, want %d", event, len(seen[event]), len(shows))
			continue
		}
		for i, ok := range shows {
			if !ok(seen[event][i]) {
				t.Errorf("/health was %+v when %s was logged", seen[event][i], event)
			}
		}
	}
}

// TestHealthTransitionsReportBothDirections, and name what changed.
func TestHealthTransitionsReportBothDirections(t *testing.T) {
	c, e := eventCoordinator(t)

	// What it starts with is not a transition.
	c.started = false
	c.publish(context.Background(), func(h *Health) { h.PRUnbound = []string{"vol-0: not in effect"} })
	c.publish(context.Background(), func(h *Health) { h.PRUnbound = nil })
	e.none(t, eventHealthChanged)
	c.started = true

	// A fencing warning arrives.
	c.noteReconciled(context.Background(), "full", lio.Report{}, nil, []string{"vol-1: not in effect"}, nil, nil)
	m := e.one(t, eventHealthChanged)
	want(t, m, "from", healthOK)
	want(t, m, "to", healthWarning)
	want(t, m, "level", "WARN")
	added, _ := m["fields_added"].([]any)
	if len(added) != 1 || added[0] != "pr_unbound" {
		t.Errorf("fields_added = %v, want [pr_unbound]", m["fields_added"])
	}

	// And clears.
	c.noteReconciled(context.Background(), "full", lio.Report{}, nil, nil, nil, nil)
	got := e.find(t, eventHealthChanged)
	if len(got) != 2 {
		t.Fatalf("want two transitions, got %d\n%s", len(got), e.buf.String())
	}
	want(t, got[1], "to", healthOK)
	want(t, got[1], "level", "INFO")
	cleared, _ := got[1]["fields_cleared"].([]any)
	if len(cleared) != 1 || cleared[0] != "pr_unbound" {
		t.Errorf("fields_cleared = %v, want [pr_unbound]", got[1]["fields_cleared"])
	}
}

// TestAConditionThatDoesNotChangeTheVerdictStillReportsItsEdges.
//
// db_backup_failing and attribute_drift never move the status, so without this
// the only way to notice one is to be polling when it happens.
func TestAConditionThatDoesNotChangeTheVerdictStillReportsItsEdges(t *testing.T) {
	c, e := eventCoordinator(t)
	c.publish(context.Background(), nil)

	c.publish(context.Background(), func(h *Health) { h.BackupErr = "no space left on device" })
	c.publish(context.Background(), nil)

	m := e.one(t, eventHealthChanged)
	want(t, m, "from", healthOK)
	want(t, m, "to", healthOK)
	added, _ := m["fields_added"].([]any)
	if len(added) != 1 || added[0] != "db_backup_failing" {
		t.Fatalf("fields_added = %v, want [db_backup_failing]", m["fields_added"])
	}
}

// TestAChangeOutsideAReconcileReportsItsHealthEdge: a create persists without
// reconciling, and new portals settle the ignored flag after reconciling.
func TestAChangeOutsideAReconcileReportsItsHealthEdge(t *testing.T) {
	c := portalTree(t, p("10.0.0.1", 3260))
	e := newEvents(t)
	c.log = e.log
	ctx := context.Background()
	c.started = true
	c.publish(ctx, func(h *Health) {
		h.BackupErr, h.PortalFlagIgnored = "no space left on device", "the -portals flag was ignored"
	})
	e.buf.Reset()

	if _, _, err := c.Create(ctx, KindVolume, CreateRequest{Name: "v", Size: MinVolumeSize}); err != nil {
		t.Fatal(err)
	}
	// Checked now: the next reconcile would report this one too.
	if got := len(e.find(t, eventHealthChanged)); got != 1 {
		t.Errorf("got %d health events after the create, want 1", got)
	}
	if _, err := c.SetPortals(ctx, []lio.Portal{p("10.0.0.1", 3260)}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range e.find(t, eventHealthChanged) {
		got = append(got, fmt.Sprint(m["fields_added"], m["fields_cleared"]))
	}
	want := []string{"<nil> [db_backup_failing]", "<nil> [portal_flag_ignored]"}
	if !slices.Equal(got, want) {
		t.Errorf("health edges = %q, want %q", got, want)
	}
}

// TestAnUnchangedHealthSaysNothing. Edge-triggered means edge-triggered: this
// is called from every publish path, several of which run per reconcile.
func TestAnUnchangedHealthSaysNothing(t *testing.T) {
	c, e := eventCoordinator(t)
	for range 5 {
		c.publish(context.Background(), nil)
	}
	e.none(t, eventHealthChanged)
}

// TestHealthStatusMatchesWhatHealthServes pins the two together.
//
// The verdict used to live only in the /health handler. A second copy for the
// transition event would eventually disagree, and the disagreement would be
// invisible: the log would announce a recovery for an appliance still serving
// "warning". Status is now the single rule, and this checks each branch of it.
func TestHealthStatusMatchesWhatHealthServes(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    Health
		want string
	}{
		{"empty", Health{}, healthOK},
		{"degraded wins", Health{Degraded: true, PRUnbound: []string{"x"}}, healthDegraded},
		{"unbound warns", Health{PRUnbound: []string{"x"}}, healthWarning},
		{"stranded warns", Health{PRStranded: []string{"x"}}, healthWarning},
		{"held warns", Health{PRHeld: []string{"x"}}, healthWarning},
		{"withheld warns", Health{Withheld: []string{"x"}}, healthWarning},
		{"clearing warns", Health{ClearInProgress: "vol-1"}, healthWarning},
		// Deliberately NOT a warning: it says the appliance cannot answer the
		// strand question, which is normal under multipath.
		{"drift does not warn", Health{Drift: []string{"x"}}, healthOK},
		{"backup failure does not warn", Health{BackupErr: "no space"}, healthOK},
	} {
		if got := tc.h.Status(); got != tc.want {
			t.Errorf("%s: Status() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestPartialIsWhatADurableChangeWithAFailureReports.
//
// This is the distinction the whole issue turns on. A mutation commits before
// it reconciles, so a call can return an error over a change that is on disk
// and will be replayed at the next start. Reporting that as "failed" would
// invite a controller to recreate an object that already exists, or to assume
// old state that is gone.
//
// Driven through opLog directly because the two ways to reach it -- a
// directory fsync that fails after a successful rename, and a reconcile that
// fails after a durable commit -- both need either a kernel or an induced
// filesystem fault, and neither is what this asserts. What this asserts is the
// classification, which is the part that decides what a consumer does.
func TestPartialIsWhatADurableChangeWithAFailureReports(t *testing.T) {
	for _, tc := range []struct {
		name      string
		persisted bool
		proven    bool
		reconcile string
		err       error
		outcome   string
		level     string
	}{
		{"clean success", true, true, reconcileNotRequired, nil, outcomeSucceeded, "INFO"},
		{"refused before anything happened", false, false, reconcileNotRequired,
			statusErrCode(400, CodeInvalidInput, "no"), outcomeFailed, "INFO"},
		{"durable, but the reconcile failed", true, true, reconcileFailed,
			errors.New("configfs is unreachable"), outcomePartial, "WARN"},
		{"on disk, but not proven durable", true, false, reconcileNotRequired,
			errPersistedNotDurable, outcomePartial, "WARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, e := eventCoordinator(t)
			ev := c.beginOp(context.Background(), "volume.create")
			ev.noteCommit(tc.persisted, tc.proven)
			ev.reconcile = tc.reconcile
			ev.finish(tc.err)

			m := e.one(t, "volume.create")
			want(t, m, "outcome", tc.outcome)
			want(t, m, "level", tc.level)
			want(t, m, "durable", tc.persisted)
			want(t, m, "durable_proven", tc.proven)
			want(t, m, "reconcile_outcome", tc.reconcile)
			want(t, m, "reconciled", tc.reconcile == reconcileSucceeded)
		})
	}
}

// TestNotDurableIsItsOwnEventBesideThePartialOutcome.
//
// The operation event says the outcome was partial; this says which part. Warn
// rather than error because the change IS in effect -- only its survival
// across a power cut in the next moments is unproven.
func TestNotDurableIsItsOwnEventBesideThePartialOutcome(t *testing.T) {
	c, e := eventCoordinator(t)
	c.logNotDurable(context.Background(), errors.New("fsync: input/output error"))

	m := e.one(t, eventCommitNotDurable)
	want(t, m, "level", "WARN")
	if !strings.Contains(m["msg"].(string), "not proven durable") {
		t.Errorf("the message does not say what is unproven: %v", m)
	}
}

// TestAFenceReleaseIsAttributableToItsRequest.
//
// Two operators detaching two hosts produce two of these, and the request id
// is what tells them apart.
func TestAFenceReleaseIsAttributableToItsRequest(t *testing.T) {
	c, e := eventCoordinator(t)
	ctx := applog.WithRequestID(context.Background(), "req-7")

	c.logFenceReleased(ctx, "detaching holder releases the reservation on vol-1",
		"volume", "vol-1", "uuid-1")

	m := e.one(t, eventPRReleased)
	want(t, m, "request_id", "req-7")
	want(t, m, "resource_name", "vol-1")
	want(t, m, "level", "WARN")
}

// TestARequestJoinsToTheOperationItCaused is the end-to-end claim.
//
// Phase 1 could say a request arrived and what status it returned. Phase 2
// says what the appliance did about it. Neither is worth much unless the two
// records can be joined, which is a property of the whole path -- the access
// middleware minting or honouring the id, the handler deriving an
// uncancellable context from the request, and the coordinator attaching it --
// and not of any single function. Every part of that can be individually
// correct while the chain is broken, so it is asserted through a real HTTP
// request against the real handler.
func TestARequestJoinsToTheOperationItCaused(t *testing.T) {
	c, e := eventCoordinator(t)

	h := applog.AccessLog(e.log, Handler(c))
	body := strings.NewReader(`{"name":"vol-1","size":1048576}`)
	req := httptest.NewRequest(http.MethodPost, APIPrefix+"/volumes", body)
	req.Header.Set(applog.HeaderRequestID, "caller-supplied-id")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create returned %d, want 201: %s", rec.Code, rec.Body.String())
	}
	// Honoured, not replaced: a CSI driver's own id is more useful than one
	// the appliance invents, and it is echoed so the caller can log the join.
	if got := rec.Header().Get(applog.HeaderRequestID); got != "caller-supplied-id" {
		t.Errorf("the response echoed %q, want the id the caller sent", got)
	}

	access := e.one(t, "rest.access")
	op := e.one(t, "volume.create")
	want(t, access, "request_id", "caller-supplied-id")
	want(t, op, "request_id", "caller-supplied-id")

	// The two halves of the question, on records a consumer can join.
	want(t, access, "status", float64(http.StatusCreated))
	want(t, op, "outcome", outcomeSucceeded)
	want(t, op, "durable", true)
	want(t, op, "created", true)
}

// TestTheAccessLogKeepsCallerNamesOutOfTheRouteField.
//
// rest.access logs the routed PATTERN, not the concrete path, which keeps
// caller-chosen volume names out of the log and the cardinality bounded. The
// operation event is where the name belongs, because there it is the subject
// rather than an incidental part of a URL.
func TestTheAccessLogKeepsCallerNamesOutOfTheRouteField(t *testing.T) {
	c, e := eventCoordinator(t)
	h := applog.AccessLog(e.log, Handler(c))

	body := strings.NewReader(`{"name":"secret-customer-name","size":1048576}`)
	req := httptest.NewRequest(http.MethodPost, APIPrefix+"/volumes", body)
	h.ServeHTTP(httptest.NewRecorder(), req)

	access := e.one(t, "rest.access")
	if route, _ := access["route"].(string); strings.Contains(route, "secret-customer-name") {
		t.Errorf("the route field carried a caller-chosen name: %q", route)
	}
	want(t, e.one(t, "volume.create"), "resource_name", "secret-customer-name")
}
