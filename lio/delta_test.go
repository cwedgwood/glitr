package lio

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

func baseCfg() Config {
	return Config{
		Backstores: []Backstore{
			{Type: FileIO, HBA: 0, Name: "vol_a", Dev: "/d/a.img", Size: 1 << 20, WWN: "aaaaaaaaaaaaaaaa"},
			{Type: FileIO, HBA: 1, Name: "vol_b", Dev: "/d/b.img", Size: 1 << 20, WWN: "bbbbbbbbbbbbbbbb"},
		},
		Targets: []Target{{IQN: "iqn.2026-01.dev.glitr:t", TPGs: []TPG{{
			Tag:        1,
			Enable:     true,
			Attributes: map[string]string{"authentication": "0"},
			Portals:    []Portal{{IP: mustAddr("10.0.0.1"), Port: 3260}},
			LUNs:       []LUN{{Index: 0, Backstore: "vol_a"}, {Index: 1, Backstore: "vol_b"}},
			ACLs: []ACL{{InitiatorIQN: "iqn.1993-08.org.debian:01:h1",
				MappedLUNs: []MappedLUN{{Index: 10, TPGLUN: 0}, {Index: 11, TPGLUN: 1}}}},
		}}}},
	}
}

func tpg0(c Config) *TPG { return &c.Targets[0].TPGs[0] }

// TestDiffNoChange: an unchanged config must give an empty delta.
func TestDiffNoChange(t *testing.T) {
	d, ok := Diff(baseCfg(), baseCfg())
	add, rm := d.Add, d.Remove
	if !ok {
		t.Fatal("identical configs must be expressible as a delta")
	}
	if len(add.Backstores) != 0 || len(add.Targets) != 0 {
		t.Errorf("nothing to add, got %+v", add)
	}
	if !rm.Empty() {
		t.Errorf("nothing to remove, got %+v", rm)
	}
}

// TestDiffAddVolume: one more exported volume must give one backstore, one LUN
// and one mapped LUN.
func TestDiffAddVolume(t *testing.T) {
	prev := baseCfg()
	next := baseCfg()
	next.Backstores = append(next.Backstores, Backstore{
		Type: FileIO, HBA: 2, Name: "vol_c", Dev: "/d/c.img", Size: 1 << 20, WWN: "cccccccccccccccc"})
	g := tpg0(next)
	g.LUNs = append(g.LUNs, LUN{Index: 2, Backstore: "vol_c"})
	g.ACLs[0].MappedLUNs = append(g.ACLs[0].MappedLUNs, MappedLUN{Index: 12, TPGLUN: 2})

	d, ok := Diff(prev, next)
	add, rm := d.Add, d.Remove
	if !ok {
		t.Fatal("adding a volume must be expressible as a delta")
	}
	if len(add.Backstores) != 1 || add.Backstores[0].Name != "vol_c" {
		t.Fatalf("want only vol_c added, got %+v", add.Backstores)
	}
	if len(add.Targets) != 1 || len(add.Targets[0].TPGs) != 1 {
		t.Fatalf("want one TPG in the delta, got %+v", add.Targets)
	}
	ag := add.Targets[0].TPGs[0]
	if len(ag.LUNs) != 1 || ag.LUNs[0].Index != 2 {
		t.Errorf("want only lun 2, got %+v", ag.LUNs)
	}
	if len(ag.ACLs) != 1 || len(ag.ACLs[0].MappedLUNs) != 1 || ag.ACLs[0].MappedLUNs[0].Index != 12 {
		t.Errorf("want only mapped lun 12, got %+v", ag.ACLs)
	}
	// Portals and attributes didn't change, so the delta has none, which leaves
	// them alone.
	if len(ag.Portals) != 0 || len(ag.Attributes) != 0 {
		t.Errorf("unchanged portals/attributes must not be in the delta, got %+v", ag)
	}
	// Enable must be there, as ensureTPG always writes it. Written as 0, it
	// would refuse new logins while the sessions there are carry on.
	if !ag.Enable {
		t.Error("delta must carry Enable, or an incremental apply disables the TPG")
	}
	if !rm.Empty() {
		t.Errorf("nothing to remove, got %+v", rm)
	}
}

