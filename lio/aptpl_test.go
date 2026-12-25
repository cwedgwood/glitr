package lio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
	_ "github.com/cwedgwood/glitr/lio/configfs/configfstest"
)

// stageBackstoreDir prepares a synthetic configfs object directory. The
// wwn/ and pr/ subdirectories exist automatically on real configfs but not
// in a tmpdir, and WriteAttr does not create parents. Leaving "enable"
// absent makes ensureBackstore take its create path (Mkdir is idempotent).
func stageBackstoreDir(t *testing.T, root string, b Backstore) {
	t.Helper()
	obj := filepath.Join(append([]string{root}, b.objPath()...)...)
	for _, sub := range []string{"wwn", "pr", "attrib"} {
		if err := os.MkdirAll(filepath.Join(obj, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := stageAttr(configfs.New(root), "T10 VPD Unit Serial Number: "+b.WWN,
		append(b.objPath(), "wwn", "vpd_unit_serial")...); err != nil {
		t.Fatal(err)
	}
	if err := stageAttr(configfs.New(root), "", append(b.objPath(), "alias")...); err != nil {
		t.Fatal(err)
	}
}

// testDev is a regular file that exists, which creating a backstore requires.
// It is never opened.
var testDev = os.Args[0]

// stageExport stages b exported to iqnA and iqnB at LUN 0, the mappings the
// records in the loading tests are saved against.
func stageExport(t *testing.T, root string, b Backstore) Config {
	t.Helper()
	cfg := exportCfg(b, map[string][]int{iqnA: {0}, iqnB: {0}})
	stageBackstoreDir(t, root, b)
	stageTargets(t, root, cfg)
	return cfg
}

// stageReserved makes b's live reservation one of type typ, held by iqn.
func stageReserved(t *testing.T, root string, b Backstore, iqn string, typ int) {
	t.Helper()
	fs := configfs.New(root)
	regs := liveRegs()
	if iqn != "" {
		regs = liveRegs(iqn, uint64(1))
	}
	stagePR(t, fs, b, map[string]string{
		"res_pr_registered_i_pts": regs,
		"res_holder":              liveHolder(iqn),
		"res_pr_type":             "SPC-3 Reservation Type: " + prTypes[typ],
	})
	stageHolderPort(t, fs, b, testTargetIQN, 1)
	stageBound(t, root, b, 1)
}

// stageBound makes the kernel count n registrations on b once it is made again.
func stageBound(t *testing.T, root string, b Backstore, n int) {
	t.Helper()
	stagePR(t, configfs.New(root), b, map[string]string{"res_pr_generation": fmt.Sprintf("0x%08x", n)})
}

// stageServed makes cfg look as a finished pass left it.
func stageServed(t *testing.T, root string, cfg Config) {
	t.Helper()
	link := func(target, dir []string) {
		t.Helper()
		if err := os.Symlink(filepath.Join(append([]string{root}, target...)...),
			filepath.Join(append(append([]string{root}, dir...), "link")...)); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range cfg.Backstores {
		stageEnabled(t, root, b)
	}
	for _, tg := range cfg.Targets {
		for _, g := range tg.TPGs {
			for _, l := range g.LUNs {
				b, _ := cfg.backstoreAt(tg.IQN, g.Tag, l.Index)
				link(b.objPath(), lunPath(tg.IQN, g.Tag, l.Index))
			}
			for _, acl := range g.ACLs {
				for _, m := range acl.MappedLUNs {
					link(lunPath(tg.IQN, g.Tag, m.TPGLUN), mappedLunPath(tg.IQN, g.Tag, acl.InitiatorIQN, m.Index))
				}
			}
		}
	}
}

// backstoreAt returns the backstore a TPG LUN exposes.
func (cfg Config) backstoreAt(iqn string, tag, lun int) (Backstore, bool) {
	for _, t := range cfg.Targets {
		if t.IQN != iqn {
			continue
		}
		for _, g := range t.TPGs {
			if g.Tag != tag {
				continue
			}
			for _, l := range g.LUNs {
				if l.Index != lun {
					continue
				}
				for _, b := range cfg.Backstores {
					if b.Name == l.Backstore {
						return b, true
					}
				}
			}
		}
	}
	return Backstore{}, false
}

// stageAttr puts an attribute in the tree without going through what is tested.
func stageAttr(fs *configfs.FS, v string, parts ...string) error {
	return os.WriteFile(fs.Path(parts...), []byte(v+"\n"), 0o644)
}

// testWWN is the serial of a backstore whose test is not about serials.
const testWWN = "0123456789abcdef"

func testBackstore() Backstore {
	return Backstore{Type: FileIO, HBA: 0, Name: "vol_test", Dev: testDev, Size: 1 << 20, WWN: testWWN}
}

func aptplFile(t *testing.T, root string, b Backstore) (string, bool) {
	t.Helper()
	p := filepath.Join(append(append([]string{root}, b.objPath()...), "pr", "res_aptpl_metadata")...)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data), true
}

// TestAPTPLLoadedOnCreate checks that saved PR records are written at
// backstore creation, and that each record is written SEPARATELY: the
// kernel parses one registration per store, so a joined blob would be
// rejected with EINVAL. A plain file truncates on each write, so observing
// only the final record is what proves the writes were separate.
func TestAPTPLLoadedOnCreate(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)

	var gotFor []string
	recs := []string{savedRec(iqnA, 1, 0, false), savedRec(iqnB, 2, 0, false)}
	stageBound(t, root, b, len(recs))
	m := New(configfs.New(root))
	supply(m, func(bs Backstore) ([]string, error) {
		gotFor = append(gotFor, bs.Name)
		return recs, nil
	})

	if _, err := m.Apply(cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Called at least once for this backstore (the create path). The
	// post-apply verification pass consults it again, read-only.
	if len(gotFor) == 0 || gotFor[0] != b.Name {
		t.Fatalf("provider called for %v, want at least [%s]", gotFor, b.Name)
	}
	got, ok := aptplFile(t, root, b)
	if !ok {
		t.Fatal("res_aptpl_metadata was never written")
	}
	if want := recs[1] + "\n"; got != want {
		t.Errorf("res_aptpl_metadata = %q, want %q (records must be written one at a time)", got, want)
	}
}

// TestAPTPLNotLoadedForExistingBackstore: the kernel refuses res_aptpl_metadata
// with EINVAL while the device is exported, so a pass that finds the backstore
// in service must not write it.
func TestAPTPLNotLoadedForExistingBackstore(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)

	stageServed(t, root, cfg)
	m := New(configfs.New(root))
	supply(m, func(Backstore) ([]string, error) {
		return []string{savedRec(iqnA, 1, 0, false)}, nil
	})

	if _, err := m.Apply(cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// The saved state may still be read, for the check after the pass.
	if _, ok := aptplFile(t, root, b); ok {
		t.Error("res_aptpl_metadata was written for an already-enabled backstore; the kernel would reject it with EINVAL")
	}
}

// TestAPTPLNotStagedTwice: an object left by a create that stopped before
// enable may already hold staged records, so it must be removed rather than
// staged onto again.
func TestAPTPLNotStagedTwice(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)
	fs := configfs.New(root)
	if err := stageAttr(fs, "0", append(b.objPath(), "enable")...); err != nil {
		t.Fatal(err)
	}
	m := New(fs)
	supply(m, func(Backstore) ([]string, error) {
		return []string{savedRec(iqnA, 1, 0, true)}, nil
	})
	if err := os.Mkdir(fs.Path(append(b.objPath(), "child")...), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Apply(cfg); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Errorf("apply: %v, want the failure to remove the object", err)
	}
	if got, ok := aptplFile(t, root, b); ok {
		t.Errorf("staged %q onto an object that may already hold it", got)
	}
}

// TestAPTPLProviderErrorIsFailStop: losing saved reservations must not be
// silent. If we cannot determine what was reserved, the apply fails rather
// than quietly bringing the volume up unreserved.
func TestAPTPLProviderErrorIsFailStop(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)

	sentinel := errors.New("saved PR state unreadable")
	m := New(configfs.New(root))
	supply(m, func(Backstore) ([]string, error) { return nil, sentinel })

	_, err := m.Apply(cfg)
	if err == nil {
		t.Fatal("apply succeeded despite an unreadable saved-PR-state error")
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("error does not wrap the provider error: %v", err)
	}
}

// TestAPTPLNoProviderIsNoop: the hook is optional; without it nothing is
// written and behaviour is unchanged.
func TestAPTPLNoProviderIsNoop(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)

	m := New(configfs.New(root))
	if _, err := m.Apply(cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, ok := aptplFile(t, root, b); ok {
		t.Error("res_aptpl_metadata written with no provider installed")
	}
}

// TestAPTPLFailureDoesNotLeaveEnabledBackstore: records are loaded before the
// backstore is enabled. If loading fails, an enabled backstore must not stay,
// or the next pass would take it as finished and export it without its
// reservation.
func TestAPTPLFailureDoesNotLeaveEnabledBackstore(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)

	stageBound(t, root, b, 1)
	fail := true
	calls := 0
	rec := savedRec(iqnA, 1, 0, false)
	m := New(configfs.New(root))
	supply(m, func(Backstore) ([]string, error) {
		calls++
		if fail {
			return nil, errors.New("saved PR state unreadable")
		}
		return []string{rec}, nil
	})

	if _, err := m.Apply(cfg); err == nil {
		t.Fatal("first Apply should fail when the provider fails")
	}

	// The second pass must try again.
	fail = false
	if _, err := m.Apply(cfg); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	// The check after a pass reads the saved state too.
	if calls < 2 {
		t.Errorf("provider called %d times, want >= 2 — a failed restore must be retried, not skipped", calls)
	}
	got, ok := aptplFile(t, root, b)
	if !ok {
		t.Fatal("res_aptpl_metadata never written on retry: the backstore is exportable with NO restored reservations (fail-open)")
	}
	if want := rec + "\n"; got != want {
		t.Errorf("res_aptpl_metadata = %q, want %q", got, want)
	}
}

