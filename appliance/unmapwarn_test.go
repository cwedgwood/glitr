package appliance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
	"github.com/cwedgwood/glitr/storage"
)

// stageHolder builds a Coordinator whose kernel tree shows `holder` holding a
// reservation on the object, and returns the object and the coordinator.
func stageHolder(t *testing.T, holder string) (*Coordinator, Object) {
	t.Helper()
	c, o, _ := stageHolderAt(t, holder)
	return c, o
}

// stageHolderAt is stageHolder plus the configfs root, for tests that need to
// stage further attributes or make the tree unwritable.
func stageHolderAt(t *testing.T, holder string) (*Coordinator, Object, string) {
	t.Helper()
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	c := &Coordinator{
		store:  store,
		lio:    lio.New(configfs.New(root)),
		cfg:    Config{TargetIQN: "iqn.2026-01.dev.glitr:app"},
		st:     db{Version: dbVersion, Exports: map[string]int{}},
		dbPath: filepath.Join(t.TempDir(), "appliance.json"),
	}
	// TWO objects, and the one under test is deliberately NOT first.
	//
	// HBA is an allocated index, not a constant. An earlier version of the
	// code built the backstore by hand with HBA: 0, which read the wrong
	// object for anything that did not land on fileio_0 -- and an earlier
	// version of THIS fixture staged its object at fileio_0, so the test
	// agreed with the bug and passed. Only the live run caught it. Staging
	// off-zero is what makes this able to fail for the right reason.
	other := mustObject(t, c, "other", 1<<20)
	v := mustObject(t, c, "under-test", 1<<20)

	c.st.Hosts = []*Host{
		{UUID: hHolder, Name: "holder", Bindings: Bindings{IQNs: []string{"iqn.x:holder"}}},
		{UUID: hOther, Name: "other", Bindings: Bindings{IQNs: []string{"iqn.x:other"}}},
	}
	c.st.Connections = []*Connection{
		{ObjectUUID: other.UUID, HostUUID: hHolder, LUN: 0},
		{ObjectUUID: v.UUID, HostUUID: hHolder, LUN: 1},
		{ObjectUUID: v.UUID, HostUUID: hOther, LUN: 1},
	}
	c.st.Exports = map[string]int{other.UUID: 0, v.UUID: 1}

	// Stage the tree where the reconcile would actually have built it, rather
	// than at a guessed path. The HBA is an allocated index, so hard-coding
	// one makes the fixture describe a tree the appliance never creates.
	name := backstoreName(v.UUID)
	var hba = -1
	for _, b := range c.desiredLIO().Backstores {
		if b.Name == name {
			hba = b.HBA
		}
	}
	if hba < 0 {
		t.Fatal("the volume under test is not in the desired config; the fixture is wrong")
	}
	// The test can only catch a hard-coded HBA if the real one is not 0.
	// Assert that rather than assume it, or this stops discriminating the
	// moment index allocation changes.
	if hba == 0 {
		t.Fatalf("the volume landed on HBA 0, so this fixture cannot distinguish the " +
			"correct lookup from a hard-coded one; adjust the staging so it does")
	}
	bsDir := filepath.Join(root, "core", fmt.Sprintf("fileio_%d", hba), name, "pr")
	if err := os.MkdirAll(bsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "No SPC-3 Reservation holder"
	if holder != "" {
		body = "SPC-3 Reservation: iSCSI Initiator: " + holder + ",i,0x00023d000004"
	}
	for attr, body := range map[string]string{"res_holder": body, "res_pr_registered_i_pts": "SPC-3 PR Registrations:\nNone"} {
		if err := os.WriteFile(filepath.Join(bsDir, attr), []byte(body+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return c, v, root
}

// stagePRAttr writes an attribute under the volume's pr directory.
func stagePRAttr(t *testing.T, c *Coordinator, v Object, root, attr, body string) {
	t.Helper()
	bs := c.backstoreOf(v.UUID)
	if bs == nil {
		t.Fatal("the volume under test is not in the desired config; the fixture is wrong")
	}
	p := filepath.Join(root, "core", fmt.Sprintf("fileio_%d", bs.HBA), bs.Name, "pr", attr)
	if err := os.WriteFile(p, []byte(body+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

const noHolder = "No SPC-3 Reservation holder"

func holderText(iqn string) string {
	return "SPC-3 Reservation: iSCSI Initiator: " + iqn + ",i,0x00023d000004"
}

// atRisk is the risk of detaching the holder, which every case below starts
// from.
func atRisk(t *testing.T, c *Coordinator, v Object) *fenceRisk {
	t.Helper()
	r := c.fenceRiskOf(v.UUID, []string{"iqn.x:holder"}, "detaching")
	if r == nil {
		t.Fatal("detaching the holder can end the reservation")
	}
	return r
}

// The type cannot say what a detach did, only the holder read afterwards can.
// An All Registrants reservation passes to another registration if there is
// one, and is released with the last (linux v6.6
// drivers/target/target_core_pr.c:2463-2478).
func TestFenceOutcomeIsWhatTheKernelShowsAfterwards(t *testing.T) {
	const (
		regOnly = "Write Exclusive Access, Registrants Only"
		allReg  = "Write Exclusive Access, All Registrants"
	)
	for name, tc := range map[string]struct {
		resType, after string
		released       bool
		want           string // "" means no warning
	}{
		"released":            {regOnly, noHolder, true, "re-attaching does not restore"},
		"last all-registrant": {allReg, noHolder, true, "RELEASED"},
		"transferred":         {allReg, holderText("iqn.x:other"), false, ""},
		"replaced":            {regOnly, holderText("iqn.x:other"), false, "iqn.x:other holds one now"},
		"not reached yet":     {regOnly, holderText("iqn.x:holder"), false, "still shows iqn.x:holder"},
		"unreadable after":    {regOnly, "SPC-3 Reservation held by iqn.x:holder", false, "could NOT be determined"},
	} {
		t.Run(name, func(t *testing.T) {
			c, v, root := stageHolderAt(t, "iqn.x:holder")
			stagePRAttr(t, c, v, root, "res_pr_type", "SPC-3 Reservation Type: "+tc.resType)
			r := atRisk(t, c, v)
			stagePRAttr(t, c, v, root, "res_holder", tc.after)

			released, got := c.fenceOutcome(r)
			if released != tc.released {
				t.Errorf("released = %v, want %v: %s", released, tc.released, got)
			}
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("warning = %q, want it to contain %q", got, tc.want)
			}
			if !released && strings.Contains(got, "RELEASED") {
				t.Errorf("claims a release nobody observed: %s", got)
			}
		})
	}
}

// Only a detach that loses the holder its access can cost the volume its
// reservation. Taking it from anyone else over-fences. An SPC-2 reservation is
// rendered in the same shape (linux v6.6
// drivers/target/target_core_configfs.c:1804), but a detach leaves it alone.
func TestWhatPutsNoReservationAtRisk(t *testing.T) {
	for name, tc := range map[string]struct{ holder, losing string }{
		"not the holder": {holderText("iqn.x:holder"), "iqn.x:other"},
		"no reservation": {noHolder, "iqn.x:holder"},
		"spc-2":          {"SPC-2 Reservation: iSCSI Initiator: iqn.x:holder", "iqn.x:holder"},
	} {
		t.Run(name, func(t *testing.T) {
			c, v, root := stageHolderAt(t, "")
			stagePRAttr(t, c, v, root, "res_holder", tc.holder)
			if r := c.fenceRiskOf(v.UUID, []string{tc.losing}, "detaching"); r != nil {
				t.Errorf("reported a risk where there is none: %+v", r)
			}
		})
	}
}

// Prose the parser does not know is not "no reservation held", before the
// change as much as after it.
func TestAnUnreadableHolderIsReportedNotIgnored(t *testing.T) {
	c, v, root := stageHolderAt(t, "")
	stagePRAttr(t, c, v, root, "res_holder", "SPC-3 Reservation held by iqn.x:holder")
	r := atRisk(t, c, v)
	stagePRAttr(t, c, v, root, "res_holder", noHolder)

	released, got := c.fenceOutcome(r)
	if released || !strings.Contains(got, "could NOT be determined") {
		t.Errorf("released = %v, warning = %q; want it reported as unknown", released, got)
	}
}

// The last detach removes the backstore. Nobody is left who could write, and a
// later attach finds the reservation over.
func TestLastAttachmentSaysNothingCanWrite(t *testing.T) {
	c, v, root := stageHolderAt(t, "iqn.x:holder")
	r := atRisk(t, c, v)
	c.st.Connections = slices.DeleteFunc(c.st.Connections, func(cn *Connection) bool {
		return cn.ObjectUUID == v.UUID
	})
	c.pruneExports()
	if err := os.RemoveAll(filepath.Join(root, "core", fmt.Sprintf("fileio_%d", r.bs.HBA), r.bs.Name)); err != nil {
		t.Fatal(err)
	}

	released, got := c.fenceOutcome(r)
	if !released || !strings.Contains(got, "nothing can write") || !strings.Contains(got, "re-attaching does not restore") {
		t.Errorf("released = %v, warning = %q; want a release that a later attach does not undo",
			released, got)
	}
	if strings.Contains(got, "NOW") {
		t.Errorf("claims what does not hold once nothing is attached: %q", got)
	}

	r.readErr = errors.New("injected")
	released, got = c.fenceOutcome(r)
	if released || !strings.Contains(got, "nothing can write") || strings.Contains(got, "could NOT be determined") {
		t.Errorf("released = %v, warning = %q; want no release claimed, and nothing able to write", released, got)
	}
}

// The record says nothing is attached before the kernel does. Until the
// backstore has gone, whoever is still mapped can write.
func TestADetachedVolumeStillInTheKernelCanBeWritten(t *testing.T) {
	c, v, root := stageHolderAt(t, "iqn.x:holder")
	r := atRisk(t, c, v)
	stagePRAttr(t, c, v, root, "res_holder", noHolder)
	c.st.Connections = nil
	c.pruneExports()

	if released, got := c.fenceOutcome(r); !released || !strings.Contains(got, "can write to the volume NOW") {
		t.Errorf("released = %v, warning = %q; want it to say the volume can be written", released, got)
	}
}

// A detach whose reconcile fails has released nothing yet. The reconcile that
// finishes it is what does, and nobody is waiting on that one for an answer.
func TestAReleaseFinishedLaterIsReported(t *testing.T) {
	ctx := context.Background()
	c, v, root := stageHolderAt(t, "iqn.x:holder")
	e := newEvents(t)
	c.log = e.log
	if _, err := c.Disconnect(ctx, KindVolume, v.UUID, hHolder); err == nil {
		t.Fatal("setup: the reconcile must fail")
	}
	e.none(t, eventPRReleased)

	stagePRAttr(t, c, v, root, "res_holder", noHolder)
	good := p("10.0.0.1", 3260)
	c.lio = portalTree(t, good).lio
	c.st.Portals, c.st.Connections = []lio.Portal{good}, nil
	for range 2 {
		c.applied = nil
		if _, err := c.reconcile(ctx, nil); err != nil {
			t.Fatalf("setup: the reconcile must succeed: %v", err)
		}
	}
	m := e.one(t, eventPRReleased)
	want(t, m, "resource_id", v.UUID)
}

// A failed reconcile can leave the kernel owing a change that moves the
// reservation onto the initiator about to lose its access.
func TestABindingIsJudgedOnceTheKernelHasCaughtUp(t *testing.T) {
	c, v, root := stageHolderAt(t, "iqn.x:other")
	c.st.Connections = c.st.Connections[1:]
	c.pruneExports()
	stageLive(t, c, root)
	// A child that nothing here removes stops the ACL's removal.
	if err := os.Mkdir(filepath.Join(root, "iscsi", c.cfg.TargetIQN, "tpgt_1/acls/iqn.x:holder/child"), 0o755); err != nil {
		t.Fatal(err)
	}
	c.lastReconcileErr = errors.New("an earlier reconcile failed")
	c.lio.SetSavedReservations(func(lio.Backstore) (lio.SavedReservations, error) {
		stagePRAttr(t, c, v, root, "res_holder", holderText("iqn.x:holder"))
		return lio.SavedReservations{}, nil
	})

	_, warning, err := c.SetBindings(context.Background(), hHolder, nil, nil, []string{"iqn.x:holder"})
	if c.lastReconcileErr == nil || err == nil {
		t.Fatal("setup: the change must fail to reach the kernel")
	}
	if !strings.Contains(warning, "still shows iqn.x:holder") {
		t.Errorf("warning = %q, want the reservation reported (%v)", warning, err)
	}
}

// stageLive writes the attributes a reconcile of c's records reads back, so
// that one which changes nothing succeeds.
func stageLive(t *testing.T, c *Coordinator, root string) {
	t.Helper()
	files := map[string]string{}
	c.st.Portals = []lio.Portal{p("10.0.0.1", 3260)}
	cfg := c.desiredLIO()
	for _, b := range cfg.Backstores {
		d := fmt.Sprintf("core/fileio_%d/%s/", b.HBA, b.Name)
		files[d+"enable"] = "1"
		files[d+"udev_path"] = b.Dev
		files[d+"info"] = fmt.Sprintf("TCM FILEIO ID: 0  File: %s  Size: %d  Mode: O_DSYNC", b.Dev, b.Size)
		files[d+"wwn/vpd_unit_serial"] = "T10 VPD Unit Serial Number: " + b.WWN
		for k, v := range b.Attributes {
			files[d+"attrib/"+k] = v
		}
	}
	tpg := "iscsi/" + c.cfg.TargetIQN + "/tpgt_1/"
	files[tpg+"enable"] = "1"
	files[tpg+"np/"+c.st.Portals[0].String()+"/iser"] = "0"
	for _, h := range c.st.Hosts {
		for _, cn := range c.connectionsOf(h.UUID) {
			for _, iqn := range h.Bindings.IQNs {
				files[fmt.Sprintf("%sacls/%s/lun_%d/write_protect", tpg, iqn, cn.LUN)] = "0"
			}
		}
	}
	for _, d := range []string{"lun", "attrib", "param"} {
		if err := os.MkdirAll(filepath.Join(root, tpg, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		name = filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.reconcile(context.Background(), nil); err != nil {
		t.Fatalf("the staged tree does not match the records: %v", err)
	}
	c.applied = nil
}

// commit records the change before it reconciles, so the detach stands even
// when the reconcile fails. The fixture stages a holder but no target tree, so
// that is what happens here.
func TestUnmapWarningSurvivesACommitFailure(t *testing.T) {
	c, v := stageHolder(t, "iqn.x:holder")

	warning, err := c.Disconnect(context.Background(), KindVolume, v.UUID, hHolder)
	if err == nil {
		t.Fatal("this fixture must fail in reconcile, or it is not testing the path")
	}
	if !strings.Contains(warning, "still shows iqn.x:holder") {
		t.Errorf("the warning must come back with the error, got %q", warning)
	}
}

// A change that never reached the disk is undone, and nothing touched the
// kernel, so there is no release to report.
func TestARolledBackChangeReportsNoRelease(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(*Coordinator, Object) (string, error){
		"disconnect": func(c *Coordinator, v Object) (string, error) {
			return c.Disconnect(ctx, KindVolume, v.UUID, hHolder)
		},
		"bindings": func(c *Coordinator, _ Object) (string, error) {
			_, w, err := c.SetBindings(ctx, hHolder, nil, nil, []string{"iqn.x:holder"})
			return w, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := stageHolder(t, "iqn.x:holder")
			e := newEvents(t)
			c.log = e.log
			blockPersist(t, c)

			warning, err := change(c, v)
			if err == nil {
				t.Fatal("setup: the write must fail")
			}
			if warning != "" {
				t.Errorf("warned about a change that did not happen: %q", warning)
			}
			e.none(t, eventPRReleased)
			e.none(t, eventPRReleaseUnproven)
		})
	}
}

// TestUnmapRESTBodyCarriesTheWarning: the warning is only useful if it reaches
// the person issuing the detach. Nothing tested the REST field, which is the
// unreachable-field class of mistake this codebase has hit before -- and the
// error branch drops the body entirely unless it is handled explicitly.
func TestUnmapRESTBodyCarriesTheWarning(t *testing.T) {
	c, v := stageHolder(t, "iqn.x:holder")

	req := httptest.NewRequest(http.MethodDelete,
		APIPrefix+"/volumes/"+v.Name+"/connections/holder", nil)
	rec := httptest.NewRecorder()
	Handler(c).ServeHTTP(rec, req)

	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("response %q: %v", rec.Body.String(), err)
	}
	if got["warning"] == nil || got["warning"] == "" {
		t.Errorf("status %d body %v: the warning must reach the caller, on the error "+
			"path too -- that is the whole point of returning it rather than only "+
			"logging it", rec.Code, got)
	}
}

// The fixture's host uuids, named so the connections below read as intent
// rather than as two indistinguishable strings.
const (
	hHolder = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	hOther  = "3f2504e0-4f89-11d3-9a0c-0305e82c3302"
)

// mustObject creates a volume through the appliance, which is the only way an
// object exists now: the record and the bytes are committed together.
func mustObject(t *testing.T, c *Coordinator, name string, size int64) Object {
	t.Helper()
	o, _, err := c.Create(context.Background(), KindVolume, CreateRequest{Name: name, Size: size})
	if err != nil {
		t.Fatalf("creating %q: %v", name, err)
	}
	return o
}
