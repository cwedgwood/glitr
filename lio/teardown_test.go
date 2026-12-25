package lio

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// sharedCfg has two volumes: target a exports both, and target b exports the first
// again. Both initiators can write.
func sharedCfg() Config {
	v1, v2 := testBackstore(), testBackstore()
	v2.HBA, v2.Name, v2.WWN = 1, "vol_other", "fedcba9876543210"
	return Config{
		Backstores: []Backstore{v1, v2},
		Targets: []Target{
			{IQN: testTargetIQN + ":a", TPGs: []TPG{{
				Tag: 1, Enable: true,
				LUNs: []LUN{{1, v1.Name}, {2, v2.Name}},
				ACLs: []ACL{
					{InitiatorIQN: iqnA, MappedLUNs: []MappedLUN{{Index: 1, TPGLUN: 1}, {Index: 2, TPGLUN: 2}}},
					{InitiatorIQN: iqnB, MappedLUNs: []MappedLUN{{Index: 1, TPGLUN: 1}}},
				},
			}}},
			{IQN: testTargetIQN + ":b", TPGs: []TPG{{
				Tag: 1, Enable: true,
				LUNs: []LUN{{1, v1.Name}},
				ACLs: []ACL{{InitiatorIQN: iqnB, MappedLUNs: []MappedLUN{{Index: 1, TPGLUN: 1}}}},
			}}},
		},
	}
}

func stageShared(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	cfg := sharedCfg()
	for _, b := range cfg.Backstores {
		stageBackstoreDir(t, root, b)
		if err := stageAttr(configfs.New(root), "TCM FILEIO ID: 0  File: "+b.Dev+"  Size: 1048576  Mode: O_DSYNC",
			append(b.objPath(), "info")...); err != nil {
			t.Fatal(err)
		}
	}
	stageTargets(t, root, cfg)
	if _, err := m0(root).Sync(cfg); err != nil {
		t.Fatal(err)
	}
	return root
}

// writable returns the enabled TPGs under root, as "a", and their mapped LUNs that
// aren't write-protected, as "a/iqnB/lun_1", and counts all links.
func writable(t *testing.T, root string) (open []string, links int) {
	t.Helper()
	fsys := configfs.New(root)
	is := func(want string, attr ...string) bool {
		v, err := fsys.ReadAttr(attr...)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return v == want
	}
	for _, tg := range sharedCfg().Targets {
		name := strings.TrimPrefix(tg.IQN, testTargetIQN+":")
		enabled := is("1", append(tpgPath(tg.IQN, 1), "enable")...)
		if enabled {
			open = append(open, name)
		}
		for ini, short := range map[string]string{iqnA: "iqnA", iqnB: "iqnB"} {
			for _, lun := range []int{1, 2} {
				dir := mappedLunPath(tg.IQN, 1, ini, lun)
				if enabled && is("0", append(dir, "write_protect")...) {
					open = append(open, name+"/"+short+"/lun_"+itoa(lun))
				}
			}
		}
	}
	for _, pat := range []string{"iscsi/*/*/lun/lun_*/*", "iscsi/*/*/acls/*/lun_*/*"} {
		paths, err := filepath.Glob(filepath.Join(root, pat))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				links++
			}
		}
	}
	slices.Sort(open)
	return open, links
}