// TestAPTPLDynamicACLsRefuseASavedReservation: an enabled TPG that admits any
// initiator lets those logged in write as soon as it has the volume, before its
// reservation is proven. The live settings decide, as a config can omit them. Here
// it is the second of two TPGs.
func TestAPTPLDynamicACLsRefuseASavedReservation(t *testing.T) {
	b := testBackstore()
	const iqnC = "iqn.1993-08.org.debian:01:glitr-init-c"
	holds := savedRec(iqnA, 1, 0, true)
	for _, tc := range []struct {
		name            string
		enable, gen, wp string // live
		attrs           map[string]string
		rec             string
		held            bool
	}{
		{"holder not mapped", "0", "1", "0", nil, savedRec(iqnC, 1, 0, true), true},
		{"holder mapped", "1", "1", "0", nil, holds, true},
		{"turned on", "1", "0", "0", map[string]string{"generate_node_acls": "1"}, holds, true},
		{"turned off", "1", "1", "0", map[string]string{"generate_node_acls": "0"}, holds, false},
		{"taken as off by a delta", "1", "1", "0", map[string]string{"generate_node_acls": "0"}, holds, true},
		{"not an attribute", "1", "1", "0", map[string]string{"enable": "0"}, holds, true},
		{"read-only", "1", "1", "1", nil, holds, false},
		{"not enabled", "0", "1", "0", nil, holds, false},
		{"explicit ACLs only", "1", "0", "0", nil, holds, false},
		{"only a registration", "1", "1", "0", nil, savedRec(iqnA, 1, 0, false), true},
		{"nothing saved", "1", "1", "0", nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := exportCfg(b, map[string][]int{iqnA: {0}, iqnB: {0}})
			tpgs := &cfg.Targets[0].TPGs
			*tpgs = append(*tpgs, TPG{Tag: 2, LUNs: (*tpgs)[0].LUNs, Attributes: tc.attrs})
			stageBackstoreDir(t, root, b)
			stageTargets(t, root, cfg)
			stageReserved(t, root, b, iqnA, prTypeWriteExclusiveRegOnly)
			m := New(configfs.New(root))
			for tag, gen := range map[int]string{1: "0", 2: tc.gen} {
				tpg := tpgPath(testTargetIQN, tag)
				if err := errors.Join(
					stageAttr(m.fs, tc.enable, append(tpg, "enable")...),
					stageAttr(m.fs, gen, append(tpg, "attrib", "generate_node_acls")...),
					stageAttr(m.fs, tc.wp, append(tpg, "attrib", "demo_mode_write_protect")...),
				); err != nil {
					t.Fatal(err)
				}
			}
			var recs []string
			if tc.rec != "" {
				recs = []string{tc.rec}
			}
			supply(m, func(Backstore) ([]string, error) { return recs, nil })
			add := cfg
			if tc.name == "taken as off by a delta" {
				add.Targets = []Target{{IQN: testTargetIQN, TPGs: slices.Clone(*tpgs)}}
				add.Targets[0].TPGs[1].Attributes = nil
			}
			rep, err := m.ApplyDelta(cfg, Delta{Add: add})
			if err != nil || (len(rep.Held) == 1) != tc.held {
				t.Errorf("held %v, %v, want %v", rep.Held, err, tc.held)
			}
			created := slices.DeleteFunc(slices.Clone(rep.Changes), func(c string) bool { return !strings.HasPrefix(c, "created lun/") })
			if tc.held && len(created) > 1 || !tc.held && len(created) != 2 {
				t.Errorf("held = %v, and created %q", tc.held, created)
			}
			if ok := exists(t, root, b.objPath()...); ok == tc.held {
				t.Errorf("the backstore exists = %v, want %v", ok, !tc.held)
			}
		})
	}
}

// The kernel's LUN numbers are 64 bits wide, and Validate allows any that fit.
func TestAPTPLRecordOfAHighLUN(t *testing.T) {
	lun, err := strconv.Atoi("4294967297")
	if err != nil {
		t.Skip("an int has 32 bits here:", err)
	}
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {lun}})
	g := tpg0(cfg)
	g.LUNs[0].Index, g.ACLs[0].MappedLUNs[0].TPGLUN = lun, lun
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	rec := strings.Replace(savedRec(iqnA, 1, lun, false), "target_lun=1", "target_lun=4294967297", 1)
	recs, err := parseSaved(savedText(rec))
	if err != nil {
		t.Fatal(err)
	}
	if r := recs[0]; !r.exported(exportsOf(cfg, b)) || r.metadata() != rec {
		t.Errorf("staged as %q, exported %v", r.metadata(), r.exported(exportsOf(cfg, b)))
	}
}

// TestAPTPLReservationTypeReachesTheKernel: every type must be written as the
// kernel's "%d" reads it, which is with C's base prefixes, as ParseInt base 0.
func TestAPTPLReservationTypeReachesTheKernel(t *testing.T) {
	for _, want := range []int{1, 3, 5, 6, 7, 8} {
		root := t.TempDir()
		b := testBackstore()
		cfg := stageExport(t, root, b)
		stageReserved(t, root, b, iqnA, want)
		m := New(configfs.New(root))
		supply(m, func(Backstore) ([]string, error) {
			return []string{savedRecType(iqnA, 1, 0, true, want)}, nil
		})
		if _, err := m.Apply(cfg); err != nil {
			t.Fatalf("type %d: apply: %v", want, err)
		}
		got, _ := aptplFile(t, root, b)
		_, v, _ := strings.Cut(got, "res_type=")
		v, _, _ = strings.Cut(v, ",")
		if n, err := strconv.ParseInt(v, 0, 32); err != nil || int(n) != want {
			t.Errorf("type %d was written as res_type=%s, which the kernel reads as %d (%v)", want, v, n, err)
		}
	}
}

// TestAPTPLStagesOnlyExportedRecords: a record staged without its mapping stays
// dormant in the kernel, and binds if the mapping returns, over a reservation
// taken since. A tmpdir keeps only the last write, so the record that must not
// be staged comes last.
func TestAPTPLStagesOnlyExportedRecords(t *testing.T) {
	b := testBackstore()
	full := exportCfg(b, map[string][]int{iqnA: {0}, iqnB: {0}})
	onlyA := exportCfg(b, map[string][]int{iqnA: {0}})
	a, holderB := savedRec(iqnA, 1, 0, false), savedRec(iqnB, 2, 0, true)

	provide := func(m *Manager) {
		supply(m, func(Backstore) ([]string, error) { return []string{a, holderB}, nil })
	}
	for name, cfg := range map[string]Config{"detached": onlyA, "detached and mapped again": full} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			stageExport(t, root, b)
			stageBound(t, root, b, 1)
			m := New(configfs.New(root))
			provide(m)
			detach(m, b, iqnB)
			if _, err := m.Apply(cfg); err != nil {
				t.Fatal(err)
			}
			if got, _ := aptplFile(t, root, b); got != a+"\n" {
				t.Errorf("last record staged is %q, want only %q", got, a)
			}
		})
	}
	// The rest of the config decides, not the part being applied: this pass
	// creates the backstore and touches no mapping.
	t.Run("delta", func(t *testing.T) {
		root := t.TempDir()
		stageExport(t, root, b)
		stageReserved(t, root, b, iqnB, prTypeWriteExclusiveRegOnly)
		stageBound(t, root, b, 2)
		m := New(configfs.New(root))
		provide(m)
		if _, err := m.ApplyDelta(full, Delta{Add: Config{Backstores: []Backstore{b}}}); err != nil {
			t.Fatal(err)
		}
		if got, _ := aptplFile(t, root, b); !strings.Contains(got, iqnB) {
			t.Errorf("last record staged is %q, want the holder's, which is still exported", got)
		}
	})
}

// TestAPTPLAllRegistrantsOutlivesItsHolder: with the holder's mapping gone the
// kernel keeps an All Registrants reservation, on another registration. Any
// other type ends with its holder and must not be handed on.
func TestAPTPLAllRegistrantsOutlivesItsHolder(t *testing.T) {
	const iqnC = "iqn.1993-08.org.debian:01:glitr-init-c"
	b := testBackstore()
	full := exportCfg(b, map[string][]int{iqnA: {0}, iqnB: {0}, iqnC: {0}})
	noA := exportCfg(b, map[string][]int{iqnB: {0}, iqnC: {0}})
	for typ, survives := range map[int]bool{1: false, 3: false, 5: false, 6: false, 7: true, 8: true} {
		recs, err := parseSaved(savedText(
			savedRecType(iqnA, 1, 0, true, typ),
			savedRecType(iqnB, 2, 0, false, 0),
			savedRecType(iqnC, 3, 0, false, 0),
		))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name string
			cfg  Config
			want []string // the holder field of each record staged
		}{
			{"holder attached", full, []string{fmt.Sprintf("res_holder=1,res_type=%d", typ), "res_holder=0", "res_holder=0"}},
			{"holder detached", noA, map[bool][]string{
				true:  {fmt.Sprintf("res_holder=1,res_type=%d", typ), "res_holder=0"},
				false: {"res_holder=0", "res_holder=0"},
			}[survives]},
			{"holder detached and back", full, []string{map[bool]string{
				true: fmt.Sprintf("res_holder=1,res_type=%d", typ), false: "res_holder=0"}[survives], "res_holder=0"}},
			{"all detached", Config{}, nil},
		} {
			recs[0].Detached = c.name == "holder detached and back"
			var got []string
			for _, r := range recordsToStage(exportsOf(c.cfg, b), recs) {
				m := r.metadata()
				m = m[strings.Index(m, "res_holder="):strings.Index(m, ",res_all_tg_pt")]
				got = append(got, strings.TrimSuffix(m, ",res_scope=0"))
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("type %d, %s: staged %q, want %q", typ, c.name, got, c.want)
			}
		}
	}
}

// TestAPTPLHolderIsMappedFirst: a mapping is usable as soon as it is made, and
// the reservation binds only with the holder's. Two volumes held by different
// hosts, so no order of whole ACLs is right for both.
func TestAPTPLHolderIsMappedFirst(t *testing.T) {
	v1, v2 := testBackstore(), testBackstore()
	v2.Name, v2.HBA, v2.WWN = "vol_test2", 1, "fedcba9876543210"
	saved := map[string][]string{
		v1.Name: {savedRec(iqnA, 1, 0, false), savedRec(iqnB, 2, 0, true)},
		v2.Name: {
			strings.Replace(savedRec(iqnA, 1, 1, true), "target_lun=1", "target_lun=2", 1),
			strings.Replace(savedRec(iqnB, 2, 1, false), "target_lun=1", "target_lun=2", 1),
		},
	}
	cfg := exportCfg(v1, map[string][]int{iqnA: {0}, iqnB: {0}})
	cfg.Backstores = append(cfg.Backstores, v2)
	tpg := &cfg.Targets[0].TPGs[0]
	tpg.LUNs = append(tpg.LUNs, LUN{Index: 2, Backstore: v2.Name})
	for i := range tpg.ACLs {
		tpg.ACLs[i].MappedLUNs = append(tpg.ACLs[i].MappedLUNs, MappedLUN{Index: 1, TPGLUN: 2})
	}
	delta := Delta{Add: cfg}

	for name, apply := range map[string]func(*Manager) (Report, error){
		"apply": func(m *Manager) (Report, error) { return m.Apply(cfg) },
		"delta": func(m *Manager) (Report, error) { return m.ApplyDelta(cfg, delta) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			stageBackstoreDir(t, root, v1)
			stageBackstoreDir(t, root, v2)
			stageTargets(t, root, cfg)
			stageReserved(t, root, v1, iqnB, prTypeWriteExclusiveRegOnly)
			stageReserved(t, root, v2, iqnA, prTypeWriteExclusiveRegOnly)
			stageBound(t, root, v1, 2)
			stageBound(t, root, v2, 2)
			m := New(configfs.New(root))
			supply(m, func(b Backstore) ([]string, error) { return saved[b.Name], nil })
			rep, err := apply(m)
			if err != nil {
				t.Fatal(err)
			}
			at := func(iqn string, lun int) int {
				t.Helper()
				i := slices.IndexFunc(rep.Changes, func(c string) bool {
					return strings.HasPrefix(c, fmt.Sprintf("created mappedlun/%s/lun_%d ", iqn, lun))
				})
				if i < 0 {
					t.Fatalf("%s LUN %d was not mapped: %q", iqn, lun, rep.Changes)
				}
				return i
			}
			if at(iqnB, 0) > at(iqnA, 0) || at(iqnA, 1) > at(iqnB, 1) {
				t.Errorf("a volume was mapped for another host before its reservation holder: %q", rep.Changes)
			}
		})
	}
}

