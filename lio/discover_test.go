package lio

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// Saved reservations live under db_root, so it must be the exact directory.
func TestDBRootKeepsWhitespace(t *testing.T) {
	m := m0(t.TempDir())
	const want = "/srv/target "
	if err := stageAttr(m.fs, want, "dbroot"); err != nil {
		t.Fatal(err)
	}
	if got, err := m.DBRoot(); err != nil || got != want {
		t.Errorf("DBRoot = %q, %v; want %q", got, err, want)
	}
}

func TestValidate(t *testing.T) {
	base := Config{
		Backstores: []Backstore{{Type: FileIO, Name: "d0", Dev: "/tmp/d0.img", WWN: testWWN}},
		Targets: []Target{{IQN: "iqn.2026-01.dev.glitr:t", TPGs: []TPG{{
			Tag:  1,
			LUNs: []LUN{{Index: 0, Backstore: "d0"}},
			ACLs: []ACL{{InitiatorIQN: "iqn.2026-01.dev.glitr:i",
				MappedLUNs: []MappedLUN{{Index: 0, TPGLUN: 0}}}},
		}}}},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*Config)
		kind Kind
	}{
		{"bad-iqn", func(c *Config) { c.Targets[0].IQN = "bogus" }, KindInvalidSpec},
		{"lun-missing-backstore", func(c *Config) { c.Targets[0].TPGs[0].LUNs[0].Backstore = "nope" }, KindDependency},
		{"dup-backstore", func(c *Config) { c.Backstores = append(c.Backstores, c.Backstores[0]) }, KindInvalidSpec},
		{"dup-wwn", func(c *Config) {
			c.Backstores[0].WWN = "1234567890abcdef"
			c.Backstores = append(c.Backstores, Backstore{Type: FileIO, Name: "d1", Dev: "/tmp/d1.img", WWN: "1234567890abcdef"})
		}, KindInvalidSpec},
		{"mapped-missing-lun", func(c *Config) { c.Targets[0].TPGs[0].ACLs[0].MappedLUNs[0].TPGLUN = 9 }, KindDependency},
		{"bad-type", func(c *Config) { c.Backstores[0].Type = "bogus" }, KindInvalidSpec},
		{"buffered-without-write-cache", func(c *Config) {
			c.Backstores[0].BufferedIO = true
			c.Backstores[0].Attributes = map[string]string{"emulate_write_cache": "0"}
		}, KindInvalidSpec},
		{"dev-comma", func(c *Config) { c.Backstores[0].Dev = "/d/a,fd_dev_size=1" }, KindInvalidSpec},
		{"dev-newline", func(c *Config) { c.Backstores[0].Dev = "/d/a\nb" }, KindInvalidSpec},
		{"dev-too-long", func(c *Config) { c.Backstores[0].Dev = "/" + strings.Repeat("a", 255) }, KindInvalidSpec},
		{"iblock-dev-too-long", func(c *Config) {
			c.Backstores[0].Type = IBlock
			c.Backstores[0].Dev = "/" + strings.Repeat("a", 510)
		}, KindInvalidSpec},
		{"bad-tag", func(c *Config) { c.Targets[0].TPGs[0].Tag = 0 }, KindInvalidSpec},
		{"tag-over-16-bits", func(c *Config) { c.Targets[0].TPGs[0].Tag = 65536 }, KindInvalidSpec},
		{"zoned-portal", func(c *Config) { c.Targets[0].TPGs[0].Portals = []Portal{{IP: mustAddr("fe80::1%eth0")}} }, KindInvalidSpec},
		{"dup-target-iqn", func(c *Config) { c.Targets = append(c.Targets, c.Targets[0]) }, KindInvalidSpec},
		{"dup-tpg-tag", func(c *Config) { c.Targets[0].TPGs = append(c.Targets[0].TPGs, c.Targets[0].TPGs[0]) }, KindInvalidSpec},
		{"dup-acl-iqn", func(c *Config) {
			c.Targets[0].TPGs[0].ACLs = append(c.Targets[0].TPGs[0].ACLs, c.Targets[0].TPGs[0].ACLs[0])
		}, KindInvalidSpec},
		{"dup-portal", func(c *Config) {
			c.Targets[0].TPGs[0].Portals = []Portal{{IP: mustAddr("10.0.0.1"), Port: 3260}, {IP: mustAddr("10.0.0.1"), Port: 3260}}
		}, KindInvalidSpec},
		{"dup-mapped-lun", func(c *Config) {
			c.Targets[0].TPGs[0].ACLs[0].MappedLUNs = append(c.Targets[0].TPGs[0].ACLs[0].MappedLUNs, MappedLUN{Index: 0, TPGLUN: 0})
		}, KindInvalidSpec},
		{"neg-mapped-lun", func(c *Config) { c.Targets[0].TPGs[0].ACLs[0].MappedLUNs[0].Index = -1 }, KindInvalidSpec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := deepCopy(base)
			tc.mut(&c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("expected error")
			}
			if got := KindOf(err); got != tc.kind {
				t.Fatalf("KindOf = %s; want %s (%v)", got, tc.kind, err)
			}
		})
	}
}

