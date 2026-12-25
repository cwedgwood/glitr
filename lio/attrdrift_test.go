package lio

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// stageDriftBackstore builds an enabled backstore with a managed attribute that
// differs from the desired value and can't be written.
//
// The file is read-only, so the write fails with EACCES and not with the EINVAL
// of an exported device, which only a kernel gives.
func stageDriftBackstore(t *testing.T, exported bool) (*configfs.FS, Backstore) {
	t.Helper()
	if os.Geteuid() == 0 {
		// Root can write a file of mode 0444.
		t.Skip("needs to run unprivileged: the refusal is injected via file mode")
	}
	root := t.TempDir()
	b := testBackstore()
	b.Attributes = map[string]string{"optimal_sectors": "0"}
	stageBackstoreDir(t, root, b)
	fs := configfs.New(root)

	for _, kv := range [][2]string{
		{"1", "enable"},
		{b.Dev, "udev_path"},
	} {
		if err := stageAttr(fs, kv[0], append(b.objPath(), kv[1])...); err != nil {
			t.Fatal(err)
		}
	}
	if exported {
		// A backstore is exported if a TPG LUN links to it. The kernel's own
		// export_count is not in configfs.
		lun := []string{"iscsi", "iqn.2026-01.dev.glitr:t", "tpgt_1", "lun", "lun_0"}
		if err := os.MkdirAll(fs.Path(lun...), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := fs.Symlink(fs.Path(b.objPath()...), append(lun, "link")...); err != nil {
			t.Fatal(err)
		}
	}
	if err := stageAttr(fs, "TCM FILEIO ID: 0  File: "+b.Dev+"  Size: 1048576  Mode: O_DSYNC",
		append(b.objPath(), "info")...); err != nil {
		t.Fatal(err)
	}

	attr := filepath.Join(append([]string{root}, append(b.objPath(), "attrib", "optimal_sectors")...)...)
	if err := os.WriteFile(attr, []byte("16384\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(attr, 0o444); err != nil {
		t.Fatal(err)
	}
	return fs, b
}

// TestAttrWriteFailureIsFatalWhenNotExported: the kernel refuses these writes
// only while the device is exported. Any other failure must stop the pass, or
// the device would be mapped with the wrong geometry.
func TestAttrWriteFailureIsFatalWhenNotExported(t *testing.T) {
	fs, b := stageDriftBackstore(t, false)

	_, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("an attribute write that fails while the backstore is NOT exported must be " +
			"fatal: the kernel would have accepted it, so the failure is a real fault and " +
			"skipping it declares a convergence that did not happen")
	}
	if !strings.Contains(err.Error(), "optimal_sectors") {
		t.Errorf("error must name the attribute, got %v", err)
	}
}

// TestAttrWriteFailureIsFatalWhenNotEINVAL: also while the device is exported,
// only EINVAL means that the attribute can't change. A missing or unwritable
// attribute is a different fault.
func TestAttrWriteFailureIsFatalWhenNotEINVAL(t *testing.T) {
	fs, b := stageDriftBackstore(t, true)

	_, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("only EINVAL means immutable-while-exported; a permission error must stay " +
			"fatal rather than being narrated as immutability")
	}
}

// TestDriftIsReportedSeparatelyFromChanges: a change is an event, while drift
// lasts until the device is made again.
func TestDriftIsReportedSeparatelyFromChanges(t *testing.T) {
	a := &applyCtx{}
	b := testBackstore()
	a.driftNote(b, "optimal_sectors", "16384", "0")
	a.driftNote(b, "block_size", "512", "4096")

	if len(a.changes) != 0 {
		t.Errorf("drift must not be filed as a change, got %q", a.changes)
	}
	if len(a.drift) != 2 {
		t.Fatalf("want 2 drift entries, got %q", a.drift)
	}
	if !strings.Contains(a.drift[0].String(), "optimal_sectors") || !strings.Contains(a.drift[0].String(), "immutable") {
		t.Errorf("optimal_sectors drift = %q", a.drift[0])
	}
	// Initiators see another geometry than the config says, so the report must
	// say more than for other attributes.
	if !strings.Contains(a.drift[1].String(), "GEOMETRY MISMATCH") {
		t.Errorf("block_size drift must be escalated over other attributes, got %q", a.drift[1])
	}
}

// TestExported: the kernel refuses attribute writes by the device's export_count,
// which is not in configfs (measured on Azure Linux 3.0, kernel 6.6.144.1). A TPG
// LUN that links to the backstore is what raises it.
func TestExported(t *testing.T) {
	for _, want := range []bool{false, true} {
		fs, b := stageDriftBackstore(t, want)
		a := &applyCtx{fs: fs}
		if got, err := a.exported(b); err != nil || got != want {
			t.Errorf("exported = %v, %v, want %v", got, err, want)
		}
	}
}