// TestAPTPLOrderFollowsWhatWasStaged: the saved file can fail to read after its
// records were staged, and the holder still has to be mapped first.
func TestAPTPLOrderFollowsWhatWasStaged(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)
	stageReserved(t, root, b, iqnB, prTypeWriteExclusiveRegOnly)
	stageBound(t, root, b, 2)
	reads := 0
	m := New(configfs.New(root))
	supply(m, func(Backstore) ([]string, error) {
		if reads++; reads > 1 {
			return nil, errors.New("unreadable")
		}
		return []string{savedRec(iqnA, 1, 0, false), savedRec(iqnB, 2, 0, true)}, nil
	})
	rep, err := m.Apply(cfg)
	if err != nil {
		t.Fatal(err)
	}
	first := slices.IndexFunc(rep.Changes, func(c string) bool { return strings.HasPrefix(c, "created mappedlun/") })
	if first < 0 || !strings.Contains(rep.Changes[first], iqnB) {
		t.Errorf("the holder %s was not mapped first: %q", iqnB, rep.Changes)
	}
}

// TestAPTPLHolderIsReadOnlyUntilItsReservationBinds: the kernel grants the
// mapping first, and another session of the same host could write in between.
func TestAPTPLHolderIsReadOnlyUntilItsReservationBinds(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)
	stageReserved(t, root, b, iqnB, prTypeWriteExclusiveRegOnly)
	stageBound(t, root, b, 2)
	m := New(configfs.New(root))
	supply(m, func(Backstore) ([]string, error) {
		return []string{savedRec(iqnA, 1, 0, false), savedRec(iqnB, 2, 0, true)}, nil
	})
	mode := m.fs.Path(append(tpgPath(testTargetIQN, 1), "attrib", "prod_mode_write_protect")...)
	apply := func(perm os.FileMode) (changes []string, err error) {
		if err := os.Chmod(mode, perm); err != nil {
			t.Fatal(err)
		}
		rep, err := m.Apply(cfg)
		for _, c := range rep.Changes {
			if strings.Contains(c, "mappedlun/") {
				changes = append(changes, c)
			}
		}
		return changes, err
	}

	if got, err := apply(0o444); err == nil || len(got) != 0 {
		t.Errorf("a holder that can't be linked read-only: apply = %v, changes %q", err, got)
	}
	got, err := apply(0o644)
	want := []string{
		"created mappedlun/" + iqnB + "/lun_0 -> lun_1",
		"created mappedlun/" + iqnA + "/lun_0 -> lun_1",
		"mappedlun/" + iqnA + "/lun_0 write_protect=0",
		"mappedlun/" + iqnB + "/lun_0 write_protect=0",
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("apply = %v, changes %q, want %q", err, got, want)
	}
	stageEnabled(t, root, b)
	if got, err := apply(0o444); err != nil || len(got) != 0 {
		t.Errorf("a mapping in effect was touched: %v, %q", err, got)
	}
}

// TestAPTPLUnknownHolderIsNotPassedOver: what an interrupted pass left is not made
// again while the saved reservation can't be read. One that is served needs no file.
func TestAPTPLUnknownHolderIsNotPassedOver(t *testing.T) {
	b := testBackstore()
	for _, interrupted := range []bool{false, true} {
		root := t.TempDir()
		cfg := stageExport(t, root, b)
		stageServed(t, root, exportCfg(b, nil))
		m := New(configfs.New(root))
		if interrupted {
			stageUnproven(t, m.fs, b)
		}
		supply(m, func(Backstore) ([]string, error) { return nil, errors.New("unreadable") })
		rep, err := m.Apply(cfg)
		mapped := strings.Contains(strings.Join(rep.Changes, "\n"), "created mappedlun/")
		live, lerr := m.fs.Exists(b.objPath()...)
		if (err != nil) != interrupted || mapped == interrupted || live == interrupted || lerr != nil {
			t.Errorf("interrupted = %v: apply = %v, %q", interrupted, err, rep.Changes)
		}
	}
}

// TestBackstoreIsMadeAgainBeforeItsFirstExport: whatever left a backstore that
// nothing exports, saved records can only be loaded onto a new one, so if there are
// any it is created again before a host can have it. Nor does one take over
// another's serial, which is what the saved reservation goes by. Otherwise it is
// left in place: a shrink is refused, say, and not carried out by making it again.
func TestBackstoreIsMadeAgainBeforeItsFirstExport(t *testing.T) {
	b := testBackstore()
	const other = "fedcba9876543210"
	const removed, created = "removed backstore/fileio/vol_test", "created backstore/fileio/vol_test"
	const something, nothing, unreadable = "something", "nothing", "unreadable"
	for _, tc := range []struct {
		name             string
		serial           string // live
		exported, wanted bool
		saved            string
		held             bool
		refused          Kind
		changes          []string // to the backstore
	}{
		{"first export", b.WWN, false, true, something, true, 0, []string{removed}},
		{"first export, another serial", other, false, true, something, true, 0, []string{removed}},
		{"first export, no serial", "", false, true, something, true, 0, []string{removed}},
		{"first export, nothing saved", b.WWN, false, true, nothing, false, 0, nil},
		{"first export, nothing saved, another serial", other, false, true, nothing, false, 0, []string{removed, created}},
		{"first export, unreadable", b.WWN, false, true, unreadable, false, KindInvalidSpec, nil},
		{"not exported", b.WWN, false, false, something, false, 0, nil},
		{"not exported, another serial", other, false, false, something, true, 0, []string{removed}},
		{"exported", b.WWN, true, true, something, false, 0, nil},
		{"exported, another serial", other, true, true, something, false, KindIncompatible, nil},
		{"exported, no serial", "", true, true, something, false, KindIncompatible, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := stageExport(t, root, b)
			stageEnabled(t, root, b)
			m := New(configfs.New(root))
			serial := append(b.objPath(), "wwn", "vpd_unit_serial")
			if err := stageAttr(m.fs, "T10 VPD Unit Serial Number: "+tc.serial, serial...); err != nil {
				t.Fatal(err)
			}
			if tc.exported {
				if err := os.Symlink(m.fs.Path(b.objPath()...),
					m.fs.Path(append(lunPath(testTargetIQN, 1, 1), "link")...)); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.wanted {
				cfg.Targets = nil
			}
			supply(m, func(Backstore) ([]string, error) {
				switch tc.saved {
				case something:
					return []string{savedRec("iqn.1993-08.org.debian:01:gone", 1, 0, true)}, nil
				case unreadable:
					return nil, errors.New("unreadable")
				}
				return nil, nil
			})
			rep, err := m.Apply(cfg)
			if (err != nil) != (tc.refused != 0) || KindOf(err) != tc.refused {
				t.Fatalf("apply = %v, want refused %v", err, tc.refused)
			}
			if (len(rep.Held) == 1) != tc.held {
				t.Errorf("held %v, want %v", rep.Held, tc.held)
			}
			got := slices.DeleteFunc(slices.Clone(rep.Changes), func(c string) bool { return c != removed && c != created })
			if !slices.Equal(got, tc.changes) {
				t.Errorf("changes to the backstore = %q, want %q", got, tc.changes)
			}
			if tc.changes == nil {
				if got, err := m.fs.ReadAttr(serial...); err != nil || lastField(got, ':') != tc.serial {
					t.Errorf("serial %q, %v, want it left alone", got, err)
				}
			}
		})
	}

	root := t.TempDir()
	cfg := stageExport(t, root, b)
	stageEnabled(t, root, b)
	m := New(configfs.New(root))
	if err := stageAttr(m.fs, "512", append(b.objPath(), "attrib", "block_size")...); err != nil {
		t.Fatal(err)
	}
	cfg.Backstores[0].Size /= 2
	if _, err := m.Apply(cfg); KindOf(err) != KindIncompatible {
		t.Errorf("a shrink with nothing saved = %v, want it refused", err)
	}
}

// TestUnfinishedBackstoreGoesFirst: what an interrupted pass left is still exported,
// also when it has left the config, so no TPG setting may be written before it is
// gone. A delta can't make its other exports again, and leaves it to a whole pass.
func TestUnfinishedBackstoreGoesFirst(t *testing.T) {
	b, other := testBackstore(), testBackstore()
	other.Name, other.HBA, other.WWN = "vol_other", 1, "fedcba9876543210"
	successor := other
	successor.WWN = b.WWN
	for _, tc := range []struct {
		name    string
		desired Backstore
		pass    func(*Manager, Config) (Report, error)
		stale   bool
	}{
		{"Sync, not desired", other, (*Manager).Sync, false},
		{"Apply, not desired", other, (*Manager).Apply, false},
		{"Apply", b, (*Manager).Apply, false},
		{"Sync, its serial moved", successor, (*Manager).Sync, false},
		{"Apply, its serial moved", successor, (*Manager).Apply, false},
		{"ApplyDelta, its serial moved", successor, func(m *Manager, cfg Config) (Report, error) {
			return m.ApplyDelta(cfg, Delta{Add: Config{Backstores: cfg.Backstores}})
		}, true},
		{"ApplyDelta, not desired", other, func(m *Manager, cfg Config) (Report, error) {
			return m.ApplyDelta(cfg, Delta{})
		}, true},
		{"ApplyDelta, added", b, func(m *Manager, cfg Config) (Report, error) {
			return m.ApplyDelta(cfg, Delta{Add: Config{Backstores: cfg.Backstores}})
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stageExport(t, root, b)
			stageBackstoreDir(t, root, other)
			stageServed(t, root, exportCfg(b, map[string][]int{iqnA: {0}, iqnB: {0}}))
			m := New(configfs.New(root))
			stageUnproven(t, m.fs, b)
			if err := stageAttr(m.fs, "1", append(tpgPath(testTargetIQN, 1), "attrib", "authentication")...); err != nil {
				t.Fatal(err)
			}
			cfg := exportCfg(tc.desired, map[string][]int{iqnA: {0}, iqnB: {0}})
			tpg0(cfg).Attributes = map[string]string{"authentication": "0"}
			rep, err := tc.pass(m, cfg)
			if tc.stale {
				if !errors.Is(err, ErrStaleScope) || len(rep.Changes) != 0 {
					t.Errorf("pass = %v, %q, want ErrStaleScope", err, rep.Changes)
				}
				return
			}
			gone := slices.Index(rep.Changes, "removed backstore/fileio/"+b.Name)
			set := slices.Index(rep.Changes, tpgID(testTargetIQN, 1)+" attrib/authentication=0")
			if err != nil || gone < 0 || set < gone {
				t.Errorf("pass = %v, want the backstore removed before the attribute is set: %q", err, rep.Changes)
			}
		})
	}
}