func TestDiscoverFakeTree(t *testing.T) {
	root := t.TempDir()
	mk := func(parts ...string) string {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	wr := func(val string, parts ...string) {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	iqn := "iqn.2026-01.dev.glitr:target"
	ini := "iqn.2026-01.dev.glitr:initiator"

	// Backstore.
	mk("core", "fileio_0", "test0", "wwn")
	os.WriteFile(filepath.Join(root, "core", "fileio_0", "hba_info"), []byte("x"), 0o644)
	wr("/var/lib/glitr/test0.img", "core", "fileio_0", "test0", "udev_path")
	wr("T10 VPD Unit Serial Number: abc-123", "core", "fileio_0", "test0", "wwn", "vpd_unit_serial")
	wr("4096", "core", "fileio_0", "test0", "attrib", "block_size") // managed attr must round-trip (H2)
	wr("16384", "core", "fileio_0", "test0", "attrib", "max_unmap_lba_count")

	// Target / TPG / portal.
	wr("1", "iscsi", iqn, "tpgt_1", "enable")
	wr("0", "iscsi", iqn, "tpgt_1", "attrib", "authentication") // managed TPG attr must round-trip (H2)
	mk("iscsi", iqn, "tpgt_1", "np", "10.10.0.1:3260")
	// discovery_auth is a real directory in configfs and must be skipped.
	mk("iscsi", "discovery_auth")
	os.WriteFile(filepath.Join(root, "iscsi", "lio_version"), []byte("x"), 0o644)

	// TPG LUN 0 -> backstore.
	lunDir := mk("iscsi", iqn, "tpgt_1", "lun", "lun_0")
	if err := os.Symlink(filepath.Join(root, "core", "fileio_0", "test0"), filepath.Join(lunDir, "aa11bb22cc")); err != nil {
		t.Fatal(err)
	}

	// ACL + mapped LUN 0 -> TPG LUN 0.
	mlunDir := mk("iscsi", iqn, "tpgt_1", "acls", ini, "lun_0")
	if err := os.Symlink(filepath.Join(root, "iscsi", iqn, "tpgt_1", "lun", "lun_0"), filepath.Join(mlunDir, "dd33ee44ff")); err != nil {
		t.Fatal(err)
	}
	wr("0", "iscsi", iqn, "tpgt_1", "acls", ini, "lun_0", "write_protect")

	m := New(configfs.New(root))
	cfg, err := m.Discover()
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	if len(cfg.Backstores) != 1 {
		t.Fatalf("backstores = %d; want 1", len(cfg.Backstores))
	}
	b := cfg.Backstores[0]
	if b.Type != FileIO || b.Name != "test0" || b.Dev != "/var/lib/glitr/test0.img" || b.WWN != "abc-123" {
		t.Fatalf("backstore discovered wrong: %+v", b)
	}
	if b.Attributes["block_size"] != "4096" {
		t.Fatalf("backstore block_size not discovered: %+v", b.Attributes)
	}
	if b.Attributes["max_unmap_lba_count"] != "16384" {
		t.Fatalf("backstore max_unmap_lba_count not discovered: %+v", b.Attributes)
	}

	if len(cfg.Targets) != 1 {
		t.Fatalf("targets = %d; want 1 (discovery_auth must be skipped)", len(cfg.Targets))
	}
	tp := cfg.Targets[0].TPGs[0]
	if !tp.Enable || len(tp.Portals) != 1 || tp.Portals[0].IP != mustAddr("10.10.0.1") || tp.Portals[0].Port != 3260 {
		t.Fatalf("tpg/portal discovered wrong: %+v", tp)
	}
	if tp.Attributes["authentication"] != "0" {
		t.Fatalf("tpg authentication not discovered: %+v", tp.Attributes)
	}
	if len(tp.LUNs) != 1 || tp.LUNs[0].Backstore != "test0" {
		t.Fatalf("lun discovered wrong: %+v", tp.LUNs)
	}
	if len(tp.ACLs) != 1 || tp.ACLs[0].InitiatorIQN != ini {
		t.Fatalf("acl discovered wrong: %+v", tp.ACLs)
	}
	if len(tp.ACLs[0].MappedLUNs) != 1 || tp.ACLs[0].MappedLUNs[0].TPGLUN != 0 {
		t.Fatalf("mapped lun discovered wrong: %+v", tp.ACLs[0].MappedLUNs)
	}
}

// iblock prints no size or mode in its info line.
func TestDiscoverIBlock(t *testing.T) {
	root := t.TempDir()
	want := Backstore{Type: IBlock, HBA: 2, Name: "disk0", Dev: "/dev/sdb", WWN: testWWN}
	stageBackstoreDir(t, root, want)
	fs := configfs.New(root)
	for attr, val := range map[string]string{
		"udev_path": want.Dev,
		"info": "Status: ACTIVATED  Max Queue Depth: 128  SectorSize: 512  HwMaxSectors: 2560\n" +
			"        iBlock device: sdb  UDEV PATH: /dev/sdb  readonly: 0\n" +
			"        Major: 8 Minor: 16  CLAIMED: IBLOCK",
	} {
		if err := stageAttr(fs, val, append(want.objPath(), attr)...); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := New(fs).Discover()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Backstores) != 1 || !reflect.DeepEqual(cfg.Backstores[0], want) {
		t.Errorf("discovered %+v, want %+v", cfg.Backstores, want)
	}

	// A saved Backstore cannot say read-only, so restoring one would write.
	info := append(want.objPath(), "info")
	if err := stageAttr(fs, "Status: ACTIVATED  Max Queue Depth: 128  SectorSize: 512  HwMaxSectors: 2560\n"+
		"        iBlock device: sdb  UDEV PATH: /dev/sdb  readonly: 1\n"+
		"        Major: 8 Minor: 16  CLAIMED: IBLOCK", info...); err != nil {
		t.Fatal(err)
	}
	if cfg, err := New(fs).Discover(); err == nil {
		t.Errorf("discovered a read-only device as %+v, want an error", cfg.Backstores)
	}

	// Nor may a pass make it again, as it would for a new serial.
	want.WWN = "fedcba9876543210"
	if err := stageAttr(fs, "1", append(want.objPath(), "enable")...); err != nil {
		t.Fatal(err)
	}
	const readonly = "a read-only iblock device is not supported"
	_, err = New(fs).Apply(Config{Backstores: []Backstore{want}})
	live, lerr := fs.Exists(want.objPath()...)
	if err == nil || !strings.Contains(err.Error(), readonly) || !live || lerr != nil {
		t.Errorf("apply = %v, object there %v, %v, want it refused and left", err, live, lerr)
	}
}

// TestOtherHBANameIsAnError: the kernel takes a number spelled in another way, and
// an object looked for under our spelling would not be found.
func TestOtherHBANameIsAnError(t *testing.T) {
	for hba, bad := range map[string]bool{
		"fileio_01": true, "fileio_0x1": true, "iblock_01": true,
		"fileio_1": false, "rd_mcp_1": false, "alua": false,
	} {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "core", hba), 0o755); err != nil {
			t.Fatal(err)
		}
		m := New(configfs.New(root))
		_, discover := m.Discover()
		_, apply := m.Apply(Config{})
		_, clear := m.Clear()
		for pass, err := range map[string]error{"Discover": discover, "Apply": apply, "Clear": clear} {
			if (err != nil) != bad || bad && !strings.Contains(err.Error(), "core/"+hba+":") {
				t.Errorf("%s with %s = %v, want an error that names it: %v", pass, hba, err, bad)
			}
		}
	}
}