// TestImmutableWhileExportedToleratesEINVALOnAnExportedObject checks the
// predicate with a made-up error, as a plain directory never returns EINVAL.
func TestImmutableWhileExportedToleratesEINVALOnAnExportedObject(t *testing.T) {
	fs, b := stageDriftBackstore(t, true)
	a := &applyCtx{fs: fs}

	einval := &os.PathError{Op: "write", Path: "attrib/optimal_sectors", Err: syscall.EINVAL}
	if !a.immutableWhileExported(b, einval) {
		t.Error("EINVAL on an exported backstore is the one failure to tolerate")
	}
	// Neither of these is tolerated.
	eacces := &os.PathError{Op: "write", Path: "attrib/optimal_sectors", Err: syscall.EACCES}
	if a.immutableWhileExported(b, eacces) {
		t.Error("EACCES is not immutability")
	}
	fsUnexported, bUnexported := stageDriftBackstore(t, false)
	aUnexported := &applyCtx{fs: fsUnexported}
	if aUnexported.immutableWhileExported(bUnexported, einval) {
		t.Error("EINVAL on an UNEXPORTED backstore is a real fault: the kernel would have " +
			"accepted the write")
	}
}

// TestVerifyDriftSeesDriftApplyDeltaWouldNotReport: ApplyDelta reports drift
// only for the backstores in the delta, VerifyDrift for all of them.
func TestVerifyDriftSeesDriftApplyDeltaWouldNotReport(t *testing.T) {
	fs, b := stageDriftBackstore(t, true)
	// Live value differs from desired, and the object is exported.
	drift := New(fs).VerifyDrift(Config{Backstores: []Backstore{b}})
	if len(drift) != 1 {
		t.Fatalf("want the drifted attribute reported by a read-only walk, got %q", drift)
	}
	if !strings.Contains(drift[0].String(), "optimal_sectors") {
		t.Errorf("drift = %q", drift[0])
	}

	// While it is not exported the next pass can write it, so that is not
	// drift.
	fs2, b2 := stageDriftBackstore(t, false)
	if d := New(fs2).VerifyDrift(Config{Backstores: []Backstore{b2}}); len(d) != 0 {
		t.Errorf("an unexported mismatch is not standing drift, got %q", d)
	}
}

// TestUnreadableEnableIsNotTreatedAsNotEnabled: creating a backstore writes its
// size, which must not happen to one that may be in use. A missing enable
// attribute means that nothing is enabled.
func TestUnreadableEnableIsNotTreatedAsNotEnabled(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	fs := configfs.New(root)

	// Absent: the object dir exists but has no enable attribute.
	if _, err := New(fs).Apply(Config{Backstores: []Backstore{b}}); err == nil {
		t.Log("absent enable proceeded to create, as it must")
	} else if strings.Contains(err.Error(), "enable state could not be read") {
		t.Errorf("an ABSENT enable must not be reported as unreadable: %v", err)
	}

	// Unreadable: the attribute exists but can't be opened. The predicate is
	// checked by itself, as a pass that got beyond it would fail on another
	// read.
	if os.Geteuid() == 0 {
		t.Skip("running as root: mode 0000 is still readable, so this cannot be tested")
	}
	p := filepath.Join(append(append([]string{root}, b.objPath()...), "enable")...)
	if err := os.WriteFile(p, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// WriteFile applies its mode only to a file that it creates.
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	_, rerr := fs.ReadAttr(append(b.objPath(), "enable")...)
	if rerr == nil {
		t.Fatal("the fixture did not make enable unreadable, so this proves nothing")
	}
	if os.IsNotExist(rerr) {
		t.Fatalf("the fixture made enable ABSENT, not unreadable: %v", rerr)
	}
	// ensureBackstore must refuse on this error.
	_, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("an unreadable enable must refuse the apply, not fall through to create " +
			"against an object that may be live and exported")
	}
	if !strings.Contains(err.Error(), "enable state could not be read") {
		t.Errorf("the error must name what could not be determined, got: %v", err)
	}
}

func TestForcePRAPTPL(t *testing.T) {
	fs, b := stageLiveBackstore(t, "O_DSYNC")
	attr := append(b.objPath(), "attrib", "force_pr_aptpl")
	if err := stageAttr(fs, "0", attr...); err != nil {
		t.Fatal(err)
	}
	b.Attributes = map[string]string{"force_pr_aptpl": "1"}
	m := New(fs)
	if _, err := m.Apply(Config{Backstores: []Backstore{b}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := m.Discover()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Backstores[0].Attributes["force_pr_aptpl"]; got != "1" {
		t.Errorf("read back as %q", got)
	}
}
