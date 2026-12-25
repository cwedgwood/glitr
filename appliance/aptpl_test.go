package appliance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
	_ "github.com/cwedgwood/glitr/lio/configfs/configfstest"
)

// TestDiscardSavedPR covers orphan cleanup: the kernel writes
// db_root/pr/aptpl_<wwn> but never removes it, so a deleted volume's saved
// reservations would accumulate for the life of the appliance.
func TestDiscardSavedPR(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pr"), 0o755); err != nil {
		t.Fatal(err)
	}
	doomed := "1111222233334444"
	live := "5555666677778888"
	for _, w := range []string{doomed, live} {
		if err := os.WriteFile(lio.APTPLPath(dir, w), []byte("saved"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	c := &Coordinator{cfg: Config{DBRoot: dir}}
	c.discardSavedPR(doomed)

	if _, err := os.Stat(lio.APTPLPath(dir, doomed)); !os.IsNotExist(err) {
		t.Errorf("deleted volume's saved PR state should be gone, stat err = %v", err)
	}
	// The critical negative: another volume's state must be untouched.
	if _, err := os.Stat(lio.APTPLPath(dir, live)); err != nil {
		t.Errorf("a live volume's saved PR state was destroyed: %v", err)
	}

	// Idempotent, and silent when there was never any saved state.
	c.discardSavedPR(doomed)
	c.discardSavedPR("9999aaaabbbbcccc")

	// Disabled when no DBRoot is configured: must not touch anything.
	(&Coordinator{cfg: Config{}}).discardSavedPR(live)
	if _, err := os.Stat(lio.APTPLPath(dir, live)); err != nil {
		t.Errorf("cleanup ran with no DBRoot configured: %v", err)
	}
}

func TestOrphanPRState(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pr"), 0o755); err != nil {
		t.Fatal(err)
	}
	live := "1111222233334444"
	orphan := "5555666677778888"
	for _, w := range []string{live, orphan} {
		if err := os.WriteFile(lio.APTPLPath(dir, w), []byte("saved"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// An unrelated file must not be mistaken for saved PR state.
	if err := os.WriteFile(filepath.Join(dir, "pr", "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := OrphanPRState(dir, []string{live})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != lio.APTPLPath(dir, orphan) {
		t.Errorf("got %q, want exactly [%s]", got, lio.APTPLPath(dir, orphan))
	}

	// All accounted for.
	if got, err := OrphanPRState(dir, []string{live, orphan}); err != nil || len(got) != 0 {
		t.Errorf("no orphans expected, got (%q, %v)", got, err)
	}
	// Absent pr/ directory is normal on a host that never had reservations.
	if got, err := OrphanPRState(t.TempDir(), nil); err != nil || len(got) != 0 {
		t.Errorf("missing pr dir should be quiet, got (%q, %v)", got, err)
	}
	// Unconfigured disables it.
	if got, err := OrphanPRState("", []string{live}); err != nil || len(got) != 0 {
		t.Errorf("unconfigured dbRoot should be quiet, got (%q, %v)", got, err)
	}
}

// prStoreAt returns a coordinator that has recorded the saved reservation
// directory of a new db_root.
func prStoreAt(t *testing.T) *Coordinator {
	t.Helper()
	c := bareCoordinator(t)
	c.cfg.DBRoot = emptyPRStore(t)
	if err := c.adoptPRStore(); err != nil {
		t.Fatal(err)
	}
	if c.st.PRStore == "" || readDB(t, filepath.Dir(c.dbPath)).PRStore != c.st.PRStore {
		t.Fatalf("the directory was not recorded: %q", c.st.PRStore)
	}
	return c
}

// A start with the directory already recorded prepares it too, for a file made
// before the kernel's writes were made synchronous, and goes on if it can't.
func TestEveryStartPreparesTheReservationStore(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can open any file")
	}
	c := prStoreAt(t)
	e := newEvents(t)
	c.log = e.log
	if err := os.WriteFile(lio.APTPLPath(c.cfg.DBRoot, "0123456789abcdef"), nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.adoptPRStore(); err != nil {
		t.Fatal(err)
	}
	e.one(t, eventPRStoreNotSynchronous)
}

// A volume reserved without APTPL would come back from a restart unfenced.
func TestEveryVolumeSavesItsReservations(t *testing.T) {
	c, _, _ := stageHolderAt(t, "")
	for _, b := range c.desiredLIO().Backstores {
		if b.Attributes["force_pr_aptpl"] != "1" {
			t.Errorf("%s: force_pr_aptpl = %q", b.Name, b.Attributes["force_pr_aptpl"])
		}
	}
}

// An empty directory in place of the saved reservations would otherwise read
// as "nothing was reserved", and every volume would come up unfenced.
func TestStartupRefusesWithoutItsSavedReservations(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(dir string) error
	}{
		{"unchanged", func(string) error { return nil }},
		{"absent", os.RemoveAll},
		{"empty", func(dir string) error { return os.Remove(filepath.Join(dir, prStoreMarker)) }},
		{"another", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, prStoreMarker), []byte("other\n"), 0o600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := prStoreAt(t)
			if err := tc.lose(filepath.Join(c.cfg.DBRoot, "pr")); err != nil {
				t.Fatal(err)
			}
			cfg := Config{TargetIQN: IQNPrefix + machineA, MachineIDPath: machineIDFile(t, machineA),
				Portals: []lio.Portal{p("10.0.0.1", 3260)}, DBRoot: c.cfg.DBRoot}
			root := t.TempDir()
			_, err := Open(filepath.Dir(c.dbPath), c.store, lio.New(configfs.New(root)), cfg)
			if refused := err != nil && strings.Contains(err.Error(), "pr_store"); refused != (tc.name != "unchanged") {
				t.Errorf("refused = %v: %v", refused, err)
			}
			if tc.name != "unchanged" {
				if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
					t.Errorf("the kernel was changed before the refusal: %v, %v", left, err)
				}
			}
		})
	}
}

// Without a db_root nothing could be restored, whatever the database records.
func TestStartupRefusesARecordedReservationStoreWithoutADBRoot(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		c := prStoreAt(t)
		if !recorded {
			c.st.PRStore = ""
			if err := c.persist(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
		}
		cfg := Config{TargetIQN: IQNPrefix + machineA, MachineIDPath: machineIDFile(t, machineA),
			Portals: []lio.Portal{p("10.0.0.1", 3260)}}
		root := t.TempDir()
		_, err := Open(filepath.Dir(c.dbPath), c.store, lio.New(configfs.New(root)), cfg)
		if refused := err != nil && strings.Contains(err.Error(), "db_root"); refused != recorded {
			t.Errorf("recorded = %v: %v", recorded, err)
		}
		if left, err := os.ReadDir(root); recorded && (err != nil || len(left) != 0) {
			t.Errorf("the kernel was changed before the refusal: %v, %v", left, err)
		}
	}
}

// Every version made the directory at each start, so with objects in the
// database a missing one is one that isn't mounted.
func TestOnlyANewDatabaseMakesTheReservationDirectory(t *testing.T) {
	for _, objects := range []bool{false, true} {
		c := bareCoordinator(t)
		c.cfg.DBRoot = t.TempDir()
		if objects {
			c, _ = stageHolder(t, "")
			c.cfg.DBRoot = t.TempDir()
		}
		pr := filepath.Join(c.cfg.DBRoot, "pr")
		err := c.adoptPRStore()
		_, serr := os.Stat(pr)
		if !objects {
			if err != nil || serr != nil {
				t.Errorf("a new database: %v, %v", err, serr)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), pr) || !strings.Contains(err.Error(), "Mount") {
			t.Errorf("with objects: %v", err)
		}
		if !errors.Is(serr, os.ErrNotExist) || c.st.PRStore != "" {
			t.Errorf("with objects: the directory was made (%v), and recorded as %q", serr, c.st.PRStore)
		}
		if err := errors.Join(os.Mkdir(pr, 0o755), c.adoptPRStore()); err != nil || c.st.PRStore == "" {
			t.Errorf("once it is there: %v, recorded %q", err, c.st.PRStore)
		}
	}
}

// An older build drops the field when it writes the database, so a marker with
// nothing on record is an earlier one of ours.
func TestAnUnrecordedReservationStoreIsAdopted(t *testing.T) {
	c := prStoreAt(t)
	id := c.st.PRStore
	c.st.PRStore = ""
	if err := c.adoptPRStore(); err != nil || c.st.PRStore != id {
		t.Errorf("recorded %q, %v; want the identifier already there, %q", c.st.PRStore, err, id)
	}
}

// Such an appliance started before the directory was recorded.
func TestAReservationStoreThatCannotBeMarkedDoesNotStopAStart(t *testing.T) {
	c := bareCoordinator(t)
	c.cfg.DBRoot = t.TempDir()
	if err := os.MkdirAll(filepath.Join(c.cfg.DBRoot, "pr", prStoreMarker+".tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := newEvents(t)
	c.log = e.log
	if err := c.adoptPRStore(); err != nil || c.st.PRStore != "" {
		t.Errorf("recorded %q, %v; want nothing recorded and no refusal", c.st.PRStore, err)
	}
	e.one(t, eventPRStoreUnmarked)
}

// An appliance that could not mark its directory still notices it go.
func TestAMissingReservationDirectoryIsNotAnEmptyOne(t *testing.T) {
	c := prStoreAt(t)
	c.st.PRStore = ""
	b := lio.Backstore{WWN: "aaaabbbbccccdddd"}
	if saved, err := c.savedReservations(b); err != nil || saved.Reserved() {
		t.Errorf("empty: %v, %v", saved, err)
	}
	if err := os.RemoveAll(filepath.Join(c.cfg.DBRoot, "pr")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.savedReservations(b); err == nil {
		t.Error("a missing directory read as no reservation")
	}
}

// With the directory gone, the saved record is only out of sight: it returns
// with the mount, and would be replayed. A clear must find that out while the
// volume's hosts still have it.
func TestNothingIsDiscardedFromAnotherReservationDirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(dir string) error
		file bool // whether the volume's file is there afterwards
	}{
		{"another directory", func(dir string) error { return os.Remove(filepath.Join(dir, prStoreMarker)) }, true},
		{"missing", os.RemoveAll, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHoldRig(t)
			r.boot(rigHolder)
			path := lio.APTPLPath(r.cfg.DBRoot, r.v.WWN)
			if err := tc.lose(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.discardSavedPR(r.v.WWN); err == nil || errors.Is(err, errDiscardNotDurable) {
				t.Errorf("err = %v, want a refusal that doesn't say the record is gone", err)
			}
			_, err := r.ClearReservation(context.Background(), KindVolume, r.v.Name, r.v.Name)
			assertCode(t, err, http.StatusConflict, CodeUnsupportedState)
			r.wantServed(rigHolder, rigOther)
			if h := r.HealthSnapshot(); len(h.Withheld) != 0 {
				t.Errorf("withheld: %v", h.Withheld)
			}

			r.detach("holder")
			r.detach("other")
			if err := r.Delete(context.Background(), KindVolume, r.v.Name); err != nil {
				t.Errorf("a leftover file must not fail a delete: %v", err)
			}
			r.e.one(t, eventPRDiscardFailed)
			if _, err := os.Stat(path); (err == nil) != tc.file {
				t.Errorf("saved file: %v", err)
			}
		})
	}
}

// savedPRFor is a saved file in which each of iqns is registered.
func savedPRFor(iqns ...string) string {
	var b strings.Builder
	for i, iqn := range iqns {
		fmt.Fprintf(&b, "PR_REG_START: %d\ninitiator_fabric=iSCSI\ninitiator_node=%s\n"+
			"initiator_sid=00023d000004\nsa_res_key=1\nres_holder=0\nres_all_tg_pt=0\nmapped_lun=1\n"+
			"target_fabric=iSCSI\nport_rtpi=1\ntarget_node=t\ntpgt=1\ntarget_lun=1\n"+
			"PR_REG_END: %d\n", i, iqn, i)
	}
	return b.String() + "\x00"
}

// A registration whose initiator was detached stays in the saved file, and at
// the next start looks like one that could not be restored. Only the record of
// the detach tells them apart, so it must never cover one that is really lost.
func TestADetachIsRecordedAgainstTheSavedReservations(t *testing.T) {
	const holder, other = "iqn.x:holder", "iqn.x:other"
	type env struct {
		c     *Coordinator
		v     Object
		write func(body string) // as the kernel does for a PR command
	}
	detach := func(host string) func(*testing.T, env) {
		return func(_ *testing.T, e env) {
			_, _ = e.c.Disconnect(context.Background(), KindVolume, e.v.Name, host)
		}
	}
	attach := func(host string) func(*testing.T, env) {
		return func(_ *testing.T, e env) {
			_, _, _ = e.c.Connect(context.Background(), KindVolume, e.v.Name, host, 1, true)
		}
	}
	bind := func(host string, iqns ...string) func(*testing.T, env) {
		return func(_ *testing.T, e env) {
			_, _, _ = e.c.SetBindings(context.Background(), host, iqns, nil, nil)
		}
	}
	pr := func(iqns ...string) func(*testing.T, env) {
		return func(_ *testing.T, e env) { e.write(savedPRFor(iqns...)) }
	}
	for _, tc := range []struct {
		name  string
		steps []func(*testing.T, env)
		want  []string // explained for the file as it is now
	}{
		{"detached", []func(*testing.T, env){detach("holder")}, []string{holder}},
		{"binding dropped", []func(*testing.T, env){bind("holder", "iqn.x:new")}, []string{holder}},
		{"both detached", []func(*testing.T, env){detach("holder"), detach("other")},
			[]string{holder, other}},
		{"same contents written again", []func(*testing.T, env){detach("holder"), pr(holder, other)}, nil},
		{"one before a PR command and one after",
			[]func(*testing.T, env){detach("holder"), pr(other), detach("other")}, []string{other}},
		{"never registered", []func(*testing.T, env){pr(other), detach("holder")}, nil},
		{"attached again", []func(*testing.T, env){detach("holder"), attach("holder")}, []string{holder}},
		{"detached twice", []func(*testing.T, env){detach("holder"), attach("holder"), detach("holder")},
			[]string{holder}},
		{"registered after attaching again", []func(*testing.T, env){
			detach("holder"), attach("holder"), pr(holder, other)}, nil},
		{"moved to another attached host", []func(*testing.T, env){
			bind("holder", "iqn.x:new"), bind("other", other, holder)}, []string{holder}},
		{"another attached", []func(*testing.T, env){detach("holder"), detach("other"), attach("other")},
			[]string{holder, other}},
		{"file cut short", []func(*testing.T, env){
			func(_ *testing.T, e env) { e.write(strings.TrimSuffix(savedPRFor(holder), "\x00")) }, detach("holder")}, nil},
		{"not saved", []func(*testing.T, env){detach("other"),
			func(t *testing.T, e env) { blockPersist(t, e.c) }, detach("holder")}, []string{other}},
		{"deleted", []func(*testing.T, env){detach("holder"), detach("other"),
			func(t *testing.T, e env) {
				if err := e.c.Delete(context.Background(), KindVolume, e.v.Name); err != nil {
					t.Fatal(err)
				}
				e.write(savedPRFor(holder, other))
				if len(e.c.st.Detached) != 0 {
					t.Errorf("a deleted volume left %v", e.c.st.Detached)
				}
			}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, v, root := stageHolderAt(t, holder)
			c.cfg.DBRoot = emptyPRStore(t)
			if err := c.adoptPRStore(); err != nil {
				t.Fatal(err)
			}
			stageLive(t, c, root)
			path := lio.APTPLPath(c.cfg.DBRoot, v.WWN)
			at := time.Now()
			write := func(body string) {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				at = at.Add(time.Millisecond)
				if err := os.Chtimes(path, at, at); err != nil {
					t.Fatal(err)
				}
			}
			write(savedPRFor(holder, other))
			for _, step := range tc.steps {
				step(t, env{c, v, write})
			}

			// What a restart would find.
			var got []string
			d := readDB(t, filepath.Dir(c.dbPath)).Detached[v.UUID]
			if version, _, err := savedPRVersion(path); err == nil && d.SavedPR == version {
				got = d.Initiators
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("explained = %v, want %v (%+v)", got, tc.want, d)
			}
			if !reflect.DeepEqual(c.st.Detached[v.UUID], d) {
				t.Errorf("in memory %+v, saved %+v", c.st.Detached[v.UUID], d)
			}
		})
	}
}

// holdRig is an appliance with a volume, reserved by the first of its two hosts
// when it was last served, on a plain directory in place of configfs. Such a
// directory loads no reservation, so what is live is staged beforehand.
type holdRig struct {
	*Coordinator
	t    *testing.T
	v    Object
	root string // the configfs tree
	e    *events
	at   time.Time
	// loads is how many registrations the kernel will take from the saved file:
	// those of the initiators that are mapped then.
	loads int
}

const rigHolder, rigOther = "iqn.x:holder", "iqn.x:other"

func newHoldRig(t *testing.T) *holdRig {
	t.Helper()
	c, v, _ := stageHolderAt(t, "")
	c.cfg = Config{TargetIQN: IQNPrefix + machineA, MachineIDPath: machineIDFile(t, machineA),
		Portals: []lio.Portal{p("10.0.0.1", 3260)}, DBRoot: emptyPRStore(t)}
	if err := c.adoptPRStore(); err != nil {
		t.Fatal(err)
	}
	r := &holdRig{Coordinator: c, t: t, v: v, at: time.Now(), loads: 2}
	r.save()
	return r
}

// save writes the reservation as the kernel does for each PR command.
func (r *holdRig) save() {
	r.t.Helper()
	body := strings.ReplaceAll(savedPRFor(rigHolder, rigOther), "target_node=t\n", "target_node="+r.cfg.TargetIQN+"\n")
	body = strings.Replace(body, "res_holder=0\n", "res_holder=1\nres_type=05\nres_scope=00\n", 1)
	path := lio.APTPLPath(r.cfg.DBRoot, r.v.WWN)
	r.at = r.at.Add(time.Millisecond)
	if err := errors.Join(os.WriteFile(path, []byte(body), 0o600), os.Chtimes(path, r.at, r.at)); err != nil {
		r.t.Fatal(err)
	}
}

// live stages what the kernel reports of the volume: that iqn holds it, or
// nobody for "".
func (r *holdRig) live(iqn string) {
	r.t.Helper()
	holder, regs := noHolder, "None"
	if iqn != "" {
		const reg = "iSCSI Node: %s,i,0x00023d000004 Key: 0x0000000000000001 PRgen: 0x00000000"
		holder, regs = holderText(iqn), fmt.Sprintf(reg+"\n"+reg, rigHolder, rigOther)
	}
	// If the volume was taken down, this is for when it is brought up again.
	fs, obj := configfs.New(r.root), []string{"core", "fileio_1", backstoreName(r.v.UUID)}
	if up, err := fs.Exists(obj...); err != nil {
		r.t.Fatal(err)
	} else if !up {
		if err := errors.Join(fs.Mkdir(obj[:2]...), fs.Mkdir(obj...)); err != nil {
			r.t.Fatal(err)
		}
		defer func() {
			if err := fs.Rmdir(obj...); err != nil {
				r.t.Fatal(err)
			}
		}()
	}
	for attr, body := range map[string]string{
		"info":                       "TCM FILEIO ID: 0  File: " + r.store.DiskPath(r.v.UUID) + "  Size: 1  Mode: O_DSYNC",
		"pr/res_holder":              holder,
		"pr/res_pr_registered_i_pts": "SPC-3 PR Registrations:\n" + regs,
		"pr/res_pr_generation":       fmt.Sprintf("0x%08x", r.loads),
		"pr/res_pr_type":             "SPC-3 Reservation Type: Write Exclusive Access, Registrants Only",
		"pr/res_pr_holder_tg_port": "SPC-3 Reservation: iSCSI Target Node Endpoint: " + r.cfg.TargetIQN + "\n" +
			"SPC-3 Reservation: Relative Port Identifier Tag: 1 iSCSI Portal Group Tag: 1 iSCSI Logical Unit: 1",
	} {
		// Not through the desired config, which leaves a held volume out.
		p := filepath.Join(r.root, "core/fileio_1", backstoreName(r.v.UUID), attr)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(body+"\n"), 0o644)); err != nil {
			r.t.Fatal(err)
		}
	}
}

