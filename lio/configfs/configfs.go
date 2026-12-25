// Package configfs reads and writes the kernel's configfs filesystem. It knows
// nothing of what the objects in it are.
//
// What every caller has to live with:
//
//   - Nothing here can be cancelled. An operation can block in the kernel, as
//     removing a LUN does until its I/O is done, and so blocks its caller and
//     whatever lock that holds.
//   - Nothing here is stored. The tree is the kernel's own state, empty at each
//     boot. What the kernel refuses to change on a live object is still gone once
//     the object is removed and made again.
//
// Each part of a path has to be one segment. An operation refuses a part that is
// empty, "." or "..", or that has a "/" in it, so that a name from outside can't
// lead out of Root.
package configfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/cwedgwood/glitr/lio/configfs/internal/plain"
)

// DefaultRoot is the mount point of the LIO target configfs subtree.
const DefaultRoot = "/sys/kernel/config/target"

// FS is a configfs directory. Paths are given in parts, relative to Root, which has
// to be absolute.
type FS struct {
	Root string
}

// New returns an FS rooted at root.
func New(root string) *FS { return &FS{Root: root} }

// Default returns an FS rooted at DefaultRoot.
func Default() *FS { return &FS{Root: DefaultRoot} }

// Path returns the absolute path of parts, which it doesn't check.
func (f *FS) Path(parts ...string) string {
	return filepath.Join(append([]string{f.Root}, parts...)...)
}

// safePath returns the path of parts once it has checked them.
func (f *FS) safePath(parts ...string) (string, error) {
	if !filepath.IsAbs(f.Root) { // paths would follow the working directory
		return "", fmt.Errorf("configfs: Root %q is not an absolute path", f.Root)
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.Contains(p, "/") {
			return "", fmt.Errorf("configfs: invalid path component %q (must be a single non-empty segment: no '/', not '.'/'..')", p)
		}
	}
	return f.Path(parts...), nil
}

// Exists reports whether the path exists (dir, file or symlink).
func (f *FS) Exists(parts ...string) (bool, error) {
	p, err := f.safePath(parts...)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Mkdir creates the directory, which makes the kernel object. It is not an error
// if the directory exists. Its parent has to: each level is an object of its own,
// and the kernel makes none of them on the way.
func (f *FS) Mkdir(parts ...string) error {
	p, err := f.safePath(parts...)
	if err != nil {
		return err
	}
	err = plain.Mkdir(p)
	if errors.Is(err, fs.ErrExist) {
		// A file or a link of that name is no object.
		if fi, lerr := os.Lstat(p); lerr == nil && fi.IsDir() {
			return nil
		}
	}
	return err
}

// Rmdir removes the directory, which destroys the kernel object. It is not an
// error if it is gone.
//
// It refuses a link with ENOTDIR, and Unlink refuses a directory. os.Remove does
// whichever the path allows, and unlinking the wrong thing detaches storage from
// an initiator that is using it.
func (f *FS) Rmdir(parts ...string) error { return f.remove("rmdir", plain.Rmdir, parts) }

// Unlink removes a link, which unmaps what it leads to. It is not an error if it
// is gone. See Rmdir.
func (f *FS) Unlink(parts ...string) error { return f.remove("unlink", plain.Unlink, parts) }

func (f *FS) remove(op string, call func(root, path string) error, parts []string) error {
	p, err := f.safePath(parts...)
	if err != nil {
		return err
	}
	if err := call(f.Root, p); err != nil && err != syscall.ENOENT {
		return &fs.PathError{Op: op, Path: p, Err: err}
	}
	return nil
}

// ReadDir returns the names in a directory, sorted.
func (f *FS) ReadDir(parts ...string) ([]string, error) {
	p, err := f.safePath(parts...)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

// IsDir reports whether the path is a directory (following symlinks).
func (f *FS) IsDir(parts ...string) (bool, error) {
	p, err := f.safePath(parts...)
	if err != nil {
		return false, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return fi.IsDir(), nil
}

// ReadAttr returns an attribute's value, without the newline that the kernel puts
// after it. Other white space at the end is part of the value.
func (f *FS) ReadAttr(parts ...string) (string, error) {
	p, err := f.safePath(parts...)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

// maxAttrWrite is the most that configfs takes in one write: SIMPLE_ATTR_SIZE less
// a NUL (linux v6.6 fs/configfs/file.c fill_write_buffer).
const maxAttrWrite = 4095

// WriteAttr writes value and a newline to an attribute, which has to exist: the
// error for one that doesn't matches fs.ErrNotExist.
//
// configfs takes each write(2) as a whole value, so there is exactly one. If the
// kernel takes only part of it the error is io.ErrShortWrite, and the attribute may
// have changed. A value that is too long or has a NUL in it would be cut, and is
// refused before that.
func (f *FS) WriteAttr(value string, parts ...string) error {
	p, err := f.safePath(parts...)
	if err != nil {
		return err
	}
	if len(value)+1 > maxAttrWrite {
		return fmt.Errorf("configfs: attribute value too large (%d bytes; max %d incl. newline)", len(value), maxAttrWrite)
	}
	if strings.ContainsRune(value, 0) {
		return fmt.Errorf("configfs: attribute value %q has a NUL, where the kernel would end it", value)
	}
	attr, err := plain.Open(p)
	if err != nil {
		return err
	}
	// Not attr.Write, which writes what is left over as a second value.
	n, err := syscall.Write(int(attr.Fd()), []byte(value+"\n"))
	if err == nil && n <= len(value) {
		err = io.ErrShortWrite
	}
	if err != nil {
		err = &fs.PathError{Op: "write", Path: p, Err: err}
	}
	if cerr := attr.Close(); err == nil {
		err = cerr
	}
	return err
}

// Symlink links linkParts to the absolute path target. It is not an error if that
// link exists. One that leads elsewhere is left as it is, and is an error.
func (f *FS) Symlink(target string, linkParts ...string) error {
	link, err := f.safePath(linkParts...)
	if err != nil {
		return err
	}
	err = plain.Symlink(target, link)
	if errors.Is(err, fs.ErrExist) {
		if cur, rerr := resolveLink(link); rerr == nil && cur == filepath.Clean(target) {
			return nil
		}
	}
	return err
}

// resolveLink returns the absolute path that link leads to. configfs gives the
// link a relative body, whatever it was made with.
func resolveLink(link string) (string, error) {
	target, err := os.Readlink(link)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	return filepath.Clean(target), nil
}

// ListSymlinks returns the names of the links in a directory, sorted.
func (f *FS) ListSymlinks(dirParts ...string) ([]string, error) {
	p, err := f.safePath(dirParts...)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// FindSymlink returns the name of the first link in a directory and the absolute
// path it leads to, or "" if there is none.
func (f *FS) FindSymlink(dirParts ...string) (name, target string, err error) {
	links, err := f.ListSymlinks(dirParts...)
	if err != nil || len(links) == 0 {
		return "", "", err
	}
	target, err = resolveLink(filepath.Join(f.Path(dirParts...), links[0]))
	if err != nil {
		return "", "", err
	}
	return links[0], target, nil
}
