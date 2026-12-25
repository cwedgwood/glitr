package lio

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// TestPruneFakeTree: prune removes what the config doesn't have, and nothing
// else.
func TestPruneFakeTree(t *testing.T) {
	root := t.TempDir()
	iqn := "iqn.2026-01.dev.glitr:t"
	ini := "iqn.2026-01.dev.glitr:i1"

	mk := func(parts ...string) {
		if err := os.MkdirAll(filepath.Join(append([]string{root}, parts...)...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wr := func(val string, parts ...string) {
		p := filepath.Join(append([]string{root}, parts...)...)
		mk(parts[:len(parts)-1]...)
		if err := os.WriteFile(p, []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ln := func(target []string, parts ...string) {
		mk(parts[:len(parts)-1]...)
		if err := os.Symlink(filepath.Join(append([]string{root}, target...)...),
			filepath.Join(append([]string{root}, parts...)...)); err != nil {
			t.Fatal(err)
		}
	}

	// backstore
	mk("core", "fileio_0", "test0", "wwn")
	wr("/tmp/x.img", "core", "fileio_0", "test0", "udev_path")
	// target/tpg/enable
	wr("1", "iscsi", iqn, "tpgt_1", "enable")
	// two portals
	mk("iscsi", iqn, "tpgt_1", "np", "10.10.0.1:3260")
	mk("iscsi", iqn, "tpgt_1", "np", "10.10.0.1:3261")
	// lun0 -> backstore
	ln([]string{"core", "fileio_0", "test0"}, "iscsi", iqn, "tpgt_1", "lun", "lun_0", "aa11")
	// acl + mapped lun
	ln([]string{"iscsi", iqn, "tpgt_1", "lun", "lun_0"}, "iscsi", iqn, "tpgt_1", "acls", ini, "lun_0", "bb22")

	fs := configfs.New(root)
	m := New(fs)
	actual, err := m.Discover()
	if err != nil {
		t.Fatal(err)
	}

	if g := tpg0(actual); len(g.LUNs) != 1 || len(g.ACLs) != 1 || len(g.ACLs[0].MappedLUNs) != 1 {
		t.Fatalf("staged tree lacks its LUN or mapped LUN: %+v", g)
	}

	// desired: keep target/tpg/lun/backstore, drop portal 3261 and the ACL.
	desired := Config{
		Backstores: actual.Backstores,
		Targets: []Target{{IQN: iqn, TPGs: []TPG{{
			Tag:     1,
			Enable:  true,
			Portals: []Portal{{IP: mustAddr("10.10.0.1"), Port: 3260}},
			LUNs:    []LUN{{Index: 0, Backstore: "test0"}},
		}}}},
	}

	a := &applyCtx{fs: fs}
	if err := a.prune(desired, actual); err != nil {
		t.Fatalf("prune: %v", err)
	}

	exists := func(parts ...string) bool {
		_, err := os.Stat(filepath.Join(append([]string{root}, parts...)...))
		return err == nil
	}
	if exists("iscsi", iqn, "tpgt_1", "np", "10.10.0.1:3261") {
		t.Error("portal 3261 should have been pruned")
	}
	if !exists("iscsi", iqn, "tpgt_1", "np", "10.10.0.1:3260") {
		t.Error("portal 3260 should have been kept")
	}
	if exists("iscsi", iqn, "tpgt_1", "acls", ini) {
		t.Error("acl should have been pruned")
	}
	if !exists("iscsi", iqn, "tpgt_1", "lun", "lun_0", "aa11") {
		t.Error("lun_0 should have been kept")
	}
	if !exists("core", "fileio_0", "test0") {
		t.Error("backstore should have been kept (still in desired)")
	}
}

// TestSyncWildcardToExplicitPortals: the kernel refuses an address on a port
// that a wildcard has (measured, "kernel_bind() failed: -98"). Sync otherwise
// removes last, so that no LUN disappears during a pass, but this wildcard must
// go first.
func TestSyncWildcardToExplicitPortals(t *testing.T) {
	root := t.TempDir()
	iqn := "iqn.2026-01.dev.glitr:t"
	mk := func(parts ...string) {
		if err := os.MkdirAll(filepath.Join(append([]string{root}, parts...)...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A live tree with the wildcard.
	mk("iscsi", iqn, "tpgt_1", "np", "0.0.0.0:3260")
	mk("iscsi", iqn, "tpgt_1", "lun")
	mk("iscsi", iqn, "tpgt_1", "acls")
	if err := os.WriteFile(filepath.Join(root, "iscsi", iqn, "tpgt_1", "enable"),
		[]byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := New(configfs.New(root))
	explicit := Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{
		Tag: 1, Enable: true, Portals: []Portal{
			{IP: mustAddr("10.0.0.1"), Port: 3260},
			{IP: mustAddr("10.0.0.2"), Port: 3260},
		},
	}}}}}

	// Checked before Sync, as a plain directory accepts both portals and would
	// end up the same in either order.
	live, err := m.Discover()
	if err != nil {
		t.Fatal(err)
	}
	if err := (&applyCtx{fs: m.fs}).pruneConflictingPortals(explicit, live); err != nil {
		t.Fatalf("pre-prune: %v", err)
	}
	np := filepath.Join(root, "iscsi", iqn, "tpgt_1", "np")
	entries, err := os.ReadDir(np)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if len(left) != 0 {
		t.Errorf("np still holds %v after the pre-prune -- the conflicting wildcard must be "+
			"removed before the explicit portals are bound, or the kernel refuses them "+
			"with EADDRINUSE", left)
	}

	// Sync as a whole works too.
	if _, err := m.Sync(explicit); err != nil {
		t.Fatalf("wildcard -> explicit must converge: %v", err)
	}
	got, err := m.Discover()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tg := range got.Targets {
		for _, g := range tg.TPGs {
			for _, p := range g.Portals {
				names = append(names, p.String())
			}
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"10.0.0.1:3260", "10.0.0.2:3260"}) {
		t.Errorf("portals = %v, want the explicit pair", names)
	}
}

// TestSyncKeepsUnconflictingPortals: only a portal that is in the way goes
// before the apply.
func TestSyncKeepsUnconflictingPortals(t *testing.T) {
	root := t.TempDir()
	iqn := "iqn.2026-01.dev.glitr:t"
	mk := func(parts ...string) {
		if err := os.MkdirAll(filepath.Join(append([]string{root}, parts...)...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mk("iscsi", iqn, "tpgt_1", "np", "10.0.0.1:3260")
	mk("iscsi", iqn, "tpgt_1", "lun")
	mk("iscsi", iqn, "tpgt_1", "acls")
	if err := os.WriteFile(filepath.Join(root, "iscsi", iqn, "tpgt_1", "enable"),
		[]byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := New(configfs.New(root))
	// A second address is added, and the first is not in its way.
	cfg := Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{
		Tag: 1, Enable: true, Portals: []Portal{
			{IP: mustAddr("10.0.0.1"), Port: 3260},
			{IP: mustAddr("10.0.0.2"), Port: 3260},
		},
	}}}}}
	if _, err := m.Sync(cfg); err != nil {
		t.Fatalf("sync: %v", err)
	}
	got, _ := m.Discover()
	var names []string
	for _, tg := range got.Targets {
		for _, g := range tg.TPGs {
			for _, p := range g.Portals {
				names = append(names, p.String())
			}
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"10.0.0.1:3260", "10.0.0.2:3260"}) {
		t.Errorf("portals = %v, want both kept", names)
	}
}

// stageTPG stages an enabled, otherwise empty TPG with the named np/ entries.
func stageTPG(t *testing.T, root, iqn string, tag int, nps ...string) {
	t.Helper()
	dirs := []string{"lun", "acls", "np"}
	for _, np := range nps {
		dirs = append(dirs, filepath.Join("np", np))
	}
	tpg := filepath.Join(append([]string{root}, tpgPath(iqn, tag)...)...)
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(tpg, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tpg, "enable"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A reservation holder may be mapped through any TPG, so none is enabled until
// all of them are built.
func TestTPGsAreEnabledOnlyOnceAllAreBuilt(t *testing.T) {
	cfg := Config{Targets: []Target{
		{IQN: "iqn.2026-01.dev.glitr:a", TPGs: []TPG{
			{Tag: 1, Enable: true, Portals: []Portal{{IP: mustAddr("10.0.0.1")}}},
			{Tag: 2, Enable: true, Portals: []Portal{{IP: mustAddr("10.0.0.2")}}}}},
		{IQN: "iqn.2026-01.dev.glitr:b", TPGs: []TPG{
			{Tag: 1, Enable: true, Portals: []Portal{{IP: mustAddr("10.0.0.3")}}}}},
	}}
	for name, apply := range map[string]func(*Manager) (Report, error){
		"apply": func(m *Manager) (Report, error) { return m.Apply(cfg) },
		"delta": func(m *Manager) (Report, error) { return m.ApplyDelta(Config{}, Delta{Add: cfg}) },
	} {
		root := t.TempDir()
		for _, tgt := range cfg.Targets {
			for _, g := range tgt.TPGs {
				stageTPG(t, root, tgt.IQN, g.Tag)
				if err := stageAttr(configfs.New(root), "0", append(tpgPath(tgt.IQN, g.Tag), "enable")...); err != nil {
					t.Fatal(err)
				}
			}
		}
		rep, err := apply(m0(root))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		enabling := func(s string) bool { return strings.HasSuffix(s, " enable=1") }
		first := slices.IndexFunc(rep.Changes, enabling)
		if len(rep.Changes) != 6 || first != 3 || !enabling(rep.Changes[4]) || !enabling(rep.Changes[5]) {
			t.Errorf("%s: changes = %q, want three portals and then three TPGs enabled", name, rep.Changes)
		}
	}
}

// configfs keeps the spelling a portal was created with, which another tool may
// have chosen.
func TestSyncFindsPortalsByAddressNotSpelling(t *testing.T) {
	const iqn, spelling = "iqn.2026-01.dev.glitr:t", "[FD00:0:0::1]:3260"
	if got := (Portal{IP: mustAddr("::ffff:10.0.0.1")}).String(); got != "10.0.0.1:3260" {
		t.Errorf("IPv4-mapped portal is created as %q, but discovered as 10.0.0.1:3260", got)
	}
	for _, wanted := range []bool{true, false} {
		root := t.TempDir()
		stageTPG(t, root, iqn, 1, spelling)
		cfg := liveScope(iqn)
		if wanted {
			tpg0(cfg).Portals = []Portal{{IP: mustAddr("fd00::1"), Port: 3260}}
		}
		rep, err := m0(root).Sync(cfg)
		if err != nil {
			t.Fatal(err)
		}
		names, err := configfs.New(root).ReadDir(append(tpgPath(iqn, 1), "np")...)
		if err != nil {
			t.Fatal(err)
		}
		if wanted && (!slices.Equal(names, []string{spelling}) || rep.Changed()) {
			t.Errorf("a wanted portal was not left alone: np = %v, changes = %v", names, rep.Changes)
		}
		if !wanted && (len(names) != 0 || !rep.Changed()) {
			t.Errorf("an unwanted portal: np = %v, changes = %v; want it pruned and reported", names, rep.Changes)
		}
	}
}

// The kernel refuses an address already bound elsewhere in the same target, or
// covered by a wildcard anywhere, so what is in the way must go before the apply.
func TestPrePruneFreesAddressesHeldElsewhere(t *testing.T) {
	const iqn, other = "iqn.2026-01.dev.glitr:t", "iqn.2026-01.dev.glitr:other"
	want := Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{Tag: 1, Enable: true},
		{Tag: 2, Enable: true, Portals: []Portal{{IP: mustAddr("10.0.0.1"), Port: 3260}}}}}}}
	for _, tc := range []struct {
		name, iqn string
		tag       int
		np        string
		gone      bool
	}{
		{"kept TPG", iqn, 1, "10.0.0.1:3260", true},
		{"departing TPG", iqn, 3, "10.0.0.1:3260", true},
		{"departing target's wildcard", other, 1, "0.0.0.0:3260", true},
		{"same address, departing target", other, 1, "10.0.0.1:3260", false},
		{"unrelated address", iqn, 1, "10.0.0.9:3260", false},
		{"already in place", iqn, 2, "10.0.0.1:3260", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stageTPG(t, root, tc.iqn, tc.tag, tc.np)
			live, err := m0(root).Discover()
			if err != nil {
				t.Fatal(err)
			}
			a := &applyCtx{fs: configfs.New(root)}
			if err := a.pruneConflictingPortals(want, live); err != nil {
				t.Fatal(err)
			}
			if gone := !exists(t, root, append(tpgPath(tc.iqn, tc.tag), "np", tc.np)...); gone != tc.gone {
				t.Errorf("removed = %v, want %v", gone, tc.gone)
			}
			if reported := len(a.changes) != 0; reported != tc.gone {
				t.Errorf("changes = %v, want a note only when removed", a.changes)
			}
		})
	}
}

// Sync's report must include what the pre-prune removed, even when a target
// then fails. A bad backstore is found first, and costs no portal.
func TestSyncReportsPrePrunedPortals(t *testing.T) {
	const iqn = "iqn.2026-01.dev.glitr:t"
	root := t.TempDir()
	stageTPG(t, root, iqn, 1, "0.0.0.0:3260")
	cfg := liveScope(iqn)
	tpg0(cfg).Portals = []Portal{{IP: mustAddr("10.0.0.1"), Port: 3260}}
	cfg.Backstores = []Backstore{{Type: FileIO, Name: "v", Dev: filepath.Join(root, "missing"), WWN: testWWN}}
	rep, err := m0(root).Sync(cfg)
	if err == nil {
		t.Fatal("Sync with a missing backing file succeeded")
	}
	if len(rep.Changes) != 0 || !exists(t, root, "iscsi", iqn, "tpgt_1", "np", "0.0.0.0:3260") {
		t.Errorf("a missing backing file: changes = %v, want the live portal left alone", rep.Changes)
	}

	cfg.Backstores = nil
	cfg.Targets = append(cfg.Targets, Target{IQN: iqn + "2", TPGs: []TPG{{Tag: 1}}})
	if err := os.WriteFile(filepath.Join(root, "iscsi", iqn+"2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err = m0(root).Sync(cfg)
	if err == nil {
		t.Fatal("Sync created a target over a file")
	}
	if want := "pruned portal/" + iqn + "/0.0.0.0:3260"; !slices.Contains(rep.Changes, want) {
		t.Errorf("changes = %v, want %q", rep.Changes, want)
	}
}

// An attribute write whose read-back fails is not known to have taken effect.
func TestUnreadableTPGAttributeIsNotReportedApplied(t *testing.T) {
	const iqn = "iqn.2026-01.dev.glitr:t"
	fs := configfs.New(t.TempDir())
	attrib := append(tpgPath(iqn, 1), "attrib")
	if err := os.MkdirAll(fs.Path(append(attrib, "authentication")...), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := stageAttr(fs, "0", append(attrib, "login_timeout")...); err != nil {
		t.Fatal(err)
	}
	a := &applyCtx{fs: fs}
	a.tpgDrift(iqn, TPG{Tag: 1, Attributes: map[string]string{"authentication": "0", "login_timeout": "0"}},
		[]string{"authentication", "login_timeout"})
	if want := []string{"tpg/" + iqn + "/tpgt_1 attrib/login_timeout=0"}; !slices.Equal(a.changes, want) {
		t.Errorf("reported %q, want only %q, which was confirmed", a.changes, want)
	}
	if len(a.drift) != 1 || a.drift[0].Attr != "authentication" || a.drift[0].Err == nil {
		t.Errorf("drift = %v, want the attribute that could not be read", a.drift)
	}
}

// TestSyncValidatesBeforeItRemovesAnything: an invalid config must not cost a
// working portal.
func TestSyncValidatesBeforeItRemovesAnything(t *testing.T) {
	root := t.TempDir()
	m := New(configfs.New(root))
	const iqn = "iqn.2026-01.dev.glitr:t"

	// The kernel makes the TPG's directories itself.
	np := append(tpgPath(iqn, 1), "np", "0.0.0.0:3260")
	for _, d := range [][]string{np, append(tpgPath(iqn, 1), "lun"), append(tpgPath(iqn, 1), "acls")} {
		if err := os.MkdirAll(filepath.Join(append([]string{root}, d...)...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := stageAttr(configfs.New(root), "1", append(tpgPath(iqn, 1), "enable")...); err != nil {
		t.Fatal(err)
	}
	live := Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{
		Tag: 1, Enable: true,
		Portals: []Portal{{IP: mustAddr("0.0.0.0"), Port: 3260}},
	}}}}}
	if _, err := m.Sync(live); err != nil {
		t.Fatal(err)
	}
	if ok, _ := configfs.New(root).Exists(np...); !ok {
		t.Fatal("fixture: the wildcard portal should exist")
	}

	// Only Validate refuses a LUN whose backstore is not declared.
	bad := live
	bad.Targets[0].TPGs[0].Portals = []Portal{{IP: mustAddr("10.0.0.1"), Port: 3260}}
	bad.Targets[0].TPGs[0].LUNs = []LUN{{Index: 0, Backstore: "nonexistent"}}
	if _, err := m.Sync(bad); err == nil {
		t.Fatal("a LUN referencing an undeclared backstore must be rejected")
	}
	if ok, _ := configfs.New(root).Exists(np...); !ok {
		t.Error("the live wildcard portal was removed by a Sync that then rejected the " +
			"config -- a rejected call must leave the tree as it found it")
	}
}

// No pass starts if a second device with some serial could end up in service, or
// one device take over the serial, and so the initiators, of another.
func TestSerialInUseIsRefused(t *testing.T) {
	const iqn, ini, s1, s2 = "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1",
		"00112233aabbccdd", "ffff000011112222"
	for name, tc := range map[string]struct {
		live    [2]string // of vol_a, which LUN 0 exports, and vol_b
		desired map[string]string
		want    string // backstore at fault; empty if the pass goes ahead
	}{
		"taken from a stray":           {[2]string{s1, s2}, map[string]string{"vol_new": s1}, "vol_a"},
		"taken in the other case":      {[2]string{strings.ToUpper(s1), s2}, map[string]string{"vol_new": s1}, "vol_a"},
		"changed to a stray's":         {[2]string{s1, s2}, map[string]string{"vol_a": s2}, "vol_b"},
		"swapped":                      {[2]string{s1, s2}, map[string]string{"vol_a": s2, "vol_b": s1}, "vol_a"},
		"shared, one wanted":           {[2]string{s1, s1}, map[string]string{"vol_b": s2}, "vol_b"},
		"shared, the other one wanted": {[2]string{s1, s1}, map[string]string{"vol_a": s2}, "vol_b"},
		"shared by strays":             {[2]string{s1, s1}, map[string]string{"vol_new": s2}, ""},
		"strays without one":           {[2]string{"", ""}, map[string]string{"vol_new": s1}, ""},
		"unchanged":                    {[2]string{s1, s2}, map[string]string{"vol_a": s1, "vol_b": s2}, ""},
	} {
		for op, run := range map[string]func(*Manager, Config) (Report, error){
			"Sync":  (*Manager).Sync,
			"Apply": (*Manager).Apply,
			"ApplyDelta": func(m *Manager, cfg Config) (Report, error) {
				return m.ApplyDelta(cfg, Delta{Add: cfg})
			},
		} {
			t.Run(name+"/"+op, func(t *testing.T) {
				root := t.TempDir()
				stageTree(t, root, iqn, ini)
				dev := func(name, serial string) Backstore {
					return Backstore{Type: FileIO, Name: name, Dev: "/d/a.img", WWN: serial}
				}
				live := []Backstore{dev("vol_a", tc.live[0]), dev("vol_b", tc.live[1])}
				for _, b := range live {
					stageBackstoreDir(t, root, b)
					for attr, v := range map[string]string{"enable": "1", "udev_path": b.Dev,
						"info": "TCM FILEIO ID: 0  File: /d/a.img  Size: 1048576  Mode: O_DSYNC"} {
						if err := stageAttr(configfs.New(root), v, append(b.objPath(), attr)...); err != nil {
							t.Fatal(err)
						}
					}
				}
				cfg := liveScope(iqn)
				cfg.Backstores = nil
				for _, name := range slices.Sorted(maps.Keys(tc.desired)) {
					b := dev(name, tc.desired[name])
					if name == "vol_new" {
						b.Dev, b.Size = testDev, 1<<20
						stageBackstoreDir(t, root, dev(name, ""))
					}
					cfg.Backstores = append(cfg.Backstores, b)
				}
				tpg0(cfg).LUNs = []LUN{{Backstore: cfg.Backstores[0].Name}}

				rep, err := run(m0(root), cfg)
				if tc.want == "" {
					if err != nil {
						t.Error(err)
					}
					return
				}
				if KindOf(err) != KindIncompatible || !strings.Contains(err.Error(), "backstore/fileio_0/"+tc.want+":") {
					t.Errorf("err = %v, want it to refuse because of %s", err, tc.want)
				}
				if _, target, err := configfs.New(root).FindSymlink(lunPath(iqn, 1, 0)...); err != nil ||
					filepath.Base(target) != "vol_a" || len(rep.Changes) != 0 {
					t.Errorf("the refused pass changed %q; LUN 0 exports %q (%v)", rep.Changes, target, err)
				}
			})
		}
	}
}

// Only a write_protect of 0 shows that a mapping is writable.
func TestMappingWithoutWriteProtectIsReadOnly(t *testing.T) {
	const iqn, ini = "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1"
	root := t.TempDir()
	stageTree(t, root, iqn, ini)
	wp := filepath.Join(root, "iscsi", iqn, "tpgt_1", "acls", ini, "lun_10", "write_protect")
	for name, ro := range map[string]bool{"absent": true, "0": false, "1": true} {
		if name != "absent" {
			if err := os.WriteFile(wp, []byte(name+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		} else if err := os.RemoveAll(wp); err != nil {
			t.Fatal(err)
		}
		cfg, err := m0(root).Discover()
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Targets[0].TPGs[0].ACLs[0].MappedLUNs; len(got) != 1 || got[0].WriteProtect != ro {
			t.Errorf("write_protect %s: discovered %+v, want read-only = %v", name, got, ro)
		}
	}
}

// A mapped LUN the initiator cannot use must not be discovered as a grant of
// TPG LUN 0, and pruning must still find its directory.
func TestInaccessibleMappedLUNIsNotAGrant(t *testing.T) {
	const iqn, ini = "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1"
	for name, spoil := range map[string]func(mlun string) error{
		"unlinked": func(mlun string) error {
			return os.Remove(filepath.Join(mlun, "link"))
		},
		"no access entry": func(mlun string) error {
			return os.WriteFile(filepath.Join(mlun, "write_protect"), nil, 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			stageTree(t, root, iqn, ini)
			mlun := filepath.Join(root, "iscsi", iqn, "tpgt_1", "acls", ini, "lun_10")
			if err := spoil(mlun); err != nil {
				t.Fatal(err)
			}
			actual, err := m0(root).Discover()
			if err != nil {
				t.Fatal(err)
			}
			if got := actual.Targets[0].TPGs[0].ACLs[0].MappedLUNs; len(got) != 0 {
				t.Errorf("discovered %+v, want no mapped LUNs", got)
			}
			a := &applyCtx{fs: configfs.New(root)}
			if err := a.prune(actual, actual); err != nil {
				t.Fatal(err)
			}
			if exists(t, root, "iscsi", iqn, "tpgt_1", "acls", ini, "lun_10") {
				t.Error("the undesired mapped LUN directory was left behind")
			}
		})
	}
}
