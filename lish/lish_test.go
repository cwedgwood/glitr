package lish

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
	_ "github.com/cwedgwood/glitr/lio/configfs/configfstest"
)

func TestWwidOf(t *testing.T) {
	if got := wwidOf("0011223344556677"); got != "0x60014050011223344556677000000000" {
		t.Fatalf("wwidOf = %q", got)
	}
	if len("0x60014050011223344556677000000000") != 2+32 {
		t.Fatal("wwid not 32 hex")
	}
	if got := wwidOf("short"); got != "" {
		t.Fatalf("wwidOf(short) = %q; want empty", got)
	}
}

func TestFreeHBA(t *testing.T) {
	cfg := &lio.Config{Backstores: []lio.Backstore{{HBA: 0}, {HBA: 2}}}
	if got := freeHBA(cfg); got != 1 {
		t.Fatalf("freeHBA = %d; want 1 (lowest free)", got)
	}
	cfg = &lio.Config{Backstores: []lio.Backstore{{HBA: 0}, {HBA: 1}}}
	if got := freeHBA(cfg); got != 2 {
		t.Fatalf("freeHBA = %d; want 2", got)
	}
}

func TestTargetIdx(t *testing.T) {
	cfg := &lio.Config{Targets: []lio.Target{{IQN: "a"}, {IQN: "b"}}}
	if targetIdx(cfg, "b") != 1 || targetIdx(cfg, "x") != -1 {
		t.Fatal("targetIdx wrong")
	}
}

// TestParsePortal: a port typed with the address used to be replaced by 3260.
func TestParsePortal(t *testing.T) {
	for _, tc := range []struct {
		args string
		want string // empty for an error
	}{
		{"10.0.0.1", "10.0.0.1:3260"},
		{"10.0.0.1:3261", "10.0.0.1:3261"},
		{"10.0.0.1 3261", "10.0.0.1:3261"},
		{"[fd00::1]:3261", "[fd00::1]:3261"},
		{"10.0.0.1:3261 3262", ""},
		{"10.0.0.1:notaport", ""},
		{"10.0.0.1 3261 extra", ""},
		{"", ""},
	} {
		p, err := parsePortal(strings.Fields(tc.args))
		if (err != nil) != (tc.want == "") || err == nil && p.String() != tc.want {
			t.Errorf("%q: got %s, %v, want %q", tc.args, p, err, tc.want)
		}
	}
}

// TestParentRoundTrip checks that parentOf/pathOf reconstruct a stable path
// for representative deep nodes (no kernel needed).
func TestParentPath(t *testing.T) {
	s := &Shell{cwd: rootNode()}
	ml := &Node{kind: kMappedLUN, name: "mapped_lun0", iqn: "iqn.x:t", tag: 1, initiator: "iqn.x:i", index: 0}
	got := s.pathOf(ml)
	want := "/iscsi/iqn.x:t/tpg1/acls/iqn.x:i/mapped_lun0"
	if got != want {
		t.Fatalf("pathOf = %q; want %q", got, want)
	}
}

// writeTree lays out files under a fake configfs root.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, val := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(val), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestUnappliedSettingIsNotSuccess: the kernel refuses some settings on a live
// volume and Sync reports that without an error, so an edit has to look.
func TestUnappliedSettingIsNotSuccess(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"core/fileio_0/vol/enable":                     "1",
		"core/fileio_0/vol/udev_path":                  "/x.img",
		"core/fileio_0/vol/info":                       "TCM FILEIO ID: 0  File: /x.img  Size: 4096  Mode: O_DSYNC",
		"core/fileio_0/vol/wwn/vpd_unit_serial":        "T10 VPD Unit Serial Number: 0123456789abcdef",
		"core/fileio_0/vol/wwn/revision":               "1.0",
		"core/fileio_0/vol/attrib/emulate_write_cache": "1",
	})
	var out strings.Builder
	sh := NewShell(lio.New(configfs.New(root)), &out, nil)
	if err := sh.Exec("cd /backstores/fileio/vol"); err != nil {
		t.Fatal(err)
	}
	if err := sh.Exec("set revision 2.0"); err == nil || !strings.Contains(out.String(), "emulate_write_cache") {
		t.Errorf("err=%v, output %q", err, out.String())
	}
}

