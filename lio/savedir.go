package lio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// ErrNotSynchronous means that the kernel's changes to saved reservations can
// still be lost after it reported them done.
var ErrNotSynchronous = errors.New("saved SCSI-3 reservations are not written synchronously")

// PrepareSavedDir makes the directory under dbRoot where the kernel saves
// reservations, which the kernel doesn't make, and gives it and the files in it
// the synchronous flag (chattr +S), which new files inherit. It can be repeated.
//
// Make it only if nothing can have been saved, or if it is where it was: an empty
// directory says that nothing was reserved.
//
// The kernel doesn't sync what it saves. MEASURED: a PREEMPT AND ABORT answered
// with GOOD was undone by a crash of the target right after it, 3 times out of 3;
// with the flag it was kept, 5 out of 5. Not every filesystem has the flag. If it
// can't be set, the directory is still usable, and the error is
// ErrNotSynchronous.
func PrepareSavedDir(dbRoot string) error {
	dir := filepath.Dir(APTPLPath(dbRoot, ""))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Before the list, so that a file that isn't in it has the flag too.
	unset := setSynchronous(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "aptpl_") {
			continue
		}
		if err := setSynchronous(filepath.Join(dir, e.Name())); err != nil && !os.IsNotExist(err) && unset == nil {
			unset = err
		}
	}
	if unset != nil {
		return fmt.Errorf("%w: %w", ErrNotSynchronous, unset)
	}
	return nil
}

// From linux/fs.h, as most architectures encode them. Others answer ENOTTY.
const (
	fsIocGetFlags = 0x80006601 | unsafe.Sizeof(uintptr(0))<<16
	fsIocSetFlags = 0x40006602 | unsafe.Sizeof(uintptr(0))<<16
	fsSyncFl      = 0x8
)

func setSynchronous(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	flags, err := inodeFlags(f)
	if err == nil && flags&fsSyncFl == 0 {
		flags |= fsSyncFl
		err = ioctl(f, fsIocSetFlags, &flags)
	}
	if err != nil {
		return &os.PathError{Op: "set the synchronous flag of", Path: path, Err: err}
	}
	return nil
}

func inodeFlags(f *os.File) (flags uint32, err error) {
	err = ioctl(f, fsIocGetFlags, &flags)
	return flags, err
}

func ioctl(f *os.File, req uintptr, arg *uint32) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, uintptr(unsafe.Pointer(arg))); e != 0 {
		return e
	}
	return nil
}