// TestDiffRemoveVolume: an object missing from the removals would stay
// exported.
func TestDiffRemoveVolume(t *testing.T) {
	prev := baseCfg()
	next := baseCfg()
	next.Backstores = next.Backstores[:1] // drop vol_b
	g := tpg0(next)
	g.LUNs = g.LUNs[:1]
	g.ACLs[0].MappedLUNs = g.ACLs[0].MappedLUNs[:1]

	d, ok := Diff(prev, next)
	add, rm := d.Add, d.Remove
	if !ok {
		t.Fatal("removing a volume must be expressible as a delta")
	}
	if len(add.Backstores) != 0 {
		t.Errorf("nothing to add, got %+v", add.Backstores)
	}
	if len(rm.Backstores) != 1 || rm.Backstores[0].Name != "vol_b" {
		t.Errorf("want vol_b removed, got %+v", rm.Backstores)
	}
	if len(rm.LUNs) != 1 || rm.LUNs[0].Index != 1 {
		t.Errorf("want lun 1 removed, got %+v", rm.LUNs)
	}
	if len(rm.MappedLUNs) != 1 || rm.MappedLUNs[0].Index != 11 {
		t.Errorf("want mapped lun 11 removed, got %+v", rm.MappedLUNs)
	}
}

// TestDiffBackstoreAttributeChange: attributes are a map, which must be
// compared too.
func TestDiffBackstoreAttributeChange(t *testing.T) {
	prev := baseCfg()
	prev.Backstores[0].Attributes = map[string]string{"emulate_write_cache": "0"}
	next := baseCfg()
	next.Backstores[0].Attributes = map[string]string{"emulate_write_cache": "1"}

	d, ok := Diff(prev, next)
	add := d.Add
	if !ok {
		t.Fatal("an attribute change must be expressible as a delta")
	}
	if len(add.Backstores) != 1 || add.Backstores[0].Name != "vol_a" {
		t.Fatalf("changed backstore must be in the delta, got %+v", add.Backstores)
	}
}

// TestDiffResize: a resize changes Size only.
func TestDiffResize(t *testing.T) {
	prev := baseCfg()
	next := baseCfg()
	next.Backstores[0].Size = 4 << 20
	d, ok := Diff(prev, next)
	add, rm := d.Add, d.Remove
	if !ok || len(add.Backstores) != 1 || add.Backstores[0].Size != 4<<20 {
		t.Fatalf("resize must appear in the delta: ok=%v add=%+v", ok, add.Backstores)
	}
	if !rm.Empty() {
		t.Errorf("a resize removes nothing, got %+v", rm)
	}
}

// TestDiffHostLifecycle: a whole ACL comes and goes.
func TestDiffHostLifecycle(t *testing.T) {
	prev := baseCfg()
	next := baseCfg()
	tpg0(next).ACLs = append(tpg0(next).ACLs, ACL{InitiatorIQN: "iqn.1993-08.org.debian:01:h2"})
	d, ok := Diff(prev, next)
	add := d.Add
	if !ok || len(add.Targets) != 1 || len(add.Targets[0].TPGs[0].ACLs) != 1 {
		t.Fatalf("new ACL must be in the delta: ok=%v add=%+v", ok, add)
	}

	d2, ok := Diff(next, prev)
	rm := d2.Remove
	if !ok {
		t.Fatal("removing an ACL must be expressible as a delta")
	}
	if len(rm.ACLs) != 1 || rm.ACLs[0].Initiator != "iqn.1993-08.org.debian:01:h2" {
		t.Errorf("want the ACL removed, got %+v", rm.ACLs)
	}
}