func TestPrintReport(t *testing.T) {
	unbound := lio.Report{APTPLUnbound: []string{"vol: iqn.x:i"}}
	for name, tc := range map[string]struct {
		done string
		rep  lio.Report
		err  error
		fail bool
		want string
	}{
		"whole configuration, unfenced": {"restored", unbound, nil, true, "iqn.x:i"},
		"one edit, already unfenced":    {"", unbound, nil, false, "iqn.x:i"},
		"one edit, held":                {"", lio.Report{Held: []lio.HeldBackstore{{Name: "vol", Reason: "gone"}}}, nil, true, "vol is not exported"},
		"whole configuration, held":     {"restored", lio.Report{Held: []lio.HeldBackstore{{Name: "vol", Reason: "gone"}}}, nil, true, "vol is not exported"},
		"whole configuration, drifted":  {"restored", lio.Report{Drift: []lio.AttrDrift{{Attr: "queue_depth"}}}, nil, true, "queue_depth"},
		"held, then stopped":            {"applied", lio.Report{Held: []lio.HeldBackstore{{Name: "vol", Reason: "gone"}}}, errors.New("no"), true, "vol is not exported"},
		"stopped part way":              {"applied", lio.Report{Changes: []string{"made a"}}, errors.New("no"), true, "made a"},
		"clean":                         {"applied", lio.Report{Changes: []string{"made a"}}, nil, false, "applied (1 changes)"},
	} {
		var out strings.Builder
		err := PrintReport(&out, tc.done, tc.rep, tc.err)
		if (err != nil) != tc.fail || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: err=%v, output %q", name, err, out.String())
		}
		if tc.fail && tc.done != "" && strings.Contains(out.String(), tc.done+" (") {
			t.Errorf("%s: it says %q, but failed: %q", name, tc.done, out.String())
		}
	}
}

// TestClearRefusesAPath: clear has no scope, so one that names a path must not
// take down the rest of the host.
func TestClearRefusesAPath(t *testing.T) {
	root := t.TempDir()
	tpg := filepath.Join(root, "iscsi", "iqn.2026-01.dev.glitr:t", "tpgt_1")
	portal := filepath.Join(tpg, "np", "10.0.0.1:3260")
	for _, dir := range []string{portal, filepath.Join(tpg, "lun"), filepath.Join(tpg, "acls")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tpg, "enable"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := NewShell(lio.New(configfs.New(root)), io.Discard, nil)
	for _, line := range []string{"clear /iscsi", "clearconfig /iscsi", "cd /iscsi", "clear"} {
		if err := sh.Exec(line); (err != nil) != strings.HasPrefix(line, "clear") {
			t.Errorf("%q: %v", line, err)
		}
	}
	if _, err := os.Stat(portal); err != nil {
		t.Errorf("a refused clear removed something: %v", err)
	}
}

// TestCreateRefusesWhatIsThere: Sync takes the edited configuration as it is, so a
// second object of one name must fail there, and not replace or join the first.
func TestCreateRefusesWhatIsThere(t *testing.T) {
	const tpg = "iscsi/iqn.2026-01.example:t/tpgt_1/"
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"core/fileio_0/vol/enable":                             "1",
		"core/fileio_0/vol/udev_path":                          "/x.img",
		"core/fileio_0/vol/info":                               "TCM FILEIO ID: 0  File: /x.img  Size: 4096  Mode: O_DSYNC",
		"core/fileio_0/vol/wwn/vpd_unit_serial":                "T10 VPD Unit Serial Number: 0123456789abcdef",
		tpg + "enable":                                         "0",
		tpg + "np/10.0.0.1:3260/iser":                          "0",
		tpg + "acls/iqn.2026-01.example:i/lun_0/write_protect": "0",
	})
	link := func(to, from string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, from)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, to), filepath.Join(root, from)); err != nil {
			t.Fatal(err)
		}
	}
	link("core/fileio_0/vol", tpg+"lun/lun_0/x")
	link(tpg+"lun/lun_0", tpg+"acls/iqn.2026-01.example:i/lun_0/x")
	writeTree(t, root, map[string]string{"dbroot": t.TempDir()})
	for at, verb := range map[string]string{
		"/backstores/iblock":                                           "create vol /y",
		"/iscsi":                                                       "create iqn.2026-01.example:t",
		"/iscsi/iqn.2026-01.example:t/tpg1/luns":                       "create 0 vol",
		"/iscsi/iqn.2026-01.example:t/tpg1/acls":                       "create iqn.2026-01.example:i",
		"/iscsi/iqn.2026-01.example:t/tpg1/portals":                    "create ::ffff:10.0.0.1",
		"/iscsi/iqn.2026-01.example:t/tpg1/acls/iqn.2026-01.example:i": "map 0 0 ro",
	} {
		var out strings.Builder
		sh := NewShell(lio.New(configfs.New(root)), &out, nil)
		if err := sh.Exec("cd " + at); err != nil {
			t.Fatal(err)
		}
		if err := sh.Exec(verb); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("%s: %s: %v, output %q", at, verb, err, out.String())
		}
	}
}
