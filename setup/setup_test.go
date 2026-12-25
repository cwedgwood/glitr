package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
)

// TestPrepareReservations: without the directory reservations are not saved. A
// filesystem without the synchronous flag, as tmpfs, only deserves a warning.
func TestPrepareReservations(t *testing.T) {
	target := t.TempDir()
	var out strings.Builder
	step := func(format string, a ...any) { fmt.Fprintf(&out, format+"\n", a...) }
	m := lio.New(configfs.New(target))
	if err := prepareReservations(step, m, true); err == nil {
		t.Error("guessed where the kernel saves reservations")
	}

	dirs := []string{t.TempDir()}
	if shm, err := os.MkdirTemp("/dev/shm", "glitr-setup-"); err == nil {
		t.Cleanup(func() { os.RemoveAll(shm) })
		dirs = append(dirs, shm)
	}
	for _, dir := range dirs {
		dbRoot := filepath.Join(dir, "target")
		if err := os.WriteFile(filepath.Join(target, "dbroot"), []byte(dbRoot+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := prepareReservations(step, m, false); err == nil {
			t.Errorf("%s: lost reservations were taken for none", dir)
		}
		if err := prepareReservations(step, m, true); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
		if fi, err := os.Stat(filepath.Join(dbRoot, "pr")); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", dir, err)
		}
		if err := prepareReservations(step, m, false); err != nil {
			t.Errorf("%s, again: %v", dir, err)
		}
		unset := errors.Is(lio.PrepareSavedDir(dbRoot), lio.ErrNotSynchronous)
		t.Logf("%s: synchronous flag missing: %v", dir, unset)
		if strings.Contains(out.String(), "WARNING") != unset {
			t.Errorf("%s: flag missing %v, but setup said %q", dir, unset, out.String())
		}
	}

	if err := os.WriteFile(filepath.Join(target, "dbroot"), []byte("/dev/null\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareReservations(step, m, true); err == nil {
		t.Error("went on without a directory for reservations")
	}
}