// TestUnprovenReservationHoldsItsVolume: a volume is given to no host unless its
// saved reservation is back in force or is known to be over. The other volume
// of the same hosts is served throughout.
func TestUnprovenReservationHoldsItsVolume(t *testing.T) {
	const iqnC = "iqn.1993-08.org.debian:01:glitr-init-c"
	const weRO, weAR = prTypeWriteExclusiveRegOnly, 7
	b, other := testBackstore(), testBackstore()
	other.Name, other.HBA, other.WWN = "vol_other", 1, "fedcba9876543210"
	aHolds := []string{savedRec(iqnA, 1, 0, true), savedRec(iqnB, 2, 0, false)}
	cHeld := []string{savedRec(iqnC, 1, 0, true), savedRec(iqnA, 2, 0, false)}
	cHeldAlone := []string{savedRecType(iqnC, 1, 0, true, weAR), savedRecType(iqnC+"2", 2, 0, false, 0)}
	aAllReg := []string{savedRecType(iqnA, 1, 0, true, weAR), savedRecType(iqnB, 2, 0, false, 0)}
	for _, tc := range []struct {
		name     string
		recs     []string
		live     string // "" is no reservation
		liveType int
		bound    int    // registrations in force
		unread   string // attribute that cannot be read
		detached []string
		held     string // in the reason, or "" if served
		unknown  bool
	}{
		{"restored", aHolds, iqnA, weRO, 2, "", nil, "", false},
		{"nothing in force", aHolds, "", weRO, 1, "", nil, "nothing holds a reservation now", false},
		{"another holder", aHolds, iqnB, weRO, 1, "", nil, "now " + iqnB + " (", false},
		{"another type", aHolds, iqnA, 1, 1, "", nil, "Write Exclusive Access) holds one", false},
		{"another session", []string{strings.Replace(aHolds[0], "00023d000004", "00023d000009", 1)}, iqnA, weRO, 1, "", nil,
			"\"00023d000009\"", false},
		{"holder unreadable", aHolds, iqnA, weRO, 1, "res_holder", nil, "res_holder", true},
		{"type unreadable", aHolds, iqnA, weRO, 1, "res_pr_type", nil, "could not be read", true},
		{"a registration not bound", aHolds, iqnA, weRO, 1, "", nil, "0x00000001 after binding 2", false},
		{"only registrations, not bound", aHolds[1:], "", weRO, 0, "", nil, "0x00000000 after binding 1", false},
		{"count unreadable", aHolds, iqnA, weRO, 2, "res_pr_generation", nil, "res_pr_generation", true},
		{"holder not attached", cHeld, "", weRO, 1, "", nil, "no record of detaching", false},
		{"holder detached", cHeld, "", weRO, 1, "", []string{iqnC}, "", false},
		{"only another was detached", cHeld, "", weRO, 1, "", []string{iqnB}, "no record of detaching", false},
		{"every registrant detached", cHeldAlone, "", weRO, 1, "", []string{iqnC, iqnC + "2"}, "", false},
		{"one registrant unexplained", cHeldAlone, "", weRO, 1, "", []string{iqnC}, iqnC + "2 (", false},
		{"holder detached and back", aHolds, "", weRO, 1, "", []string{iqnA}, "", false},
		{"every registrant detached and back", aAllReg, "", weRO, 1, "", []string{iqnA, iqnB}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := exportCfg(b, map[string][]int{iqnA: {0}, iqnB: {0}})
			cfg.Backstores = append(cfg.Backstores, other)
			tpg := &cfg.Targets[0].TPGs[0]
			tpg.LUNs = append(tpg.LUNs, LUN{Index: 2, Backstore: other.Name})
			for i := range tpg.ACLs {
				tpg.ACLs[i].MappedLUNs = append(tpg.ACLs[i].MappedLUNs, MappedLUN{Index: 1, TPGLUN: 2})
			}
			stageBackstoreDir(t, root, b)
			stageBackstoreDir(t, root, other)
			stageTargets(t, root, cfg)
			stageReserved(t, root, b, tc.live, tc.liveType)
			stageBound(t, root, b, tc.bound)
			if tc.unread != "" {
				p := filepath.Join(append(append([]string{root}, b.objPath()...), "pr", tc.unread)...)
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			}
			m := New(configfs.New(root))
			supply(m, func(bs Backstore) ([]string, error) {
				return map[string][]string{b.Name: tc.recs}[bs.Name], nil
			})
			detach(m, b, tc.detached...)

			rep, err := m.Sync(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if (len(rep.Held) == 1) != (tc.held != "") {
				t.Fatalf("held %v, want %q", rep.Held, tc.held)
			}
			if tc.held != "" && (rep.Held[0].Name != b.Name || rep.Held[0].Unknown != tc.unknown ||
				!strings.Contains(rep.Held[0].Reason, tc.held)) {
				t.Errorf("held %+v, want unknown %v: %q", rep.Held[0], tc.unknown, tc.held)
			}
			changes := strings.Join(rep.Changes, "\n")
			if strings.Contains(changes, "held ") {
				t.Errorf("a hold is reported as a change: %s", changes)
			}
			// Read-only, until the registrations are counted and with the reservation back.
			counted := strings.Contains(tc.held, "after binding") || tc.unread == "res_pr_generation"
			for _, iqn := range []string{iqnA, iqnB} {
				_, err := os.Stat(filepath.Join(append([]string{root}, mappedLunPath(testTargetIQN, 1, iqn, 0)...)...))
				reached := strings.Contains(changes, "mappedlun/"+iqn+"/lun_0 write_protect=0") ||
					(iqn != iqnA && !counted && strings.Contains(changes, "created mappedlun/"+iqn+"/lun_0 "))
				if tc.held != "" && (err == nil || reached) {
					t.Errorf("%s was given the held volume, or still has it (%v): %s", iqn, err, changes)
				}
				if tc.held == "" && err != nil {
					t.Errorf("%s was not given the volume: %v", iqn, err)
				}
				if !strings.Contains(changes, "created mappedlun/"+iqn+"/lun_1 ") {
					t.Errorf("%s was not given the other volume: %s", iqn, changes)
				}
			}
			if live, err := m.fs.Exists(append(b.objPath(), "enable")...); err != nil || live != (tc.held == "") {
				t.Errorf("backstore live = %v, %v", live, err)
			}
		})
	}
}

// TestFailedPassReportsHeldVolumes: a caller must learn that a volume was held
// even if the pass then fails on something else.
func TestFailedPassReportsHeldVolumes(t *testing.T) {
	b := testBackstore()
	missing := testBackstore()
	missing.Name, missing.HBA, missing.Dev, missing.WWN = "vol_missing", 1, "/nonexistent", "fedcba9876543210"
	doomed := lunPath(testTargetIQN, 1, 9)
	apply := func(m *Manager, cfg Config) (Report, error) { return m.Apply(cfg) }
	delta := func(m *Manager, cfg Config) (Report, error) {
		return m.ApplyDelta(cfg, Delta{Add: cfg, Remove: RemoveSet{LUNs: []LUNRef{{IQN: testTargetIQN, Tag: 1, Index: 9}}}})
	}
	for _, tc := range []struct {
		name string
		pass func(*Manager, Config) (Report, error)
		bad  func(*Config)
	}{
		{"Apply, backstore", apply, func(c *Config) { c.Backstores = append(c.Backstores, missing) }},
		{"Apply, target", apply, func(c *Config) { tpg0(*c).Attributes = map[string]string{"authentication": "1"} }},
		{"ApplyDelta, backstore", delta, func(c *Config) { c.Backstores = append(c.Backstores, missing) }},
		{"ApplyDelta, target", delta, func(c *Config) { tpg0(*c).Attributes = map[string]string{"authentication": "1"} }},
		{"ApplyDelta, removal", delta, func(*Config) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := stageExport(t, root, b)
			fs := configfs.New(root)
			for _, dir := range [][]string{append(doomed, "child"), append(tpgPath(testTargetIQN, 1), "attrib", "authentication")} {
				if err := os.MkdirAll(fs.Path(dir...), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			tc.bad(&cfg)
			m := New(fs)
			supply(m, func(Backstore) ([]string, error) {
				return []string{savedRec("iqn.1993-08.org.debian:01:gone", 1, 0, true)}, nil
			})
			rep, err := tc.pass(m, cfg)
			if err == nil || len(rep.Held) != 1 || rep.Held[0].Name != b.Name {
				t.Errorf("held %+v, %v, want an error and %s held", rep.Held, err, b.Name)
			}
		})
	}
}

// TestInterruptedBringUpIsStartedAgain: a pass can stop while the mappings are
// still read-only. Only creating the backstore again shows what is restored.
func TestInterruptedBringUpIsStartedAgain(t *testing.T) {
	holds := []string{savedRec(iqnA, 1, 0, true)}
	for _, tc := range []struct {
		name     string
		unproven bool
		recs     []string
		live     string // holds the reservation
		open     bool   // enabled, so that any initiator can write
		held     bool
	}{
		{"nothing restored", true, holds, "", false, true},
		{"reserved by another", true, holds, iqnB, false, true},
		{"restored", true, holds, iqnA, false, false},
		{"any initiator let in", true, holds, iqnA, true, true},
		{"nothing saved any more", true, nil, "", true, false},
		{"finished", false, holds, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			b := testBackstore()
			cfg := stageExport(t, root, b)
			stageServed(t, root, exportCfg(b, map[string][]int{iqnA: {0}}))
			stageReserved(t, root, b, tc.live, prTypeWriteExclusiveRegOnly)
			m := New(configfs.New(root))
			if tc.unproven {
				stageUnproven(t, m.fs, b)
			}
			tpg := tpgPath(testTargetIQN, 1)
			if err := errors.Join(
				stageAttr(m.fs, "1", append(tpg, "attrib", "generate_node_acls")...),
				stageAttr(m.fs, "0", append(tpg, "attrib", "demo_mode_write_protect")...),
				stageAttr(m.fs, map[bool]string{true: "1", false: "0"}[tc.open], append(tpg, "enable")...),
				stageAttr(m.fs, "1", append(mappedLunPath(testTargetIQN, 1, iqnA, 0), "write_protect")...),
			); err != nil {
				t.Fatal(err)
			}
			supply(m, func(Backstore) ([]string, error) { return tc.recs, nil })
			rep, err := m.Sync(cfg)
			if again := slices.Contains(rep.Changes, "removed backstore/fileio/"+b.Name); err != nil || again != tc.unproven {
				t.Errorf("brought up again = %v, %v, want %v: %q", again, err, tc.unproven, rep.Changes)
			}
			if (len(rep.Held) == 1) != tc.held {
				t.Errorf("held %v, want %v", rep.Held, tc.held)
			}
		})
	}
}