// TestDiffFallsBackOnStructuralChange: for a change that a delta can't express
// Diff must say so, as "no change" would leave it undone.
func TestDiffFallsBackOnStructuralChange(t *testing.T) {
	cases := map[string]func(c *Config){
		"target added": func(c *Config) {
			c.Targets = append(c.Targets, Target{IQN: "iqn.2026-01.dev.glitr:other"})
		},
		"target renamed": func(c *Config) { c.Targets[0].IQN = "iqn.2026-01.dev.glitr:renamed" },
		"tpg added": func(c *Config) {
			c.Targets[0].TPGs = append(c.Targets[0].TPGs, TPG{Tag: 2})
		},
		"portal added": func(c *Config) {
			g := tpg0(*c)
			g.Portals = append(g.Portals, Portal{IP: mustAddr("10.0.0.2"), Port: 3260})
		},
		"portal changed": func(c *Config) { tpg0(*c).Portals[0].IP = mustAddr("10.0.0.9") },
		"tpg attribute changed": func(c *Config) {
			tpg0(*c).Attributes = map[string]string{"authentication": "1"}
		},
		"tpg disabled": func(c *Config) { tpg0(*c).Enable = false },
		"lun re-pointed": func(c *Config) {
			l := &tpg0(*c).LUNs[0]
			l.Backstore = map[string]string{"vol_a": "vol_b", "vol_b": "vol_a"}[l.Backstore]
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			next := baseCfg()
			// mutate changes the shared slices, so each case gets its own.
			c := next
			mutate(&c)
			if _, ok := Diff(baseCfg(), c); ok {
				t.Error("must fall back to a full Sync, got ok=true")
			}
		})
	}
}

// TestDiffTargetRemovedFallsBack: a delta can't remove a target.
func TestDiffTargetRemovedFallsBack(t *testing.T) {
	next := baseCfg()
	next.Targets = nil
	if _, ok := Diff(baseCfg(), next); ok {
		t.Error("removing a target must fall back to a full Sync")
	}
}

