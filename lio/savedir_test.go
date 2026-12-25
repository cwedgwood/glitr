package lio

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestPrepareSavedDir needs a filesystem with the flag, such as ext4, under
// TMPDIR.
func TestPrepareSavedDir(t *testing.T) {
	root := t.TempDir()
	old := APTPLPath(root, "0123456789abcdef")
	stage := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("No Registrations or Reservations\n\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := PrepareSavedDir(root); err != nil && !errors.Is(err, ErrNotSynchronous) {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Dir(old)); err != nil { // it was made
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	stage(old)
	err := PrepareSavedDir(root)
	if _, rerr := ReadSavedReservations(root, "0123456789abcdef"); rerr != nil {
		t.Fatal(rerr)
	}
	if errors.Is(err, syscall.EOPNOTSUPP) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	later := APTPLPath(root, "fedcba9876543210")
	stage(later)
	for _, p := range []string{filepath.Dir(old), old, later} {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if flags, err := inodeFlags(f); err != nil || flags&fsSyncFl == 0 {
			t.Errorf("%s has flags %#x, %v", p, flags, err)
		}
	}
	if err := PrepareSavedDir(filepath.Join(old, "file")); err == nil || errors.Is(err, ErrNotSynchronous) {
		t.Errorf("under a file it gave %v", err)
	}
}