// TestBackstoreIsUnprovenUntilEveryRecordIsBound: a record left dormant would bind
// with its mapping, over a reservation changed since. So until every record is bound
// no host may write, or change the reservation, and no pass may carry on from there.
func TestBackstoreIsUnprovenUntilEveryRecordIsBound(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)
	stageReserved(t, root, b, iqnA, prTypeWriteExclusiveRegOnly)
	stageBound(t, root, b, 2)
	m := New(configfs.New(root))
	supply(m, func(Backstore) ([]string, error) {
		return []string{savedRec(iqnA, 1, 0, true), savedRec(iqnB, 2, 0, false)}, nil
	})
	broken := m.fs.Path(append(mappedLunPath(testTargetIQN, 1, iqnB, 0), "write_protect")...)
	if err := errors.Join(os.Remove(broken), os.Mkdir(broken, 0o755)); err != nil {
		t.Fatal(err)
	}

	if rep, err := m.Apply(cfg); err == nil {
		t.Fatalf("a registration's mapping could not be made, and apply passed: %q", rep.Changes)
	}
	wp, err := m.fs.ReadAttr(append(mappedLunPath(testTargetIQN, 1, iqnA, 0), "write_protect")...)
	if err != nil || wp != "1" {
		t.Errorf("with a record dormant the holder's mapping has write_protect %q, %v", wp, err)
	}
	if _, err := m.ApplyDelta(cfg, Delta{}); !errors.Is(err, ErrStaleScope) {
		t.Errorf("a delta on it = %v, want ErrStaleScope", err)
	}

	if err := errors.Join(os.Remove(broken), os.WriteFile(broken, []byte("0\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	rep, err := m.Apply(cfg)
	if err != nil || !slices.Contains(rep.Changes, "removed backstore/fileio/"+b.Name) {
		t.Errorf("it was not brought up again: %v, %q", err, rep.Changes)
	}
	if rep, err := m.ApplyDelta(cfg, Delta{}); err != nil || len(rep.Changes) != 0 {
		t.Errorf("a delta on what a finished pass left = %v, %q", err, rep.Changes)
	}
}

// TestBackstoreOfTheSameNameIsAnother: a name is unique only within an HBA, so
// one served from another HBA neither shows that ours is served nor goes with it.
func TestBackstoreOfTheSameNameIsAnother(t *testing.T) {
	root := t.TempDir()
	b, other := testBackstore(), testBackstore()
	other.HBA, other.WWN = 9, "fedcba9876543210"
	cfg := stageExport(t, root, b)
	stageServed(t, root, exportCfg(b, nil))
	theirs := exportCfg(other, map[string][]int{iqnB: {0}})
	theirs.Targets[0].IQN += ":other"
	stageBackstoreDir(t, root, other)
	stageTargets(t, root, theirs)
	stageServed(t, root, theirs)
	stageReserved(t, root, b, "", prTypeWriteExclusiveRegOnly)
	m := New(configfs.New(root))
	stageUnproven(t, m.fs, b)
	supply(m, func(Backstore) ([]string, error) { return []string{savedRec(iqnA, 1, 0, true)}, nil })
	rep, err := m.Apply(cfg)
	if err != nil || len(rep.Held) != 1 {
		t.Errorf("held %v, %v, want our volume held: %q", rep.Held, err, rep.Changes)
	}
	_, target, err := m.fs.FindSymlink(mappedLunPath(theirs.Targets[0].IQN, 1, iqnB, 0)...)
	if err != nil || target == "" {
		t.Errorf("the other volume's mapping leads to %q, %v, want it left alone", target, err)
	}
}

// stageUnproven makes b look as a pass left it that stopped before every saved
// record was bound.
func stageUnproven(t *testing.T, fs *configfs.FS, b Backstore) {
	t.Helper()
	if err := stageAttr(fs, unprovenMark, append(b.objPath(), "alias")...); err != nil {
		t.Fatal(err)
	}
}

// stageEnabled makes b look as an earlier pass left it.
func stageEnabled(t *testing.T, root string, b Backstore) {
	t.Helper()
	fs := configfs.New(root)
	for attr, v := range map[string]string{
		"enable":    "1",
		"udev_path": b.Dev,
		"info":      "TCM FILEIO ID: 0  File: " + b.Dev + "  Size: 1048576  Mode: O_DSYNC",
	} {
		if err := stageAttr(fs, v, append(b.objPath(), attr)...); err != nil {
			t.Fatal(err)
		}
	}
}

// The fixtures below are shaped on real kernel output captured from a live
// AL3 target, because both formats are things this package only ever reads
// and an invented shape would test the parser against itself:
//
//	res_pr_registered_i_pts:
//	  SPC-3 PR Registrations:
//	  iSCSI Node: <iqn>,i,0x00023d000004 Key: 0x000000000000aaaa PRgen: 0x00000000
//	res_holder:
//	  SPC-3 Reservation: iSCSI Initiator: <iqn>,i,0x00023d000004
//
// and one saved record, as db_root/pr/aptpl_<wwn> renders it (note sa_res_key
// is DECIMAL there and hex in the live view -- 43690 == 0xaaaa).
const (
	iqnA = "iqn.1993-08.org.debian:01:glitr-init-a"
	iqnB = "iqn.1993-08.org.debian:01:glitr-init-b"
)

// savedRec builds one comma-joined saved record.
func savedRec(initiator string, key uint64, mappedLUN int, holder bool) string {
	return savedRecType(initiator, key, mappedLUN, holder, 0x05)
}

// savedRecType builds one with a type. The kernel writes res_type and res_scope
// for the holder only (core_scsi3_update_aptpl_buf in linux v6.6
// drivers/target/target_core_pr.c). Type 5 is Write Exclusive, Registrants
// Only, the one fence_scsi uses.
func savedRecType(initiator string, key uint64, mappedLUN int, holder bool, resType int) string {
	tail := "res_holder=0"
	if holder {
		tail = fmt.Sprintf("res_holder=1,res_type=%02x,res_scope=00", resType)
	}
	return fmt.Sprintf("initiator_fabric=iSCSI,initiator_node=%s,initiator_sid=00023d000004,"+
		"sa_res_key=%d,%s,res_all_tg_pt=0,mapped_lun=%d,target_fabric=iSCSI,"+
		"target_node=%s,tpgt=1,port_rtpi=1,target_lun=1",
		initiator, key, tail, mappedLUN, testTargetIQN)
}

const testTargetIQN = "iqn.2026-01.dev.glitr:appliance"

// liveRegs renders the kernel's live registration view.
func liveRegs(pairs ...any) string {
	out := "SPC-3 PR Registrations:"
	if len(pairs) == 0 {
		return out + "\nNone"
	}
	for i := 0; i < len(pairs); i += 2 {
		out += fmt.Sprintf("\niSCSI Node: %s,i,0x00023d000004 Key: 0x%016x PRgen: 0x00000000",
			pairs[i].(string), pairs[i+1].(uint64))
	}
	return out
}

func liveHolder(iqn string) string {
	if iqn == "" {
		return "No SPC-3 Reservation holder"
	}
	return "SPC-3 Reservation: iSCSI Initiator: " + iqn + ",i,0x00023d000004"
}

// exportCfg builds a config exporting b to each (initiator, mappedLUN) pair.
func exportCfg(b Backstore, mapped map[string][]int) Config {
	var acls []ACL
	for iqn, luns := range mapped {
		var mls []MappedLUN
		for _, l := range luns {
			mls = append(mls, MappedLUN{Index: l, TPGLUN: 1})
		}
		acls = append(acls, ACL{InitiatorIQN: iqn, MappedLUNs: mls})
	}
	slices.SortFunc(acls, func(a, b ACL) int { return strings.Compare(a.InitiatorIQN, b.InitiatorIQN) })
	return Config{
		Backstores: []Backstore{b},
		Targets: []Target{{IQN: testTargetIQN, TPGs: []TPG{{
			// No Portals: an empty list means touch-nothing, and a tmpdir
			// has no pre-created np/ directory for the kernel's makable
			// group. Portals are irrelevant to what is under test.
			Tag: 1, Enable: true,
			LUNs: []LUN{{Index: 1, Backstore: b.Name}},
			ACLs: acls,
		}}}},
	}
}

// stageTargets creates what configfs materialises automatically but a
// tmpdir does not: the TPG sub-groups, and the attribute FILES the kernel
// creates inside each makable object directory. Mkdir does not create them
// as parents, so without this ensureLUN and ensureMappedLUN fail ENOENT.
func stageTargets(t *testing.T, root string, cfg Config) {
	t.Helper()
	mkdir := func(parts ...string) {
		if err := os.MkdirAll(filepath.Join(append([]string{root}, parts...)...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	touch := func(parts ...string) {
		if err := os.WriteFile(filepath.Join(append([]string{root}, parts...)...), []byte("0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tg := range cfg.Targets {
		for _, g := range tg.TPGs {
			tpg := []string{"iscsi", tg.IQN, "tpgt_" + strconv.Itoa(g.Tag)}
			for _, sub := range []string{"lun", "acls", "np", "param", "attrib"} {
				mkdir(append(tpg, sub)...)
			}
			touch(append(tpg, "enable")...)
			touch(append(tpg, "attrib", "prod_mode_write_protect")...)
			for _, l := range g.LUNs {
				mkdir(append(tpg, "lun", "lun_"+strconv.Itoa(l.Index))...)
			}
			for _, acl := range g.ACLs {
				mkdir(append(tpg, "acls", acl.InitiatorIQN)...)
				for _, ml := range acl.MappedLUNs {
					d := append(tpg, "acls", acl.InitiatorIQN, "lun_"+strconv.Itoa(ml.Index))
					mkdir(d...)
					touch(append(d, "write_protect")...)
				}
			}
		}
	}
}

// aptplHarness verifies cfg against a staged tree whose live PR views are
// exactly the strings given, as for a volume already being served.
func aptplHarness(t *testing.T, cfg Config, b Backstore, registered, holder string, recs []string) []string {
	t.Helper()
	return stageLivePR(t, cfg, b, registered, holder, recs).VerifyAPTPL(cfg)
}

// stageLivePR stages cfg's tree, b's live PR views and its saved records.
func stageLivePR(t *testing.T, cfg Config, b Backstore, registered, holder string, recs []string) *Manager {
	t.Helper()
	root := t.TempDir()
	for _, bs := range cfg.Backstores {
		stageBackstoreDir(t, root, bs)
	}
	stageTargets(t, root, cfg)
	fs := configfs.New(root)
	if err := stageAttr(fs, registered, append(b.objPath(), "pr", "res_pr_registered_i_pts")...); err != nil {
		t.Fatal(err)
	}
	if err := stageAttr(fs, holder, append(b.objPath(), "pr", "res_holder")...); err != nil {
		t.Fatal(err)
	}
	if err := stageAttr(fs, "SPC-3 Reservation Type: "+prTypes[prTypeWriteExclusiveRegOnly],
		append(b.objPath(), "pr", "res_pr_type")...); err != nil {
		t.Fatal(err)
	}
	stageHolderPort(t, fs, b, testTargetIQN, 1)
	m := New(fs)
	// Only b's, so that a report on another shows.
	supply(m, func(bs Backstore) ([]string, error) {
		if bs.Name == b.Name {
			return recs, nil
		}
		return nil, nil
	})
	return m
}

// TestAPTPLUnboundIsReported: what the kernel loaded can't be read back, so only
// the live state shows a saved registration that did not bind.
func TestAPTPLUnboundIsReported(t *testing.T) {
	b := testBackstore()
	recs := []string{
		savedRec(iqnA, 0xaaaa, 62, false),
		savedRec(iqnB, 0xbbbb, 62, true),
	}
	cfg := exportCfg(b, map[string][]int{iqnA: {62}, iqnB: {62}})

	// Both bound: nothing to report.
	got := aptplHarness(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa), iqnB, uint64(0xbbbb)), liveHolder(iqnB), recs)
	if len(got) != 0 {
		t.Errorf("all registrations bound, want no report, got %q", got)
	}

	// B is still exported but its registration is gone -- and B is the
	// reservation holder, so this must produce both complaints.
	got = aptplHarness(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(""), recs)
	if len(got) != 2 {
		t.Fatalf("exported-but-dormant holder, want 2 reports, got %q", got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{iqnB, "is NOT live", "RESERVATION HOLDER", "NOT in effect"} {
		if !strings.Contains(joined, want) {
			t.Errorf("reports %q should mention %q", got, want)
		}
	}

	// None bound at all.
	got = aptplHarness(t, cfg, b, liveRegs(), liveHolder(""), recs)
	if len(got) != 3 {
		t.Errorf("no registrations bound, want 3 reports (two registrations + holder), got %q", got)
	}
}

// TestAPTPLDetachedHostIsNotReported: a detach ends a registration, and the kernel
// leaves it in the file.
func TestAPTPLDetachedHostIsNotReported(t *testing.T) {
	b := testBackstore()
	recs := []string{
		savedRec(iqnA, 0xaaaa, 62, false),
		savedRec(iqnB, 0xbbbb, 62, false),
	}
	// B is gone from the desired config entirely.
	cfg := exportCfg(b, map[string][]int{iqnA: {62}})
	if got := aptplHarness(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(""), recs); len(got) != 0 {
		t.Errorf("detaching a host must not report anything, got %q", got)
	}

	// The subtler shape: B stays attached to OTHER volumes, so its ACL
	// survives and only the mapped LUN for this volume is gone. An
	// ACL-level test would still fire here, which is why the check is on
	// the mapped LUN.
	cfg = exportCfg(b, map[string][]int{iqnA: {62}, iqnB: {99}})
	if got := aptplHarness(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(""), recs); len(got) != 0 {
		t.Errorf("host detached from THIS volume only must not report, got %q", got)
	}
}

// TestAPTPLLUNIndexReuseAcrossVolumesIsNotReported: the mapped LUN of a saved
// registration can be another volume's by now.
func TestAPTPLLUNIndexReuseAcrossVolumesIsNotReported(t *testing.T) {
	b := testBackstore() // the volume under verification: TPG LUN 1
	recs := []string{
		savedRec(iqnA, 0xaaaa, 62, false),
		savedRec(iqnB, 0xbbbb, 62, false),
	}
	// A keeps 62 -> TPG LUN 1 (this backstore). B was detached from it and
	// re-used index 62 for a DIFFERENT volume at TPG LUN 2.
	other := Backstore{Type: FileIO, HBA: 1, Name: "vol_other", Dev: testDev, Size: 1 << 20, WWN: "fedcba9876543210"}
	cfg := Config{
		Backstores: []Backstore{b, other},
		Targets: []Target{{IQN: testTargetIQN, TPGs: []TPG{{
			Tag: 1, Enable: true,
			LUNs: []LUN{
				{Index: 1, Backstore: b.Name},
				{Index: 2, Backstore: other.Name},
			},
			ACLs: []ACL{
				{InitiatorIQN: iqnA, MappedLUNs: []MappedLUN{{Index: 62, TPGLUN: 1}}},
				{InitiatorIQN: iqnB, MappedLUNs: []MappedLUN{{Index: 62, TPGLUN: 2}}},
			},
		}}}},
	}
	got := aptplHarness(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(""), recs)
	if len(got) != 0 {
		t.Errorf("a mapped LUN index reused for another volume must not be treated "+
			"as still exporting this one, got %q", got)
	}
}

// TestAPTPLRepointedMappedLUNIsNotReported: the same, with the volume gone from
// the target.
func TestAPTPLRepointedMappedLUNIsNotReported(t *testing.T) {
	b := testBackstore()
	recs := []string{savedRec(iqnA, 0xaaaa, 62, true)}
	other := Backstore{Type: FileIO, HBA: 1, Name: "vol_other", Dev: testDev, Size: 1 << 20, WWN: "fedcba9876543210"}
	cfg := Config{
		Backstores: []Backstore{b, other},
		Targets: []Target{{IQN: testTargetIQN, TPGs: []TPG{{
			Tag: 1, Enable: true,
			LUNs: []LUN{
				{Index: 1, Backstore: b.Name},
				{Index: 7, Backstore: other.Name},
			},
			// saved record says target_lun=1; the live mapping now points at 7
			ACLs: []ACL{{InitiatorIQN: iqnA, MappedLUNs: []MappedLUN{{Index: 62, TPGLUN: 7}}}},
		}}}},
	}
	got := aptplHarness(t, cfg, b, liveRegs(), liveHolder(""), recs)
	if len(got) != 0 {
		t.Errorf("a re-pointed mapped LUN must not be treated as still exporting "+
			"the old backstore, got %q", got)
	}
}

// TestAPTPLLapsedHolderUnfencesSurvivors: a registration is for its initiator, but
// a reservation keeps others out. So its loss is reported although the holder was
// detached, as long as others are mapped.
func TestAPTPLLapsedHolderUnfencesSurvivors(t *testing.T) {
	b := testBackstore()
	// B held the reservation; A was merely registered.
	recs := []string{
		savedRec(iqnA, 0xaaaa, 62, false),
		savedRec(iqnB, 0xbbbb, 62, true),
	}

	// B detached; A still exported. A's registration is live, so the ONLY
	// thing to report is that B's reservation no longer fences A.
	cfg := exportCfg(b, map[string][]int{iqnA: {62}})
	got := aptplHarness(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(""), recs)
	if len(got) != 1 {
		t.Fatalf("detaching the reservation holder while others stay exported must be "+
			"reported exactly once, got %q", got)
	}
	for _, want := range []string{iqnB, "not mapped any more", "there is no reservation",
		"doesn't keep out initiators that are not registered"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("report %q should mention %q", got[0], want)
		}
	}

	// Nothing exported at all: nobody can reach the device, so there is
	// nothing to warn about and this must stay silent.
	if got := aptplHarness(t, exportCfg(b, map[string][]int{}), b,
		liveRegs(), liveHolder(""), recs); len(got) != 0 {
		t.Errorf("with no exports left there is nobody to un-fence, got %q", got)
	}

	// A surviving initiator re-reserved, so the kernel rewrote the saved file
	// and A is now the holder. Self-cleared.
	cleared := []string{savedRec(iqnA, 0xaaaa, 62, true)}
	if got := aptplHarness(t, cfg, b,
		liveRegs(iqnA, uint64(0xaaaa)), liveHolder(iqnA), cleared); len(got) != 0 {
		t.Errorf("a survivor re-reserving must clear the warning, got %q", got)
	}
}

// TestAPTPLDetachIsFinal: mapping an initiator again does not bring back the
// registration that its detach ended.
func TestAPTPLDetachIsFinal(t *testing.T) {
	b := testBackstore()
	recs := []string{savedRec(iqnA, 0xaaaa, 62, false), savedRec(iqnB, 0xbbbb, 62, true)}
	for _, tc := range []struct {
		name   string
		mapped map[string][]int
		want   int
	}{
		{"others are mapped", map[string][]int{iqnA: {62}, iqnB: {62}}, 1},
		{"alone", map[string][]int{iqnB: {62}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := exportCfg(b, tc.mapped)
			m := stageLivePR(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(""), recs)
			detach(m, b, iqnB)
			got := m.VerifyAPTPL(cfg)
			if len(got) != tc.want || tc.want == 1 &&
				(!strings.Contains(got[0], "was detached") || !strings.Contains(got[0], "there is no reservation")) {
				t.Errorf("want %d report(s) that the holder's detach ended its reservation, got %q", tc.want, got)
			}
		})
	}
}

// TestAPTPLLapsedHolderWithUnregisteredSurvivor: an initiator without a saved
// registration, as PREEMPT leaves it, is among those kept out.
func TestAPTPLLapsedHolderWithUnregisteredSurvivor(t *testing.T) {
	b := testBackstore()
	// Only the holder has a saved record; B was preempted and never re-registered.
	recs := []string{savedRec(iqnA, 0xaaaa, 62, true)}
	// A (the holder) is detached; B remains exported with no saved record.
	cfg := exportCfg(b, map[string][]int{iqnB: {62}})

	got := aptplHarness(t, cfg, b, liveRegs(), liveHolder(""), recs)
	if len(got) != 1 {
		t.Fatalf("a lapsed holder leaving an UNREGISTERED survivor exported must be "+
			"reported, got %q", got)
	}
}

// TestAPTPLLapsedHolderSilentWhenReservationTransferred: when the holder's mapping
// goes, the kernel passes an All Registrants reservation on, and doesn't save that
// (linux v6.6 drivers/target/target_core_pr.c, __core_scsi3_complete_pro_release).
func TestAPTPLLapsedHolderSilentWhenReservationTransferred(t *testing.T) {
	b := testBackstore()
	// A held an ALL_REGISTRANTS reservation (type 7) and is now detached.
	recs := []string{
		savedRecType(iqnA, 0xaaaa, 62, true, 0x07),
		savedRec(iqnB, 0xbbbb, 62, false),
	}
	cfg := exportCfg(b, map[string][]int{iqnB: {62}})

	for _, tc := range []struct {
		name, holder, live string
		want               string // "" for no report
	}{
		{"promoted by the kernel", liveHolder(iqnB), "Write Exclusive Access, All Registrants", ""},
		{"another reservation", liveHolder(iqnB), "Write Exclusive Access", "another reservation"},
		{"SPC-2", "SPC-2 Reservation: iSCSI Initiator: " + iqnB, "", "another reservation"},
		{"type unreadable", liveHolder(iqnB), "", "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := stageLivePR(t, cfg, b, liveRegs(iqnB, uint64(0xbbbb)), tc.holder, recs)
			if err := stageAttr(m.fs, "SPC-3 Reservation Type: "+tc.live,
				append(b.objPath(), "pr", "res_pr_type")...); err != nil {
				t.Fatal(err)
			}
			got := m.VerifyAPTPL(cfg)
			if tc.want == "" && len(got) == 0 {
				return
			}
			if tc.want == "" || len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Errorf("want a report saying %q, got %q", tc.want, got)
			}
		})
	}
}

// TestAPTPLUnsavedRegistrationIsReported: where registrants may write, one that
// is live but not saved got in some other way than the saved state says.
func TestAPTPLUnsavedRegistrationIsReported(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {62}, iqnB: {62}})
	regs := liveRegs(iqnA, uint64(0xaaaa), iqnB, uint64(0xbbbb))
	notWhole := liveRegs(iqnA, uint64(0xaaaa)) + "\ncut o"
	detached := savedRec(iqnB, 0xbbbb, 63, false) // a mapping cfg does not have
	const ended = "saved for a mapping that has ended"
	const live = iqnB + " (session id \"00023d000004\") is registered with key 0xbbbb, which is "
	const unsaved, cantTell = live + "NOT in the saved state", "UNKNOWN"
	for _, tc := range []struct {
		name string
		typ  int
		regs string
		recs []string
		want string
	}{
		{"registrants only", 0x05, regs, nil, unsaved},
		{ended, 0x05, regs, []string{detached}, live + "saved as one that has ended"},
		{"all registrants", 0x08, regs, nil, unsaved},
		{"holder only", 0x01, regs, nil, ""},
		{"saved for a mapping that is gone", 0x05, regs, []string{detached}, ""},
		{"saved with another key", 0x05, regs, []string{savedRec(iqnB, 0xcccc, 63, false)}, unsaved},
		{"registrants only, list not whole", 0x05, notWhole, nil, cantTell},
		{"all registrants, list not whole", 0x08, notWhole, nil, cantTell},
		{"holder only, list not whole", 0x01, notWhole, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := stageLivePR(t, cfg, b, tc.regs, liveHolder(iqnA),
				append(tc.recs, savedRecType(iqnA, 0xaaaa, 62, true, tc.typ)))
			if tc.name == ended {
				detach(m, b, iqnB)
			}
			if err := stageAttr(m.fs, "SPC-3 Reservation Type: "+prTypes[tc.typ],
				append(b.objPath(), "pr", "res_pr_type")...); err != nil {
				t.Fatal(err)
			}
			got := m.VerifyAPTPL(cfg)
			if tc.want == "" && len(got) == 0 {
				return
			}
			if tc.want == "" || len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Errorf("want a report saying %q, got %q", tc.want, got)
			}
		})
	}
}