// TestDiffAlwaysCarriesEnable: ensureTPG always writes Enable, so no delta may
// have an enabled TPG as disabled.
func TestDiffAlwaysCarriesEnable(t *testing.T) {
	prev := baseCfg()
	for name, mutate := range map[string]func(c *Config){
		"add lun": func(c *Config) {
			g := tpg0(*c)
			g.LUNs = append(g.LUNs, LUN{Index: 9, Backstore: "vol_a"})
		},
		"add mapped lun": func(c *Config) {
			g := tpg0(*c)
			g.ACLs[0].MappedLUNs = append(g.ACLs[0].MappedLUNs, MappedLUN{Index: 19, TPGLUN: 0})
		},
		"add acl": func(c *Config) {
			g := tpg0(*c)
			g.ACLs = append(g.ACLs, ACL{InitiatorIQN: "iqn.1993-08.org.debian:01:h9"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			next := baseCfg()
			mutate(&next)
			d, ok := Diff(prev, next)
			add := d.Add
			if !ok {
				t.Fatal("expected a delta")
			}
			for _, tg := range add.Targets {
				for _, g := range tg.TPGs {
					if !g.Enable {
						t.Errorf("delta TPG tag %d has Enable=false; an incremental apply would disable the target", g.Tag)
					}
				}
			}
		})
	}
}

// The tests above check what Diff returns. Those below apply a delta to a tree.

// stageTree builds a live tree with one target, TPG and backstore, TPG LUN 0
// and a mapped LUN.
func stageTree(t *testing.T, root, iqn, ini string) {
	t.Helper()
	mk := func(parts ...string) string {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	wr := func(val string, parts ...string) {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.WriteFile(p, []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, sub := range []string{"wwn", "pr", "attrib"} {
		mk("core", "fileio_0", "vol_a", sub)
	}
	wr("T10 VPD Unit Serial Number: "+testWWN, "core", "fileio_0", "vol_a", "wwn", "vpd_unit_serial")
	wr("/d/a.img", "core", "fileio_0", "vol_a", "udev_path")
	wr("1", "core", "fileio_0", "vol_a", "enable")
	wr("TCM FILEIO ID: 0  File: /d/a.img  Size: 1048576  Mode: O_DSYNC",
		"core", "fileio_0", "vol_a", "info")

	mk("iscsi", iqn, "tpgt_1", "np", "10.0.0.1:3260")
	wr("1", "iscsi", iqn, "tpgt_1", "enable")
	ld := mk("iscsi", iqn, "tpgt_1", "lun", "lun_0")
	if err := os.Symlink(filepath.Join(root, "core", "fileio_0", "vol_a"),
		filepath.Join(ld, "link")); err != nil {
		t.Fatal(err)
	}
	md := mk("iscsi", iqn, "tpgt_1", "acls", ini, "lun_10")
	if err := os.Symlink(ld, filepath.Join(md, "link")); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, root string, parts ...string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(append([]string{root}, parts...)...))
	return err == nil
}

// TestApplyDeltaExecutesRemovals executes ApplyDelta and checks every named
// object is gone afterwards.
//
// The order counts too: an object that something links to can't be removed.
func TestApplyDeltaExecutesRemovals(t *testing.T) {
	root := t.TempDir()
	iqn, ini := "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1"
	stageTree(t, root, iqn, ini)

	m := New(configfs.New(root))
	rm := RemoveSet{
		MappedLUNs: []MappedLUNRef{{IQN: iqn, Tag: 1, Initiator: ini, Index: 10}},
		LUNs:       []LUNRef{{IQN: iqn, Tag: 1, Index: 0}},
		Backstores: []Backstore{{Type: FileIO, HBA: 0, Name: "vol_a", WWN: testWWN}},
	}
	if _, err := m.ApplyDelta(liveScope(iqn), Delta{Remove: rm}); err != nil {
		t.Fatalf("ApplyDelta: %v", err)
	}
	if exists(t, root, "iscsi", iqn, "tpgt_1", "acls", ini, "lun_10") {
		t.Error("mapped LUN should have been removed")
	}
	if exists(t, root, "iscsi", iqn, "tpgt_1", "lun", "lun_0") {
		t.Error("TPG LUN should have been removed")
	}
	if exists(t, root, "core", "fileio_0", "vol_a") {
		t.Error("backstore should have been removed")
	}
}

// TestApplyDeltaLUNOnUnchangedBackstore: Diff adds the backstore of a new LUN, and
// a delta without it is refused, as the pass would not have looked at whether the
// volume may be exported.
func TestApplyDeltaLUNOnUnchangedBackstore(t *testing.T) {
	root := t.TempDir()
	iqn, ini := "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1"
	stageTree(t, root, iqn, ini)

	prev := Config{
		Backstores: []Backstore{{Type: FileIO, HBA: 0, Name: "vol_a", Dev: "/d/a.img", Size: 1 << 20, WWN: testWWN}},
		Targets: []Target{{IQN: iqn, TPGs: []TPG{{Tag: 1, Enable: true,
			Portals: []Portal{{IP: mustAddr("10.0.0.1"), Port: 3260}},
			LUNs:    []LUN{{Index: 0, Backstore: "vol_a"}},
			ACLs:    []ACL{{InitiatorIQN: ini, MappedLUNs: []MappedLUN{{Index: 10, TPGLUN: 0}}}}}}}},
	}
	next := prev
	g := prev.Targets[0].TPGs[0]
	g.LUNs = append(append([]LUN{}, g.LUNs...), LUN{Index: 5, Backstore: "vol_a"})
	next.Targets = []Target{{IQN: iqn, TPGs: []TPG{g}}}

	d, ok := Diff(prev, next)
	add, rm := d.Add, d.Remove
	if !ok {
		t.Fatal("adding a LUN on an existing backstore must be expressible")
	}
	if len(add.Backstores) == 0 {
		t.Fatal("add must carry the backstore its LUN names, or ApplyDelta cannot resolve it")
	}
	if _, err := m0(root).ApplyDelta(next, Delta{Add: Config{Targets: add.Targets}}); KindOf(err) != KindDependency {
		t.Errorf("without the backstore: %v, want it refused", err)
	}
	if exists(t, root, "iscsi", iqn, "tpgt_1", "lun", "lun_5") {
		t.Error("lun_5 was created without its backstore")
	}
	if _, err := m0(root).ApplyDelta(next, Delta{Add: add, Remove: rm}); err != nil {
		t.Fatalf("ApplyDelta rejected a delta Diff said was expressible: %v", err)
	}
	if !exists(t, root, "iscsi", iqn, "tpgt_1", "lun", "lun_5") {
		t.Error("lun_5 should have been created")
	}
}

// A TPG LUN losing its backstore revokes every mapping of it while leaving the
// mapped-LUN links in place, so a link alone does not prove access.
func TestApplyRelinksRevokedMappedLUN(t *testing.T) {
	const iqn, ini = "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1"
	mlun := []string{"iscsi", iqn, "tpgt_1", "acls", ini, "lun_10"}
	for wp, relinked := range map[string]bool{"0": false, "": true} {
		root := t.TempDir()
		stageTree(t, root, iqn, ini)
		fs := configfs.New(root)
		if err := stageAttr(fs, wp, append(slices.Clone(mlun), "write_protect")...); err != nil {
			t.Fatal(err)
		}
		cfg := liveScope(iqn)
		cfg.Backstores = []Backstore{{Type: FileIO, Name: "vol_a", Dev: "/d/a.img", WWN: testWWN}}
		g := tpg0(cfg)
		g.LUNs = []LUN{{Index: 0, Backstore: "vol_a"}}
		g.ACLs = []ACL{{InitiatorIQN: ini, MappedLUNs: []MappedLUN{{Index: 10, TPGLUN: 0}}}}
		if _, err := New(fs).Apply(cfg); err != nil {
			t.Fatal(err)
		}
		link, _, err := fs.FindSymlink(mlun...)
		if err != nil || link == "" {
			t.Fatalf("write_protect %q: link %q, %v", wp, link, err)
		}
		if got := link != "link"; got != relinked {
			t.Errorf("write_protect %q: relinked = %v, want %v", wp, got, relinked)
		}
	}
}

func m0(root string) *Manager { return New(configfs.New(root)) }

// liveScope is the config of the tree that stageTree builds.
func liveScope(iqn string) Config {
	return Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{Tag: 1, Enable: true}}}}}
}