// deepCopy makes an independent copy of a Config for mutation in tests.
func deepCopy(c Config) Config {
	out := c
	out.Backstores = append([]Backstore(nil), c.Backstores...)
	out.Targets = make([]Target, len(c.Targets))
	for i, t := range c.Targets {
		nt := t
		nt.TPGs = make([]TPG, len(t.TPGs))
		for j, g := range t.TPGs {
			ng := g
			ng.LUNs = append([]LUN(nil), g.LUNs...)
			ng.Portals = append([]Portal(nil), g.Portals...)
			ng.ACLs = make([]ACL, len(g.ACLs))
			for k, acl := range g.ACLs {
				na := acl
				na.MappedLUNs = append([]MappedLUN(nil), acl.MappedLUNs...)
				ng.ACLs[k] = na
			}
			nt.TPGs[j] = ng
		}
		out.Targets[i] = nt
	}
	return out
}

// TestDiscoverAbsentTreeIsNotEmptyConfig: without a target tree (configfs not
// mounted, or target_core_mod not loaded) nothing is known. An empty config
// would say that nothing is configured.
func TestDiscoverAbsentTreeIsNotEmptyConfig(t *testing.T) {
	// A path that does not exist.
	m := New(configfs.New(filepath.Join(t.TempDir(), "no-such-tree")))
	if _, err := m.Discover(); !errors.Is(err, ErrNoLIOTree) {
		t.Fatalf("Discover on an absent tree = %v, want ErrNoLIOTree", err)
	}

	// A file.
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(configfs.New(f)).Discover(); !errors.Is(err, ErrNoLIOTree) {
		t.Fatalf("Discover on a non-directory = %v, want ErrNoLIOTree", err)
	}

	// An empty tree has an empty config.
	empty := t.TempDir()
	cfg, err := New(configfs.New(empty)).Discover()
	if err != nil {
		t.Fatalf("Discover on a present-but-empty tree: %v", err)
	}
	if len(cfg.Backstores) != 0 || len(cfg.Targets) != 0 {
		t.Fatalf("present-but-empty tree gave %+v, want an empty Config", cfg)
	}
}