// TestAPTPLHolderPortIsCompared: a registration is good for one target port, so
// the same initiator holding through another is a different holder.
func TestAPTPLHolderPortIsCompared(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {62}})
	m := stageLivePR(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(iqnA),
		[]string{savedRec(iqnA, 0xaaaa, 62, true)})
	verify := func(name, want string) {
		t.Helper()
		if got := m.VerifyAPTPL(cfg); len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("%s: want a report saying %q, got %q", name, want, got)
		}
	}
	stageHolderPort(t, m.fs, b, testTargetIQN, 2)
	verify("another portal group", "NOT in effect")
	stageHolderPort(t, m.fs, b, testTargetIQN+"-2", 1)
	verify("another target", "NOT in effect")
	if err := stageAttr(m.fs, "something else", append(b.objPath(), "pr", "res_pr_holder_tg_port")...); err != nil {
		t.Fatal(err)
	}
	verify("unreadable", "UNKNOWN")
}

// TestAPTPLLapsedHolderWordsTheRightPopulation: a Registrants Only reservation
// never kept out a registered initiator.
func TestAPTPLLapsedHolderWordsTheRightPopulation(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnB: {62}})

	// Type 5, Write Exclusive - Registrants Only.
	got := aptplHarness(t, cfg, b, liveRegs(), liveHolder(""),
		[]string{savedRecType(iqnA, 0xaaaa, 62, true, 0x05)})
	if len(got) != 1 || !strings.Contains(got[0], "not registered") {
		t.Errorf("registrants-only excludes NON-registrants; report should say so: %q", got)
	}

	// Type 1, plain Write Exclusive: everyone else really was excluded.
	got = aptplHarness(t, cfg, b, liveRegs(), liveHolder(""),
		[]string{savedRecType(iqnA, 0xaaaa, 62, true, 0x01)})
	if len(got) != 1 || !strings.Contains(got[0], "initiators other than the holder") {
		t.Errorf("plain Write Exclusive excludes everyone else; report should say so: %q", got)
	}
}