// TestApplyDeltaRefusesVanishedTree: a TPG made from a delta would be enabled
// without its portals and attributes.
func TestApplyDeltaRefusesVanishedTree(t *testing.T) {
	root := t.TempDir() // deliberately empty: nothing staged
	add := Config{Targets: []Target{{IQN: "iqn.2026-01.dev.glitr:t",
		TPGs: []TPG{{Tag: 1, Enable: true}}}}}

	_, err := m0(root).ApplyDelta(add, Delta{Add: add})
	if err == nil {
		t.Fatal("ApplyDelta must refuse to apply a delta to a tree that is not there")
	}
	if !errors.Is(err, ErrStaleScope) {
		t.Errorf("error must be ErrStaleScope so the caller can fall back to Sync, got %v", err)
	}
	if exists(t, root, "iscsi", "iqn.2026-01.dev.glitr:t", "tpgt_1") {
		t.Error("ApplyDelta must not have created the target/TPG")
	}
}

// TestDiffDetectsARenamedAttribute: {"a":""} and {"b":""} have the same length,
// and a missing key reads as "" too.
func TestDiffDetectsARenamedAttribute(t *testing.T) {
	prev := baseCfg()
	prev.Backstores[0].Attributes = map[string]string{"old_attr": ""}
	next := baseCfg()
	next.Backstores[0].Attributes = map[string]string{"new_attr": ""}
	d, ok := Diff(prev, next)
	add := d.Add
	if !ok || len(add.Backstores) != 1 {
		t.Errorf("a renamed attribute key must appear in the delta: ok=%v add=%+v", ok, add.Backstores)
	}
}