// boot starts the appliance from its records on a kernel with no target, in
// which iqn will turn out to hold the volume's reservation.
//
// A plain directory gets no attributes when it is made, as one in configfs
// does. So everything the volume and its hosts could need is there already, but
// links nothing, which grants no access.
func (r *holdRig) boot(iqn string) {
	r.t.Helper()
	r.root = r.t.TempDir()
	r.holds = nil
	stageConfigfsSkeleton(r.t, r.Coordinator, r.root)
	tpg := "iscsi/" + r.cfg.TargetIQN + "/tpgt_1/"
	vol := "core/fileio_1/" + backstoreName(r.v.UUID)
	files := map[string]string{
		tpg + "enable":                                    "0",
		tpg + "attrib/prod_mode_write_protect":            "0",
		tpg + "np/" + r.cfg.Portals[0].String() + "/iser": "0",
	}
	for _, acl := range []string{rigHolder + "/lun_0", rigHolder + "/lun_1", rigOther + "/lun_1"} {
		files[tpg+"acls/"+acl+"/write_protect"] = "0"
	}
	for name, body := range files {
		name = filepath.Join(r.root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, []byte(body+"\n"), 0o644)); err != nil {
			r.t.Fatal(err)
		}
	}
	for _, d := range []string{tpg + "lun/lun_1", vol + "/attrib", vol + "/wwn"} {
		if err := os.MkdirAll(filepath.Join(r.root, d), 0o755); err != nil {
			r.t.Fatal(err)
		}
	}
	r.live(iqn)
	r.start()
}

