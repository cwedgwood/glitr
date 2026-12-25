package configfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Rmdir and Unlink each refuse what the other removes, so that a mix-up is an error
// and not an unmapped LUN.

func TestRmdirRefusesASymlink(t *testing.T) {
	root := t.TempDir()
	fs := New(root)
	target := filepath.Join(root, "backstore")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "lun_link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	err := fs.Rmdir("lun_link")
	if err == nil {
		t.Fatal("Rmdir removed a SYMLINK and reported success. On a real target that " +
			"is a LUN's backstore link, so the call would have unmapped storage from a " +
			"live initiator while claiming to have destroyed an object")
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("expected ENOTDIR, got %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("the symlink must still be there after a refused Rmdir: %v", err)
	}
}

func TestUnlinkRefusesADirectory(t *testing.T) {
	root := t.TempDir()
	fs := New(root)
	if err := os.Mkdir(filepath.Join(root, "obj"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := fs.Unlink("obj")
	if err == nil {
		t.Fatal("Unlink removed an object DIRECTORY. Destroying a kernel object is a " +
			"different act from unmapping a link, and must go through Rmdir")
	}
	if !errors.Is(err, syscall.EISDIR) && !errors.Is(err, syscall.EPERM) {
		t.Errorf("expected EISDIR (or EPERM, which some kernels return), got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "obj")); err != nil {
		t.Errorf("the directory must survive a refused Unlink: %v", err)
	}
}

func TestRmdirAndUnlinkDoTheirOwnJob(t *testing.T) {
	root := t.TempDir()
	fs := New(root)
	if err := os.Mkdir(filepath.Join(root, "obj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "obj"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := fs.Unlink("link"); err != nil {
		t.Errorf("Unlink must remove a symlink: %v", err)
	}
	if err := fs.Rmdir("obj"); err != nil {
		t.Errorf("Rmdir must remove an empty object directory: %v", err)
	}
}

func TestRemovalOfSomethingAlreadyGoneIsNotAnError(t *testing.T) {
	fs := New(t.TempDir())
	if err := fs.Rmdir("never-existed"); err != nil {
		t.Errorf("Rmdir of an absent path must succeed: %v", err)
	}
	if err := fs.Unlink("never-existed"); err != nil {
		t.Errorf("Unlink of an absent path must succeed: %v", err)
	}
}

func TestRmdirRefusesANonEmptyDirectory(t *testing.T) {
	root := t.TempDir()
	fs := New(root)
	if err := os.MkdirAll(filepath.Join(root, "obj", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := fs.Rmdir("obj")
	if err == nil {
		t.Fatal("Rmdir removed a directory that still had children")
	}
	if !errors.Is(err, syscall.ENOTEMPTY) {
		t.Errorf("expected ENOTEMPTY, got %v", err)
	}
}