// TestApplyDeltaRefusesVanishedTreeOnRemovalOnly: removing what is not there
// succeeds, so a delta that only removes, or is empty, would succeed on a tree
// that is gone.
func TestApplyDeltaRefusesVanishedTreeOnRemovalOnly(t *testing.T) {
	iqn := "iqn.2026-01.dev.glitr:t"
	desired := liveScope(iqn)

	for name, rm := range map[string]RemoveSet{
		"removal-only": {
			MappedLUNs: []MappedLUNRef{{IQN: iqn, Tag: 1, Initiator: "iqn.x:h", Index: 10}},
			LUNs:       []LUNRef{{IQN: iqn, Tag: 1, Index: 0}},
			Backstores: []Backstore{{Type: FileIO, HBA: 0, Name: "vol_a", WWN: testWWN}},
		},
		"empty delta": {},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir() // the tree is gone
			_, err := m0(root).ApplyDelta(desired, Delta{Remove: rm})
			if err == nil {
				t.Fatal("ApplyDelta reported success against a vanished tree; " +
					"the caller would refresh its cache and report healthy while serving nothing")
			}
			if !errors.Is(err, ErrStaleScope) {
				t.Errorf("must be ErrStaleScope so the caller falls back to Sync, got %v", err)
			}
		})
	}
}

// An export that vanished under an otherwise intact tree is in neither side of
// the delta, so only a full Sync restores it.
func TestApplyDeltaRefusesMissingExports(t *testing.T) {
	const iqn, ini = "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1"
	cfg := liveScope(iqn)
	cfg.Backstores = []Backstore{{Type: FileIO, Name: "vol_a", Dev: "/d/a.img", WWN: testWWN},
		{Type: FileIO, Name: "vol_b", Dev: "/d/b.img", WWN: "00000000000000b0"}} // not exported
	cfg.Targets = append(cfg.Targets, Target{IQN: iqn + "2"})
	g := tpg0(cfg)
	g.Portals = []Portal{{IP: mustAddr("10.0.0.1"), Port: 3260}}
	g.LUNs = []LUN{{Index: 0, Backstore: "vol_a"}}
	g.ACLs = []ACL{{InitiatorIQN: ini, MappedLUNs: []MappedLUN{{Index: 10, TPGLUN: 0}}}}

	// This delta re-adds the ACL with only its new mapping, which must not
	// excuse the older one.
	next := deepCopy(cfg)
	tpg0(next).ACLs[0].MappedLUNs = append(tpg0(next).ACLs[0].MappedLUNs, MappedLUN{Index: 11, TPGLUN: 0})
	d, ok := Diff(cfg, next)
	if !ok {
		t.Fatal("adding a mapping must be expressible")
	}

	for name, gone := range map[string][]string{
		"intact":     nil,
		"portal":     append(tpgPath(iqn, 1), "np", "10.0.0.1:3260"),
		"LUN":        lunPath(iqn, 1, 0),
		"ACL":        append(tpgPath(iqn, 1), "acls", ini),
		"mapped LUN": append(tpgPath(iqn, 1), "acls", ini, "lun_10"),
		"backstore":  cfg.Backstores[1].objPath(),
		"target":     targetPath(iqn + "2"),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			stageTree(t, root, iqn, ini)
			stageBackstoreDir(t, root, cfg.Backstores[1])
			if err := os.MkdirAll(filepath.Join(root, "iscsi", iqn+"2"), 0o755); err != nil {
				t.Fatal(err)
			}
			if gone != nil {
				if err := os.RemoveAll(filepath.Join(append([]string{root}, gone...)...)); err != nil {
					t.Fatal(err)
				}
			}
			_, err := m0(root).ApplyDelta(next, d)
			if stale := errors.Is(err, ErrStaleScope); stale != (gone != nil) || (gone == nil && err != nil) {
				t.Errorf("stale = %v, want %v (%v)", stale, gone != nil, err)
			}
		})
	}
}