// TestAPTPLCountCannotSeeIdentity: as many live registrations as saved ones can
// still be other ones.
func TestAPTPLCountCannotSeeIdentity(t *testing.T) {
	b := testBackstore()
	recs := []string{
		savedRec(iqnA, 0xaaaa, 62, false),
		savedRec(iqnB, 0xbbbb, 62, true),
	}
	cfg := exportCfg(b, map[string][]int{iqnA: {62}, iqnB: {62}})

	// Two live registrations, two saved records -- but B holds the wrong
	// key, so B's saved registration (and its reservation) is not in effect.
	got := aptplHarness(t, cfg, b,
		liveRegs(iqnA, uint64(0xaaaa), iqnB, uint64(0xcccc)), liveHolder(iqnA), recs)
	if len(got) != 2 {
		t.Fatalf("count matches but identities do not, want 2 reports, got %q", got)
	}
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "0xbbbb") {
		t.Errorf("report should name the missing key, got %q", got)
	}
	if !strings.Contains(joined, "RESERVATION HOLDER") {
		t.Errorf("a dormant saved holder must be reported on its own terms, got %q", got)
	}

	// Holder held by the right initiator: only the key mismatch remains.
	got = aptplHarness(t, cfg, b,
		liveRegs(iqnA, uint64(0xaaaa), iqnB, uint64(0xcccc)), liveHolder(iqnB), recs)
	if len(got) != 1 || strings.Contains(got[0], "RESERVATION HOLDER") {
		t.Errorf("holder is live, want only the registration report, got %q", got)
	}
}

// TestAPTPLUnreadableInputIsReported: what can't be parsed is neither in effect nor
// missing.
func TestAPTPLUnreadableInputIsReported(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {62}})

	// Verified without an apply: creating the backstore would refuse this record,
	// so this is a file damaged after that.
	got := stageLivePR(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(""),
		[]string{"initiator_node=" + iqnA + ",sa_res_key=notanumber,mapped_lun=62,target_node=x,tpgt=1"}).
		VerifyAPTPL(cfg)
	if len(got) != 1 || !strings.Contains(got[0], "initiator_fabric") {
		t.Errorf("an unparsable saved record must be reported, got %q", got)
	}

	// Each record is fine, but creating the backstore again would refuse both.
	got = stageLivePR(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(iqnA),
		[]string{savedRec(iqnA, 0xaaaa, 62, true), savedRec(iqnB, 0xbbbb, 62, true)}).VerifyAPTPL(cfg)
	if len(got) != 1 || !strings.Contains(got[0], "second reservation holder") {
		t.Errorf("a second saved holder must be reported, got %q", got)
	}

	got = aptplHarness(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), "something else",
		[]string{savedRec(iqnA, 0xaaaa, 62, true)})
	if len(got) != 1 || !strings.Contains(got[0], "UNKNOWN") {
		t.Errorf("a holder that cannot be interpreted must be reported as unknown, got %q", got)
	}
}

// TestAPTPLVerifiesWhichReservation: a live reservation counts as the saved one
// only if its type and the session identifier stored with it are the same.
func TestAPTPLVerifiesWhichReservation(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {62}, iqnB: {62}})
	regs := liveRegs(iqnA, uint64(0xaaaa), iqnB, uint64(0xbbbb))
	const spc2 = "SPC-2 Reservation: iSCSI Initiator: "
	for _, tc := range []struct {
		name         string
		saved        int
		holder, live string
		want         string // "" for no report
	}{
		{"same", 0x01, liveHolder(iqnA), "Write Exclusive Access", ""},
		{"weaker type", 0x01, liveHolder(iqnA), "Write Exclusive Access, Registrants Only", "NOT in effect"},
		{"another path", 0x01, strings.Replace(liveHolder(iqnA), "000004", "000005", 1), "Write Exclusive Access", "NOT in effect"},
		{"SPC-2", 0x01, spc2 + iqnA, "", "NOT in effect"},
		{"type unreadable", 0x01, liveHolder(iqnA), "", "UNKNOWN"},
		{"all registrants, passed on", 0x07, liveHolder(iqnB), "Write Exclusive Access, All Registrants", ""},
		{"all registrants, passed to one not saved", 0x07, liveHolder(iqnA + "-2"), "Write Exclusive Access, All Registrants", "NOT in effect"},
		{"all registrants, other type", 0x08, liveHolder(iqnA), "Write Exclusive Access, All Registrants", "NOT in effect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := stageLivePR(t, cfg, b, regs, tc.holder, []string{
				savedRecType(iqnA, 0xaaaa, 62, true, tc.saved),
				savedRec(iqnB, 0xbbbb, 62, false),
			})
			if err := stageAttr(m.fs, "SPC-3 Reservation Type: "+tc.live,
				append(b.objPath(), "pr", "res_pr_type")...); err != nil {
				t.Fatal(err)
			}
			got := m.VerifyAPTPL(cfg)
			if tc.want == "" && len(got) == 0 {
				return
			}
			if tc.want == "" || len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Errorf("want a report saying %q, got %q", tc.want, got)
			}
		})
	}
}