// start starts the appliance on the kernel as it is.
func (r *holdRig) start() {
	r.t.Helper()
	r.e = newEvents(r.t)
	r.cfg.Logger = r.e.log
	dir := filepath.Dir(r.dbPath)
	if err := r.persist(context.Background(), nil); err != nil {
		r.t.Fatal(err)
	}
	c, err := Open(dir, r.store, lio.New(configfs.New(r.root)), r.cfg)
	if err != nil {
		r.t.Fatalf("one volume must not stop a start: %v", err)
	}
	r.Coordinator = c
	r.e.none(r.t, eventHealthChanged) // what it starts with is not a change
}

// wantServed checks which initiators can write to the volume, that no other has
// any mapping of it, and that the other volume is served whatever happens.
func (r *holdRig) wantServed(iqns ...string) {
	r.t.Helper()
	access := func(iqn, lun string) (mapped, writable bool) {
		d := filepath.Join(r.root, "iscsi", r.cfg.TargetIQN, "tpgt_1/acls", iqn, lun)
		files, err := filepath.Glob(filepath.Join(d, "*"))
		if err != nil {
			r.t.Fatal(err)
		}
		wp, err := os.ReadFile(filepath.Join(d, "write_protect"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			r.t.Fatal(err)
		}
		return len(files) == 2, len(files) == 2 && strings.TrimSpace(string(wp)) == "0"
	}
	for _, iqn := range []string{rigHolder, rigOther} {
		want := slices.Contains(iqns, iqn)
		if mapped, writable := access(iqn, "lun_1"); mapped != want || writable != want {
			r.t.Errorf("%s: mapped %v, writable %v, want %v", iqn, mapped, writable, want)
		}
	}
	if _, writable := access(rigHolder, "lun_0"); !writable {
		r.t.Error("the other volume is not served")
	}
}

func (r *holdRig) wantHeld(reason string) {
	r.t.Helper()
	r.wantServed()
	h := r.HealthSnapshot()
	if len(h.PRHeld) != 1 || !strings.HasPrefix(h.PRHeld[0], r.v.Name+": ") || !strings.Contains(h.PRHeld[0], reason) {
		r.t.Errorf("pr_held = %q, want the volume and %q", h.PRHeld, reason)
	}
	rec := httptest.NewRecorder()
	Handler(r.Coordinator).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, APIPrefix+"/health", nil))
	var body struct {
		Status string
		PRHeld []string `json:"pr_held"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		r.t.Fatal(err)
	}
	if rec.Code != http.StatusOK || body.Status != healthWarning || !slices.Equal(body.PRHeld, h.PRHeld) {
		r.t.Errorf("GET /health = %d %+v", rec.Code, body)
	}
	r.e.one(r.t, eventPRHeld)
}

func (r *holdRig) attach(host string) error {
	r.t.Helper()
	_, _, err := r.Connect(context.Background(), KindVolume, r.v.Name, host, 1, true)
	return err
}

func (r *holdRig) detach(host string) {
	r.t.Helper()
	if _, err := r.Disconnect(context.Background(), KindVolume, r.v.Name, host); err != nil {
		r.t.Fatal(err)
	}
}

// A volume is brought up for its hosts only with the reservation it had, or
// once that is known to be over.
func TestAVolumeWithoutItsReservationIsHeldAtAStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(r *holdRig)
		live   string
		held   string // in the reason, or "" if served
		served []string
	}{
		{"restored", func(*holdRig) {}, rigHolder, "", []string{rigHolder, rigOther}},
		{"not in force", func(*holdRig) {}, "", "nothing holds a reservation now", nil},
		{"holder detached", func(r *holdRig) { r.boot(rigHolder); r.detach("holder"); r.loads = 1 }, "", "", []string{rigOther}},
		{"holder detached before a PR command", func(r *holdRig) { r.boot(rigHolder); r.detach("holder"); r.save() },
			"", "no record of detaching", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHoldRig(t)
			tc.before(r)
			r.boot(tc.live)
			if tc.held != "" {
				r.wantHeld(tc.held)
				return
			}
			r.wantServed(tc.served...)
			if h := r.HealthSnapshot(); len(h.PRHeld) != 0 {
				t.Errorf("pr_held = %q", h.PRHeld)
			}
			r.e.none(t, eventPRHeld)
		})
	}
}

// What is done to a held volume must not read as an explanation, or detaching
// its hosts one by one would be a way to have it served with nothing decided.
func TestAHoldIsNotEndedByDetaching(t *testing.T) {
	r := newHoldRig(t)
	r.boot("")
	r.wantHeld("nothing holds")
	r.detach("holder")
	r.wantHeld("no record of detaching")
	r.detach("other")
	r.boot("")
	r.wantServed()

	r.e = newEvents(t)
	r.log = r.e.log
	assertCode(t, r.attach("other"), http.StatusConflict, CodeReservationHeld)
	r.wantServed()
	if n := len(r.connectionsOf(r.v.UUID)); n != 0 {
		t.Errorf("the refused connection was recorded: %d", n)
	}
	if len(readDB(t, filepath.Dir(r.dbPath)).Exports) != 1 {
		t.Error("the refused connection took an export index")
	}

	// The holder can settle it, so its connection stands even if it does not.
	for range 2 {
		assertCode(t, r.attach("holder"), http.StatusConflict, CodeReservationHeld)
		r.wantHeld("nothing holds")
	}
	var created []any
	for _, ev := range r.e.find(t, eventConnectionCreate) {
		created = append(created, ev["created"])
	}
	if !reflect.DeepEqual(created, []any{false, true, false}) {
		t.Errorf("created = %v, want it for the one that was recorded", created)
	}
	for range 2 {
		assertCode(t, r.attach("other"), http.StatusConflict, CodeReservationHeld)
		if n := len(r.connectionsOf(r.v.UUID)); n != 1 {
			t.Errorf("%d connections, want only the holder's", n)
		}
		r.save() // a change worth another try is not one this host can help with
	}
}

func TestAttachingTheHolderEndsAHold(t *testing.T) {
	r := newHoldRig(t)
	r.st.Connections = slices.DeleteFunc(r.st.Connections,
		func(cn *Connection) bool { return cn.ObjectUUID == r.v.UUID && cn.HostUUID == hHolder })
	r.boot("")
	r.wantHeld("no record of detaching")
	r.live(rigHolder)
	if err := r.attach("holder"); err != nil {
		t.Fatal(err)
	}
	r.wantServed(rigHolder, rigOther)
	want(t, r.e.one(t, eventPRHoldEnded), "outcome", "restored")
	if h := r.HealthSnapshot(); h.Status() != healthOK || len(h.PRHeld) != 0 {
		t.Errorf("health = %s, pr_held %q", h.Status(), h.PRHeld)
	}
}

// Each try shows the holder's host the device and may take it away again.
func TestAHeldVolumeIsTriedAgainOnlyAfterAChange(t *testing.T) {
	r := newHoldRig(t)
	r.boot("")
	r.live(rigHolder) // enough, if it were looked at
	r.RecheckPR(context.Background())
	r.wantHeld("nothing holds")

	r.live("")
	r.save()
	r.RecheckPR(context.Background())
	r.wantHeld("nothing holds")
	r.e.none(t, eventPRHoldEnded)

	r.live(rigHolder)
	r.save()
	r.RecheckPR(context.Background())
	r.wantServed(rigHolder, rigOther)
	r.e.one(t, eventPRHoldEnded)

	// Being served, it stays so whatever a later check finds.
	r.live("")
	r.save()
	r.RecheckPR(context.Background())
	r.applied = nil
	if _, err := r.reconcile(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	r.start()
	r.wantServed(rigHolder, rigOther)
	if h := r.HealthSnapshot(); len(h.PRHeld) != 0 {
		t.Errorf("a served volume is held: %q", h.PRHeld)
	}
}

// With its directory out of sight, a reservation looks like none.
func TestAMissingReservationDirectoryDoesNotEndAHold(t *testing.T) {
	r := newHoldRig(t)
	r.boot("")
	dir := filepath.Join(r.cfg.DBRoot, "pr")
	if err := errors.Join(os.Rename(dir, dir+".away"), os.Mkdir(dir, 0o755)); err != nil {
		t.Fatal(err)
	}
	r.RecheckPR(context.Background())
	r.wantHeld("could not tell")
	r.detach("holder")
	r.detach("other")
	assertCode(t, r.attach("other"), http.StatusConflict, CodeReservationHeld)
	r.wantServed()
	if err := errors.Join(os.Remove(dir), os.Rename(dir+".away", dir)); err != nil {
		t.Fatal(err)
	}
	r.loads = 1
	r.live(rigHolder)
	if err := r.attach("holder"); err != nil {
		t.Fatal(err)
	}
	r.wantServed(rigHolder)
}

// A saved file without the reservation says it can't be restored, not that it is
// over.
func TestLosingTheSavedReservationDoesNotEndAHold(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(path string) error
	}{
		{"file removed", os.Remove},
		{"no holder left in it", func(path string) error {
			return os.WriteFile(path, []byte(savedPRFor(rigHolder, rigOther)), 0o600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHoldRig(t)
			r.boot("")
			r.wantHeld("nothing holds")
			if err := tc.lose(lio.APTPLPath(r.cfg.DBRoot, r.v.WWN)); err != nil {
				t.Fatal(err)
			}
			r.RecheckPR(context.Background())
			r.wantHeld("no longer in the saved reservation file")
			r.detach("holder")
			r.detach("other")
			assertCode(t, r.attach("holder"), http.StatusConflict, CodeReservationHeld)
			r.e.none(t, eventPRHoldEnded)
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// The volume is down whether or not a later step of the pass failed, and
// whoever reads that in the log then looks at /health.
func TestAHoldFromAPassThatFailedIsReported(t *testing.T) {
	r := newHoldRig(t)
	r.boot(rigHolder)
	var published []string
	log, _, err := applog.New(applog.Options{Format: "json", Out: writerFunc(func(b []byte) (int, error) {
		if bytes.Contains(b, []byte(eventPRHeld)) {
			published = r.HealthSnapshot().PRHeld
		}
		return len(b), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	r.log = log
	r.noteHeld(context.Background(), lio.Report{Held: []lio.HeldBackstore{{Name: backstoreName(r.v.UUID), Reason: "why"}}}, nil)
	r.publish(context.Background(), nil)
	if len(published) != 1 || !strings.Contains(published[0], "why") {
		t.Errorf("/health had %q when the hold was logged", published)
	}
	if r.backstoreOf(r.v.UUID) != nil {
		t.Error("the next pass would serve it")
	}

	// What changed while it was being tried is worth another try.
	r.noteHeld(context.Background(), lio.Report{Held: []lio.HeldBackstore{{Name: backstoreName(r.v.UUID), Reason: "why"}}},
		map[string]string{r.v.UUID: "as it was"})
	if got := r.holds[r.v.UUID].tried; got != "as it was" {
		t.Errorf("tried = %q, want the situation from before the pass", got)
	}

	// A later pass that failed while trying it again shows nothing.
	r.noteHeld(context.Background(), lio.Report{}, map[string]string{r.v.UUID: "again"})
	if h := r.holds[r.v.UUID]; h.why == nil || h.tried == "again" {
		t.Errorf("hold = %+v, want it kept and still worth a try", h)
	}
}

// How a hold ended is read from the kernel, and a read that fails says nothing.
func TestHowAHoldEndedIsNotGuessed(t *testing.T) {
	for _, tc := range []struct{ holder, want string }{
		{holderText(rigHolder), "restored"},
		{noHolder, "ended"},
		{"something the kernel never says", "unknown"},
	} {
		r := newHoldRig(t)
		r.boot(rigHolder)
		desired := r.desiredLIO()
		held := lio.Report{Held: []lio.HeldBackstore{{Name: backstoreName(r.v.UUID), Reason: "why"}}}
		r.noteHeld(context.Background(), held, nil)
		holder := filepath.Join(r.root, "core/fileio_1", backstoreName(r.v.UUID), "pr/res_holder")
		if err := os.WriteFile(holder, []byte(tc.holder+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r.settleHeld(context.Background(), desired, lio.Report{}, map[string]string{r.v.UUID: "changed since"})
		r.publish(context.Background(), nil)
		want(t, r.e.one(t, eventPRHoldEnded), "outcome", tc.want)
	}
}

// The kernel had already lost the reservation when the hosts were detached, so
// what they were detached from says nothing about it.
func TestADetachFromAVolumeThatIsNotServedExplainsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		away func(r *holdRig) // takes the volume out of service, until the next boot
	}{
		{"file missing", func(r *holdRig) {
			disk := r.store.DiskPath(r.v.UUID)
			if err := os.Rename(disk, disk+".away"); err != nil {
				t.Fatal(err)
			}
			r.boot("")
			if err := os.Rename(disk+".away", disk); err != nil {
				t.Fatal(err)
			}
		}},
		{"file cut short", func(r *holdRig) {
			disk := r.store.DiskPath(r.v.UUID)
			if err := os.Truncate(disk, 1); err != nil {
				t.Fatal(err)
			}
			r.boot("")
			if err := os.Truncate(disk, r.v.Capacity); err != nil {
				t.Fatal(err)
			}
		}},
		{"withheld after a failed clear", func(r *holdRig) {
			r.boot(rigHolder)
			path := lio.APTPLPath(r.cfg.DBRoot, r.v.WWN)
			if err := errors.Join(os.Remove(path), os.MkdirAll(filepath.Join(path, "x"), 0o755)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ClearReservation(context.Background(), KindVolume, r.v.Name, r.v.Name); err == nil {
				t.Fatal("setup: the clear must fail")
			}
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			r.save()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHoldRig(t)
			tc.away(r)
			r.wantServed()
			r.detach("holder")
			r.boot("")
			r.wantHeld("no record of detaching")
		})
	}
}

// Finding a file gone changes /health, so it has to say so as anything else that
// changes it does.
func TestAFileFoundMissingReportsTheHealthChange(t *testing.T) {
	r := newHoldRig(t)
	r.boot(rigHolder)
	r.detach("holder")
	r.detach("other")
	r.e = newEvents(t)
	r.log = r.e.log
	if err := os.Remove(r.store.DiskPath(r.v.UUID)); err != nil {
		t.Fatal(err)
	}
	assertCode(t, r.attach("holder"), http.StatusConflict, CodeUnsupportedState)
	want(t, r.e.one(t, eventHealthChanged), "to", healthWarning)
}

// The clear is how an operator overrides a hold, after copying the data.
func TestClearingTheReservationEndsAHold(t *testing.T) {
	ctx := context.Background()
	r := newHoldRig(t)
	r.boot("")
	_, created, err := r.Create(ctx, KindSnapshot,
		CreateRequest{Name: "before", Source: r.v.Name, SourceKind: KindVolume})
	switch {
	case errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENOTTY):
		t.Logf("not copied, which needs a reflink filesystem: %v", err)
	case err != nil || !created:
		t.Errorf("a held volume can't be copied: created %v, %v", created, err)
	}
	r.wantHeld("nothing holds")
	out, err := r.ClearReservation(ctx, KindVolume, r.v.Name, r.v.Name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Warning, "disappear") || !strings.Contains(out.Warning, "re-register") {
		t.Errorf("warning = %q, but no host had the volume", out.Warning)
	}
	r.wantServed(rigHolder, rigOther)
	want(t, r.e.one(t, eventPRHoldEnded), "outcome", "cleared")
	r.boot("")
	r.wantServed(rigHolder, rigOther)
}

func TestDeletingAHeldVolumeEndsItsHold(t *testing.T) {
	r := newHoldRig(t)
	r.boot("")
	r.detach("holder")
	r.detach("other")
	if err := r.Delete(context.Background(), KindVolume, r.v.Name); err != nil {
		t.Fatal(err)
	}
	want(t, r.e.one(t, eventPRHoldEnded), "outcome", "deleted")
	if h := r.HealthSnapshot(); len(h.PRHeld) != 0 {
		t.Errorf("pr_held = %q", h.PRHeld)
	}
}