// TestDiffRefusesBackstoreIdentityMove: a backstore with another Type or HBA is
// another object, though its LUNs refer to the same name. The delta would not
// have those LUNs, and they would keep the old object from being removed.
func TestDiffRefusesBackstoreIdentityMove(t *testing.T) {
	for name, mutate := range map[string]func(b *Backstore){
		"HBA moved":  func(b *Backstore) { b.HBA = 7 },
		"type moved": func(b *Backstore) { b.Type = IBlock },
	} {
		t.Run(name, func(t *testing.T) {
			next := baseCfg()
			mutate(&next.Backstores[0]) // vol_a keeps its name
			if _, ok := Diff(baseCfg(), next); ok {
				t.Error("must fall back to a full Sync; the unchanged LUN would still pin the old object")
			}
		})
	}
}

// A read-only mapping must be read-only from the moment it is linked, so it is
// not linked at all if the kernel cannot be told so first.
func TestReadOnlyMappingIsNeverLinkedWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	const iqn, ini = "iqn.2026-01.dev.glitr:t", "iqn.1993-08.org.debian:01:h1"
	mlun := []string{"iscsi", iqn, "tpgt_1", "acls", ini, "lun_11"}
	attrib := []string{"iscsi", iqn, "tpgt_1", "attrib"}
	for perm, linked := range map[os.FileMode]bool{0o644: true, 0o444: false} {
		root := t.TempDir()
		stageTree(t, root, iqn, ini)
		fs := configfs.New(root)
		if err := fs.Mkdir(attrib...); err != nil {
			t.Fatal(err)
		}
		mode := append(slices.Clone(attrib), "prod_mode_write_protect")
		if err := os.WriteFile(fs.Path(mode...), []byte("0\n"), perm); err != nil {
			t.Fatal(err)
		}
		a := &applyCtx{fs: fs}
		err := a.ensureMappedLUN(iqn, 1, ini, MappedLUN{Index: 11, TPGLUN: 0, WriteProtect: true})
		if (err == nil) != linked {
			t.Errorf("mode %v: ensureMappedLUN = %v", perm, err)
		}
		link, _, err := fs.FindSymlink(mlun...)
		if err != nil || (link != "") != linked {
			t.Errorf("mode %v: link %q, %v; want linked = %v", perm, link, err, linked)
		}
		if wp, err := fs.ReadAttr(append(slices.Clone(mlun), "write_protect")...); linked && (err != nil || wp != "1") {
			t.Errorf("mode %v: write_protect = %q, %v; want 1", perm, wp, err)
		}
		if v, err := fs.ReadAttr(mode...); err != nil || v != "0" {
			t.Errorf("mode %v: prod_mode_write_protect = %q, %v; want 0 restored", perm, v, err)
		}
	}
}

// The checks before a delta look at the desired config, so what it adds has to
// be in there.
func TestApplyDeltaAddsOnlyDesiredBackstores(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	other := b
	other.WWN = "fedcba9876543210"
	for _, desired := range []Config{{}, {Backstores: []Backstore{other}}} {
		_, err := m0(root).ApplyDelta(desired, Delta{Add: Config{Backstores: []Backstore{b}}})
		if KindOf(err) != KindInvalidSpec || exists(t, root, append(b.objPath(), "enable")...) {
			t.Errorf("adding %v, which is not in %v: %v", b, desired.Backstores, err)
		}
	}
}