// TestAPTPLUnsavedReservationIsReported: the kernel answers GOOD to a RESERVE
// that it could not save, so only a comparison shows it.
func TestAPTPLUnsavedReservationIsReported(t *testing.T) {
	b := testBackstore()
	onlyB := map[string][]int{iqnB: {62}}
	plain := savedRec(iqnA, 0xaaaa, 62, false)
	saved := savedRec(iqnA, 0xaaaa, 62, true)
	allRegs := []string{savedRecType(iqnA, 0xaaaa, 62, true, 0x07), savedRec(iqnB, 0xaaaa, 62, false)}
	const wero, wear = "Write Exclusive Access, Registrants Only", "Write Exclusive Access, All Registrants"
	const notSaved, notRestored = "NOT in the saved state", "is saved, but would not be restored with this configuration"
	for _, tc := range []struct {
		name         string
		exported     map[string][]int
		recs         []string
		holder, live string // the live holder's IQN and type
		aptpl        string
		want         string
	}{
		{"no file", onlyB, nil, iqnB, wero, "Activated", notSaved},
		{"registrations only", map[string][]int{iqnA: {62}}, []string{plain}, iqnA, wero, "Activated", notSaved},
		{"previous holder detached", onlyB, []string{saved}, iqnB, wero, "Activated", notSaved},
		{"saved", map[string][]int{iqnA: {62}}, []string{saved}, iqnA, wero, "Activated", ""},
		{"saved, not mapped", onlyB, []string{saved}, iqnA, wero, "Activated", notRestored},
		{"all registrants, saved, not mapped", map[string][]int{}, allRegs, iqnB, wear, "Activated", notRestored},
		{"all registrants, holder detached", onlyB, allRegs[:1], iqnB, wear, "Activated", notSaved},
		{"all registrants, passed on", onlyB, allRegs, iqnB, wear, "Activated", ""},
		{"made without APTPL", onlyB, nil, iqnB, wero, "Disabled", ""},
		{"no reservation", onlyB, nil, "", "", "Activated", ""},
		{"type unreadable", onlyB, nil, iqnB, "", "Activated", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := exportCfg(b, tc.exported)
			regs := liveRegs()
			if tc.holder != "" {
				regs = liveRegs(tc.holder, uint64(0xaaaa))
			}
			m := stageLivePR(t, cfg, b, regs, liveHolder(tc.holder), tc.recs)
			for attr, v := range map[string]string{
				"res_pr_type":      "SPC-3 Reservation Type: " + tc.live,
				"res_aptpl_active": "APTPL Bit Status: " + tc.aptpl,
			} {
				if err := stageAttr(m.fs, v, append(b.objPath(), "pr", attr)...); err != nil {
					t.Fatal(err)
				}
			}
			got := m.VerifyAPTPL(cfg)
			if tc.want == "" && len(got) == 0 {
				return
			}
			if tc.want == "" || len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Errorf("want a report saying %q, got %q", tc.want, got)
			}
		})
	}
}

// TestAPTPLChangeDuringVerifyIsNotReported: the file is read before the live
// state, so a RESERVE between the two looks unsaved until the file is read again.
func TestAPTPLChangeDuringVerifyIsNotReported(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {62}})
	m := stageLivePR(t, cfg, b, liveRegs(iqnA, uint64(0xaaaa)), liveHolder(iqnA), nil)
	if err := stageAttr(m.fs, "APTPL Bit Status: Activated",
		append(b.objPath(), "pr", "res_aptpl_active")...); err != nil {
		t.Fatal(err)
	}
	reads := 0
	supply(m, func(Backstore) ([]string, error) {
		reads++
		return []string{savedRec(iqnA, 0xaaaa, 62, reads > 1)}, nil
	})
	if got := m.VerifyAPTPL(cfg); len(got) != 0 {
		t.Errorf("the second look agrees, want no report, got %q", got)
	}
}

// TestAPTPLEachPathNeedsItsOwnRegistration: a host registers once per path, with
// the same key, so one live registration does not account for two saved ones.
func TestAPTPLEachPathNeedsItsOwnRegistration(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {62}})
	saved := savedRec(iqnA, 0xaaaa, 62, false)
	other := strings.Replace(saved, "00023d000004", "00023D000005", 1)
	one := liveRegs(iqnA, uint64(0xaaaa))
	both := liveRegs(iqnA, uint64(0xaaaa), iqnA, uint64(0xaaaa))

	for _, tc := range []struct {
		name string
		live string
		recs []string
		want int
	}{
		{"two saved, one live", one, []string{saved, other}, 1},
		{"two saved, both live", strings.Replace(both, "000004", "000005", 1), []string{saved, other}, 0},
		{"same identity twice, one live", one, []string{saved, saved}, 1},
		{"only the other one live", one, []string{other}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := stageLivePR(t, cfg, b, tc.live, liveHolder(""), tc.recs).VerifyAPTPL(cfg)
			if len(got) != tc.want {
				t.Errorf("want %d reports, got %q", tc.want, got)
			}
		})
	}
}

// TestIncompleteRegistrationListIsUnknown: a registration missing from a list
// that is not whole may still be live, so neither "not live" nor "none" follows.
func TestIncompleteRegistrationListIsUnknown(t *testing.T) {
	b := testBackstore()
	cfg := exportCfg(b, map[string][]int{iqnA: {62}, iqnB: {62}})
	full := liveRegs()
	full = strings.TrimSuffix(full, "\nNone")
	for i := 0; len(full) < prPageSize-prMaxRegLine; i++ {
		full += strings.TrimPrefix(liveRegs(fmt.Sprintf("%s-%d", iqnB, i), uint64(1)), "SPC-3 PR Registrations:")
	}
	for name, live := range map[string]string{
		"empty":              "",
		"header only":        "SPC-3 PR Registrations:",
		"no header":          strings.TrimPrefix(liveRegs(iqnB, uint64(1)), "SPC-3 PR Registrations:\n"),
		"unrecognised line":  "SPC-3 PR Registrations:\nthis is not a registration line",
		"cut off at a page":  full,
		"bad session id":     strings.Replace(liveRegs(iqnA, uint64(0xaaaa)), "00023d000004", "00023d00000", 1),
		"key cut off":        strings.TrimSuffix(liveRegs(iqnB, uint64(1)), "1 PRgen: 0x00000000"),
		"line cut off":       strings.TrimSuffix(liveRegs(iqnB, uint64(1)), "0"),
		"none, and one more": liveRegs() + "\n" + strings.TrimPrefix(liveRegs(iqnB, uint64(1)), "SPC-3 PR Registrations:\n"),
	} {
		t.Run(name, func(t *testing.T) {
			m := stageLivePR(t, cfg, b, live, liveHolder(""), []string{
				savedRec(iqnA, 0xaaaa, 62, false), savedRec(iqnB, 0xbbbb, 62, false),
			})
			st, err := m.PRState(b)
			if err != nil {
				t.Fatal(err)
			}
			if !st.Truncated {
				t.Error("PRState called the list complete")
			}
			got := m.VerifyAPTPL(cfg)
			if len(got) != 1 || !strings.Contains(got[0], "UNKNOWN") || strings.Contains(got[0], "NOT live") {
				t.Errorf("want one report that says unknown, got %q", got)
			}
		})
	}
}

// TestAPTPLVerifiedOnSyncPath: Sync reports what VerifyAPTPL finds, also if it
// changes nothing, and leaves the volume alone.
func TestAPTPLVerifiedOnSyncPath(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	fs := configfs.New(root)
	cfg := exportCfg(b, map[string][]int{iqnA: {62}})
	stageTargets(t, root, cfg)

	// Already served: the steady state, where nothing is replayed and only
	// verification can notice anything.
	stageServed(t, root, cfg)
	// Still exported, but the kernel holds no registration for it.
	if err := stageAttr(fs, liveRegs(), append(b.objPath(), "pr", "res_pr_registered_i_pts")...); err != nil {
		t.Fatal(err)
	}
	if err := stageAttr(fs, liveHolder(""), append(b.objPath(), "pr", "res_holder")...); err != nil {
		t.Fatal(err)
	}

	m := New(fs)
	supply(m, func(Backstore) ([]string, error) {
		return []string{savedRec(iqnA, 0xaaaa, 62, true)}, nil
	})

	rep, err := m.Sync(cfg)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	// The registration and the reservation it holds are both missing.
	if len(rep.APTPLUnbound) != 2 {
		t.Fatalf("Sync must verify restored PR state, got %q", rep.APTPLUnbound)
	}
	joined := strings.Join(rep.APTPLUnbound, "\n")
	if !strings.Contains(joined, iqnA) || !strings.Contains(joined, "RESERVATION HOLDER") {
		t.Errorf("report should name the initiator and the dormant holder, got %q", rep.APTPLUnbound)
	}
	if len(rep.Held) != 0 || strings.Contains(strings.Join(rep.Changes, "\n"), "removed") {
		t.Errorf("a volume being served was withdrawn: %v, %q", rep.Held, rep.Changes)
	}
}

// TestAPTPLVerifyReportsProviderError: a volume that is served stays so if its file
// can't be read, but it can't be created again.
func TestAPTPLVerifyReportsProviderError(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	cfg := stageExport(t, root, b)
	stageServed(t, root, cfg)
	m := New(configfs.New(root))
	supply(m, func(Backstore) ([]string, error) {
		return nil, errors.New("saved PR state is corrupt")
	})

	rep, err := m.Apply(cfg)
	if err != nil {
		t.Fatalf("a provider error during verification must not fail the reconcile: %v", err)
	}
	if len(rep.APTPLUnbound) != 1 {
		t.Fatalf("provider error during verification must be reported, got %q", rep.APTPLUnbound)
	}
	if !strings.Contains(rep.APTPLUnbound[0], "UNKNOWN") {
		t.Errorf("report %q should say the reservation state is unknown", rep.APTPLUnbound[0])
	}
}
