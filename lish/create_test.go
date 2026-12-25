package lish

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
)

// liveVol returns the files of a live fileio backstore.
func liveVol(name, serial string) map[string]string {
	dir := "core/fileio_0/" + name + "/"
	return map[string]string{
		dir + "enable":              "1",
		dir + "udev_path":           "/" + name,
		dir + "info":                "TCM FILEIO ID: 0  File: /" + name + "  Size: 4096  Mode: O_DSYNC",
		dir + "wwn/vpd_unit_serial": "T10 VPD Unit Serial Number: " + serial,
	}
}

// createTest is a tree where "create new <dev>" works, run from /backstores/fileio.
type createTest struct {
	*Shell
	out               strings.Builder
	root, dbRoot, dev string
}

// newCreateTest lays out the tree, with the files in live, and an empty directory for
// saved reservations.
func newCreateTest(t *testing.T, live map[string]string) *createTest {
	t.Helper()
	c := &createTest{root: t.TempDir(), dbRoot: t.TempDir(), dev: filepath.Join(t.TempDir(), "new.img")}
	if err := os.WriteFile(c.dev, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	fs := configfs.New(c.root)
	for _, hba := range []string{"fileio_0", "fileio_1"} {
		writeTree(t, c.root, map[string]string{
			"core/" + hba + "/new/info":                  "TCM FILEIO ID: 0  File: " + c.dev + "  Size: 4096  Mode: O_DSYNC",
			"core/" + hba + "/new/wwn/vpd_unit_serial":   "",
			"core/" + hba + "/new/attrib/force_pr_aptpl": "0",
		})
		// configfstest puts the files back when the backstore is created.
		if err := fs.Rmdir("core", hba, "new"); err != nil {
			t.Fatal(err)
		}
	}
	writeTree(t, c.root, live)
	writeTree(t, c.root, map[string]string{"dbroot": c.dbRoot})
	if err := os.Mkdir(filepath.Join(c.dbRoot, "pr"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := lio.New(fs)
	m.SetSavedReservations(func(b lio.Backstore) (lio.SavedReservations, error) {
		return lio.ReadSavedReservations(c.dbRoot, b.WWN)
	})
	c.Shell = NewShell(m, &c.out, nil)
	if err := c.Exec("cd /backstores/fileio"); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestCreateNeedsTheReservationDirectory: it may be on a disk that isn't mounted, and an
// empty one in its place says that nothing was reserved, on any volume.
func TestCreateNeedsTheReservationDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		live   map[string]string
		serial string
	}{
		"first backstore":     {nil, ""},
		"another is live":     {liveVol("old", "0123456789abcdef"), ""},
		"the serial is given": {nil, " wwn=1123456789abcdef"},
	} {
		c := newCreateTest(t, tc.live)
		pr, line := filepath.Join(c.dbRoot, "pr"), "create new "+c.dev+tc.serial
		if err := os.Remove(pr); err != nil {
			t.Fatal(err)
		}
		if err := c.Exec(line); err == nil || !strings.Contains(err.Error(), pr) || !strings.Contains(err.Error(), "mount") {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Stat(pr); !os.IsNotExist(err) {
			t.Errorf("%s: the directory was made: %v", name, err)
		}
		if ok, err := configfs.New(c.root).Exists("core", "fileio_0", "new"); ok || err != nil {
			t.Errorf("%s: the backstore was made: %v", name, err)
		}
		if err := os.Mkdir(pr, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := c.Exec(line); err != nil {
			t.Errorf("%s: once the directory is there: %v", name, err)
		}
	}
}

// TestCreateWithoutTheSynchronousFlag: not every filesystem has it, and the volume
// can still be used.
func TestCreateWithoutTheSynchronousFlag(t *testing.T) {
	c := newCreateTest(t, nil)
	// Its flag can't be set, unless this is root.
	if err := os.WriteFile(filepath.Join(c.dbRoot, "pr", "aptpl_x"), nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := lio.PrepareSavedDir(c.dbRoot); !errors.Is(err, lio.ErrNotSynchronous) {
		t.Skipf("the flag can be set: %v", err)
	}
	if err := c.Exec("create new " + c.dev); err != nil || !strings.Contains(c.out.String(), "WARNING: ") {
		t.Errorf("%v, output %q", err, c.out.String())
	}
	if ok, err := configfs.New(c.root).Exists("core", "fileio_0", "new"); !ok || err != nil {
		t.Errorf("the backstore was not created: %v", err)
	}
}

// serial returns the serial of the only backstore named "new".
func (c *createTest) serial(t *testing.T) string {
	t.Helper()
	cfg, err := c.m.Discover()
	if err != nil {
		t.Fatal(err)
	}
	b := findBackstore(&cfg, lio.FileIO, "new")
	if b == nil {
		t.Fatal("the backstore is not there")
	}
	return b.WWN
}

// TestCreateSerial: initiators take backstores with equal serials for one disk, and
// saved reservations go by it.
func TestCreateSerial(t *testing.T) {
	made := map[string]bool{"0123456789abcdef": true}
	for range 2 {
		c := newCreateTest(t, nil)
		if err := c.Exec("create new " + c.dev); err != nil {
			t.Fatal(err)
		}
		if got := c.serial(t); made[got] {
			t.Errorf("serial %q was used before", got)
		} else {
			made[got] = true
		}
	}

	const reserved = "PR_REG_START: 0\ninitiator_fabric=iSCSI\ninitiator_node=iqn.2026-01.example:i\nsa_res_key=43690\n" +
		"res_holder=1\nres_type=05\nres_scope=00\nres_all_tg_pt=0\nmapped_lun=0\n" +
		"target_fabric=iSCSI\ntarget_node=iqn.2026-01.example:t\ntpgt=1\nport_rtpi=1\ntarget_lun=0\nPR_REG_END: 0\n\x00"
	for _, tc := range []struct {
		operands, saved, want string // want is in the output or the error, empty if it is made
	}{
		{"wwn=0123456789abcdef", "", ""},
		{"4096 wwn=0123456789abcdef", "", ""},
		// It was reserved, and an unmapped backstore can't have the holder back.
		{"wwn=0123456789abcdef", reserved, "new is not exported"},
		// None of these may end up with a random one.
		{"wwn=", "", "16 lowercase hex digits"},
		{"wwn=0123456789ABCDEF", "", "16 lowercase hex digits"},
		{"4096 0123456789abcdef", "", "usage"},
		{"wwn=0123456789abcdef 4096", "", "usage"},
	} {
		c := newCreateTest(t, nil)
		if tc.saved != "" {
			if err := os.WriteFile(lio.APTPLPath(c.dbRoot, "0123456789abcdef"), []byte(tc.saved), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		err := c.Exec("create new " + c.dev + " " + tc.operands)
		if tc.want == "" {
			if err != nil || c.serial(t) != "0123456789abcdef" {
				t.Errorf("%s: %v, serial %q", tc.operands, err, c.serial(t))
			}
			continue
		}
		if err == nil || !strings.Contains(c.out.String()+err.Error(), tc.want) {
			t.Errorf("%s: %v, output %q, want %q", tc.operands, err, c.out.String(), tc.want)
		}
		if ok, err := configfs.New(c.root).Exists("core", "fileio_0", "new"); ok || err != nil {
			t.Errorf("%s: the backstore was created: %v", tc.operands, err)
		}
	}
}

// TestCreateForcesAPTPL: otherwise one host that registers without APTPL erases what
// was saved for all of them. It can be set, as can any attribute that is discovered.
func TestCreateForcesAPTPL(t *testing.T) {
	c := newCreateTest(t, nil)
	attrs := func() map[string]string {
		t.Helper()
		cfg, err := c.m.Discover()
		if err != nil {
			t.Fatal(err)
		}
		return findBackstore(&cfg, lio.FileIO, "new").Attributes
	}
	if err := c.Exec("create new " + c.dev); err != nil {
		t.Fatal(err)
	}
	if got := attrs()["force_pr_aptpl"]; got != "1" {
		t.Errorf("force_pr_aptpl=%q after create", got)
	}
	if err := c.Exec("cd new"); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec("set force_pr_aptpl 0"); err != nil || attrs()["force_pr_aptpl"] != "0" {
		t.Errorf("set: %v, attributes %v", err, attrs())
	}
	if err := c.ExecArgs([]string{"set", "revision", ""}); err == nil {
		t.Error("said that it set nothing")
	}
	if err := c.Exec("set emulate_dpo 1"); err == nil || !strings.Contains(err.Error(), "|force_pr_aptpl)") {
		t.Errorf("an attribute that isn't discovered: %v", err)
	}
}

// TestCreateRefusesAServedFile: a second serial for the same bytes is a second disk,
// which a reservation on the first doesn't protect.
func TestCreateRefusesAServedFile(t *testing.T) {
	dir := t.TempDir()
	served := filepath.Join(dir, "served")
	if err := os.WriteFile(served, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(served, filepath.Join(dir, "symlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(served, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	c := newCreateTest(t, liveVol("gone", "fedcba9876543210"))
	writeTree(t, c.root, map[string]string{
		"core/fileio_0/old/enable":              "1",
		"core/fileio_0/old/udev_path":           served,
		"core/fileio_0/old/info":                "TCM FILEIO ID: 0  File: " + served + "  Size: 4096  Mode: O_DSYNC",
		"core/fileio_0/old/wwn/vpd_unit_serial": "T10 VPD Unit Serial Number: 0123456789abcdef",
	})
	for _, name := range []string{"served", "symlink", "link"} {
		err := c.Exec("create new " + filepath.Join(dir, name))
		if err == nil || !strings.Contains(err.Error(), "fileio/old already serves") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := c.Exec("create new " + c.dev); err != nil {
		t.Errorf("a file of its own, with another backstore's missing: %v", err)
	}
}

// TestRefusedLiveTree: something else can make a backstore that lio refuses. No edit
// but the one that puts it right can go through, and the error has to say which.
func TestRefusedLiveTree(t *testing.T) {
	const advice = "refused before this command too"
	const tpg = "iscsi/iqn.2026-01.example:t/tpgt_1/"
	for name, exported := range map[string]bool{"in no LUN": false, "exported": true} {
		c := newCreateTest(t, liveVol("old", ""))
		// Its file is there, as set makes it again.
		old := filepath.Join(t.TempDir(), "old.img")
		if err := os.WriteFile(old, make([]byte, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
		writeTree(t, c.root, map[string]string{
			"core/fileio_0/old/udev_path": old,
			"core/fileio_0/old/info":      "TCM FILEIO ID: 0  File: " + old + "  Size: 4096  Mode: O_DSYNC",
		})
		if exported {
			writeTree(t, c.root, map[string]string{tpg + "enable": "0"})
			for _, d := range []string{"np", "acls", "lun/lun_0"} {
				if err := os.MkdirAll(filepath.Join(c.root, tpg, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(filepath.Join(c.root, "core/fileio_0/old"),
				filepath.Join(c.root, tpg, "lun/lun_0/old")); err != nil {
				t.Fatal(err)
			}
		}
		create := "create new " + c.dev
		if err := c.Exec(create); err == nil || !strings.Contains(err.Error(), "backstore/old") ||
			!strings.Contains(err.Error(), advice) {
			t.Errorf("%s: an unrelated edit: %v", name, err)
		}
		if err := c.Exec("cd old"); err != nil {
			t.Fatal(err)
		}
		err := c.Exec("set wwn 0123456789abcdef")
		if exported {
			if err == nil || !strings.Contains(err.Error(), advice) {
				t.Errorf("%s: set wwn: %v", name, err)
			}
			if err := c.Exec("cd /"); err != nil {
				t.Fatal(err)
			}
			if err := c.Exec("clear"); err != nil {
				t.Errorf("%s: clear: %v", name, err)
			}
		} else if err != nil {
			t.Errorf("%s: set wwn: %v", name, err)
		}
		if err := c.Exec("cd /backstores/fileio"); err != nil {
			t.Fatal(err)
		}
		if err := c.Exec(create); err != nil {
			t.Errorf("%s: once it is put right: %v", name, err)
		}
		// Now that nothing is wrong with the tree, a refusal is only the edit's fault.
		if err := c.Exec(create); err == nil || strings.Contains(err.Error(), advice) {
			t.Errorf("%s: a bad edit of a good tree: %v", name, err)
		}
	}
}

// TestSurplusOperandsAreRefused: what is ignored may have been meant to say which file,
// or that less is to go.
func TestSurplusOperandsAreRefused(t *testing.T) {
	const tpg = "iscsi/iqn.2026-01.example:t/tpgt_1/"
	c := newCreateTest(t, liveVol("old", "0123456789abcdef"))
	writeTree(t, c.root, map[string]string{
		tpg + "enable":                "1",
		tpg + "np/10.0.0.1:3260/iser": "0",
		tpg + "acls/iqn.2026-01.example:i/lun_0/write_protect": "0",
	})
	for from, to := range map[string]string{
		tpg + "lun/lun_0/x":                        "core/fileio_0/old",
		tpg + "acls/iqn.2026-01.example:i/lun_0/x": tpg + "lun/lun_0",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(c.root, from)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(c.root, to), filepath.Join(c.root, from)); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	for at, lines := range map[string][]string{
		"/": {"save " + file + " x", "saveconfig " + file + " x", "restore " + file + " x", "ls / x", "tree / x",
			"info / x", "cd / x", "pwd x", "help x", "exit x"},
		"/backstores/fileio/old":                                                   {"delete x"},
		"/iscsi/iqn.2026-01.example:t":                                             {"delete x"},
		"/iscsi/iqn.2026-01.example:t/tpg1":                                        {"enable x", "disable x"},
		"/iscsi/iqn.2026-01.example:t/tpg1/luns/lun0":                              {"delete x"},
		"/iscsi/iqn.2026-01.example:t/tpg1/portals/10.0.0.1:3260":                  {"delete x"},
		"/iscsi/iqn.2026-01.example:t/tpg1/acls/iqn.2026-01.example:i":             {"delete x"},
		"/iscsi/iqn.2026-01.example:t/tpg1/acls/iqn.2026-01.example:i/mapped_lun0": {"delete x"},
	} {
		for _, line := range lines {
			if err := c.Exec("cd " + at); err != nil {
				t.Fatal(err)
			}
			if err := c.Exec(line); err == nil || !strings.Contains(err.Error(), `doesn't take ["x"]`) {
				t.Errorf("%s: %s: %v", at, line, err)
			}
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("a refused save wrote its file: %v", err)
	}
	cfg, err := c.m.Discover()
	if err != nil || len(cfg.Backstores) != 1 || len(cfg.Targets) != 1 || !cfg.Targets[0].TPGs[0].Enable {
		t.Errorf("a refused command changed the tree: %+v, %v", cfg, err)
	}
}

// TestDeleteLeavesTheDeleted: the shell must not stay at a node that is gone.
func TestDeleteLeavesTheDeleted(t *testing.T) {
	c := newCreateTest(t, liveVol("old", "0123456789abcdef"))
	for _, line := range []string{"cd old", "delete"} {
		if err := c.Exec(line); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
	}
	if got := c.pathOf(c.cwd); got != "/backstores/fileio" {
		t.Errorf("at %s after delete", got)
	}
}

// TestUnsavedTPGAttribute: one that Discover doesn't read is applied, but is lost at
// the next restore, so set has to say so.
func TestUnsavedTPGAttribute(t *testing.T) {
	const tpg = "iscsi/iqn.2026-01.example:t/tpgt_1/"
	c := newCreateTest(t, nil)
	writeTree(t, c.root, map[string]string{
		tpg + "enable":                "0",
		tpg + "attrib/login_timeout":  "15",
		tpg + "attrib/something_else": "0",
	})
	for _, d := range []string{"np", "acls", "lun"} {
		if err := os.MkdirAll(filepath.Join(c.root, tpg, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Exec("cd /iscsi/iqn.2026-01.example:t/tpg1"); err != nil {
		t.Fatal(err)
	}
	for attr, warns := range map[string]bool{"login_timeout": false, "something_else": true} {
		c.out.Reset()
		if err := c.Exec("set " + attr + " 7"); err != nil {
			t.Errorf("%s: %v", attr, err)
		}
		if got := strings.Contains(c.out.String(), "WARNING: "+attr); got != warns {
			t.Errorf("%s: output %q", attr, c.out.String())
		}
		if v, err := os.ReadFile(filepath.Join(c.root, tpg, "attrib", attr)); strings.TrimSpace(string(v)) != "7" {
			t.Errorf("%s is %q, %v", attr, v, err)
		}
	}
	c.out.Reset()
	if err := c.Exec("set no_such_attr 7"); err == nil || strings.Contains(c.out.String(), "applies") {
		t.Errorf("a set that failed: %v, output %q", err, c.out.String())
	}
}
