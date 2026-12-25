package lio

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// stageExportedFleet builds n enabled backstores with the given live attribute
// value, each mapped once in a single TPG.
func stageExportedFleet(t *testing.T, n int, liveVal string) (*configfs.FS, []Backstore) {
	t.Helper()
	root := t.TempDir()
	fs := configfs.New(root)
	const iqn = "iqn.2026-01.dev.glitr:t"

	out := make([]Backstore, 0, n)
	for i := range n {
		b := testBackstore()
		b.HBA = i
		b.Name = "vol_" + strconv.Itoa(i)
		b.Dev = "/tmp/" + b.Name + ".img"
		b.Attributes = map[string]string{"optimal_sectors": "0"}
		stageBackstoreDir(t, root, b)
		for _, kv := range [][2]string{{"1", "enable"}, {b.Dev, "udev_path"}} {
			if err := stageAttr(fs, kv[0], append(b.objPath(), kv[1])...); err != nil {
				t.Fatal(err)
			}
		}
		if err := stageAttr(fs, liveVal, append(b.objPath(), "attrib", "optimal_sectors")...); err != nil {
			t.Fatal(err)
		}
		lun := []string{"iscsi", iqn, "tpgt_1", "lun", "lun_" + strconv.Itoa(i)}
		if err := os.MkdirAll(fs.Path(lun...), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := fs.Symlink(fs.Path(b.objPath()...), append(lun, "link")...); err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return fs, out
}

// TestVerifyDriftScalesLinearly: VerifyDrift must read the LUNs of the fabric
// once, not once per backstore.
//
// It counts allocations, which every directory read and readlink makes, as they
// don't depend on the load of the machine. Twice the backstores take twice as
// many with one walk (measured 2.04) and four times as many with a walk per
// backstore (3.93).
func TestVerifyDriftScalesLinearly(t *testing.T) {
	// allocsFor returns the allocations of one VerifyDrift over n exported
	// backstores that all drift.
	allocsFor := func(n int) float64 {
		fs, bs := stageExportedFleet(t, n, "16384") // live != desired: all drift
		cfg := Config{Backstores: bs}
		m := &Manager{fs: fs}
		// The first call checks the fixture, and is not measured.
		if d := m.VerifyDrift(cfg); len(d) != n {
			t.Fatalf("n=%d: drift = %d entries, want %d", n, len(d), n)
		}
		return testing.AllocsPerRun(3, func() { m.VerifyDrift(cfg) })
	}

	small := allocsFor(150)
	large := allocsFor(300)
	if small == 0 {
		t.Fatal("VerifyDrift allocated nothing, so this test is measuring the " +
			"wrong thing -- it cannot walk a fabric without allocating")
	}

	ratio := large / small
	if ratio > 2.5 {
		t.Errorf("doubling the fleet multiplied VerifyDrift's allocations by %.2fx "+
			"(%.0f -> %.0f); linear is ~2x and quadratic is ~4x, so the "+
			"per-backstore fabric walk has come back", ratio, small, large)
	}
	t.Logf("allocations %.0f -> %.0f (%.2fx)", small, large, ratio)
}

// TestVerifyDriftReportsUnreadableRatherThanConverged: an attribute that can't
// be read is not known to agree.
func TestVerifyDriftReportsUnreadableRatherThanConverged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs to run unprivileged: the read failure is injected via file mode")
	}
	fs, bs := stageExportedFleet(t, 1, "0") // live == desired: would report clean
	b := bs[0]

	if d := (&Manager{fs: fs}).VerifyDrift(Config{Backstores: bs}); len(d) != 0 {
		t.Fatalf("fixture check: an agreeing attribute must not be drift, got %v", d)
	}

	attr := filepath.Join(fs.Path(b.objPath()...), "attrib", "optimal_sectors")
	if err := os.Chmod(attr, 0o000); err != nil {
		t.Fatal(err)
	}

	drift := (&Manager{fs: fs}).VerifyDrift(Config{Backstores: bs})
	if len(drift) != 1 {
		t.Fatalf("an unreadable attribute must be REPORTED, not silently treated as "+
			"converged: drift = %v", drift)
	}
	d := drift[0]
	if d.Err == nil {
		t.Fatalf("drift must carry the read error so a caller can tell 'differs' from "+
			"'could not tell'; got %+v", d)
	}
	if s := d.String(); !strings.Contains(s, "UNKNOWN") {
		t.Errorf("operator message must say the answer is unknown, got %q", s)
	}
	if d.Live != "" {
		t.Errorf("Live must be empty when unreadable -- a value here would be cached by "+
			"the applied view as though it had been observed; got %q", d.Live)
	}
}

// A write-cache attribute that matches the config is still untrue if the
// backing mode disagrees, and unproven if the mode cannot be read. The live value
// is what was read, not what the mode implies.
func TestVerifyDriftJudgesTheWriteCacheByTheBackingMode(t *testing.T) {
	for _, tc := range []struct{ mode, live, reported, says string }{
		{"DirectIO", "0", "", "UNKNOWN"},
		{"Buffered-WCE", "0", "0", "there is no cache (emulate_write_cache is 0), as desired, but that is untrue"},
		{"Buffered-WCE", "1", "1", "there is a volatile cache (emulate_write_cache is 1), but 0 is the desired value"},
		{"O_DSYNC", "1", "1", "there is a volatile cache (emulate_write_cache is 1), but 0 is the desired value"},
	} {
		fs, b := stageLiveBackstore(t, tc.mode)
		b.Attributes = map[string]string{"emulate_write_cache": "0"}
		if err := stageAttr(fs, tc.live, append(b.objPath(), "attrib", "emulate_write_cache")...); err != nil {
			t.Fatal(err)
		}
		lun := lunPath("iqn.2026-01.dev.glitr:t", 1, 0)
		if err := os.MkdirAll(fs.Path(lun...), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := fs.Symlink(fs.Path(b.objPath()...), append(lun, "link")...); err != nil {
			t.Fatal(err)
		}

		drift := New(fs).VerifyDrift(Config{Backstores: []Backstore{b}})
		if len(drift) != 1 || drift[0].Live != tc.reported || !strings.Contains(drift[0].String(), tc.says) {
			t.Errorf("mode %s, live %s: drift = %v, want one entry with live %q, saying %q",
				tc.mode, tc.live, drift, tc.reported, tc.says)
		}
	}
}

// TestVerifyDriftSkipsAbsentObjects: a backstore that is not there yet has not
// drifted.
func TestVerifyDriftSkipsAbsentObjects(t *testing.T) {
	fs := configfs.New(t.TempDir())
	b := testBackstore()
	b.Attributes = map[string]string{"optimal_sectors": "0"}
	if d := (&Manager{fs: fs}).VerifyDrift(Config{Backstores: []Backstore{b}}); len(d) != 0 {
		t.Errorf("an absent backstore is not a standing condition, got %v", d)
	}
}