// lockLUNs makes every link of a LUN or a mapped LUN impossible to remove, or
// possible again.
func lockLUNs(t *testing.T, root string, perm os.FileMode) {
	t.Helper()
	for _, pat := range []string{"iscsi/*/*/lun/lun_*", "iscsi/*/*/acls/*/lun_*"} {
		dirs, err := filepath.Glob(filepath.Join(root, pat))
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range dirs {
			if err := os.Chmod(d, perm); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Removing a reservation holder's mapping ends the reservation, so by the first
// removal nothing that goes may still let anyone write. What stays is untouched.
func TestWritesEndBeforeTheFirstRemoval(t *testing.T) {
	all := []string{"a", "a/iqnA/lun_1", "a/iqnA/lun_2", "a/iqnB/lun_1", "b", "b/iqnB/lun_1"}
	sync := func(edit func(*Config)) func(*Manager, Config) error {
		return func(m *Manager, cfg Config) error {
			edit(&cfg)
			_, err := m.Sync(cfg)
			return err
		}
	}
	// shrink removes iqnB, and vol_other's LUN, from target a.
	shrink := func(cfg *Config) {
		g := &cfg.Targets[0].TPGs[0]
		g.LUNs = g.LUNs[:1]
		g.ACLs = []ACL{{InitiatorIQN: iqnA, MappedLUNs: g.ACLs[0].MappedLUNs[:1]}}
	}
	for name, tc := range map[string]struct {
		pass func(*Manager, Config) error
		stay []string
	}{
		"Clear": {func(m *Manager, _ Config) error { _, err := m.Clear(); return err }, nil},
		"Sync, a target goes": {
			sync(func(cfg *Config) { cfg.Targets = cfg.Targets[1:] }),
			[]string{"b", "b/iqnB/lun_1"},
		},
		"Sync, an ACL and a LUN go": {
			sync(shrink),
			[]string{"a", "a/iqnA/lun_1", "b", "b/iqnB/lun_1"},
		},
		"ApplyDelta": {
			func(m *Manager, cfg Config) error {
				prev := sharedCfg()
				shrink(&cfg)
				d, ok := Diff(prev, cfg)
				if !ok {
					return errors.New("Diff wants a Sync")
				}
				_, err := m.ApplyDelta(cfg, d)
				return err
			},
			[]string{"a", "a/iqnA/lun_1", "b", "b/iqnB/lun_1"},
		},
		"Remove": {
			func(m *Manager, cfg Config) error { _, err := m.Remove(cfg); return err },
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, cfg := stageShared(t), sharedCfg()
			m := m0(root)
			before, links := writable(t, root)
			if !slices.Equal(before, all) {
				t.Fatalf("staged %v, want %v", before, all)
			}

			lockLUNs(t, root, 0o555)
			err := tc.pass(m, sharedCfg())
			lockLUNs(t, root, 0o755)
			if err == nil {
				t.Fatal("nothing could be unlinked, and it succeeded")
			}
			if open, n := writable(t, root); !slices.Equal(open, tc.stay) || n != links {
				t.Errorf("at the first removal %v were open and %d of %d links left, want %v and all\n%v",
					open, n, links, tc.stay, err)
			}

			// It all opens again if it is to stay after all.
			if _, err := m.Sync(cfg); err != nil {
				t.Fatal(err)
			}
			if open, _ := writable(t, root); !slices.Equal(open, all) {
				t.Errorf("after a Sync that wants it all, %v are open, want %v", open, all)
			}
			if rep, err := m.Sync(cfg); err != nil || len(rep.Changes) > 0 {
				t.Errorf("a repeat changed %v, %v", rep.Changes, err)
			}
			if err := tc.pass(m, sharedCfg()); err != nil {
				t.Error(err)
			}
		})
	}
}

// If writes through one object can't be stopped, nothing is removed.
func TestNothingIsRemovedIfWritesCannotBeStopped(t *testing.T) {
	noACLs := sharedCfg()
	for i := range noACLs.Targets {
		noACLs.Targets[i].TPGs[0].ACLs = nil
	}
	for name, tc := range map[string]struct {
		attr    []string
		desired Config
	}{
		"a mapped LUN": {append(mappedLunPath(testTargetIQN+":b", 1, iqnB, 1), "write_protect"), noACLs},
		"a TPG":        {append(tpgPath(testTargetIQN+":b", 1), "enable"), Config{}},
	} {
		t.Run(name, func(t *testing.T) {
			root := stageShared(t)
			_, links := writable(t, root)
			if err := os.Chmod(configfs.New(root).Path(tc.attr...), 0o444); err != nil {
				t.Fatal(err)
			}
			_, err := m0(root).Sync(tc.desired)
			if _, n := writable(t, root); err == nil || n != links {
				t.Errorf("Sync left %d of %d links: %v", n, links, err)
			}
		})
	}
}
