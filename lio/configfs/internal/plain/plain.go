// Package plain holds what package configfs changes the tree with, for package
// configfstest to replace.
package plain

import (
	"os"
	"syscall"
)

var (
	// Open opens an attribute to write it. Not O_CREATE: configfs can't create an
	// attribute, and refuses to with EACCES (linux v6.6 fs/namei.c lookup_open)
	// where a missing one should be ENOENT.
	Open    = func(path string) (*os.File, error) { return os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0) }
	Mkdir   = func(path string) error { return os.Mkdir(path, 0o755) }
	Symlink = os.Symlink
	// Rmdir and Unlink get the root too, to find what links to path.
	Rmdir  = func(root, path string) error { return syscall.Rmdir(path) }
	Unlink = func(root, path string) error { return syscall.Unlink(path) }
)
