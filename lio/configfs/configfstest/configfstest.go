// Package configfstest makes package configfs work on a plain directory laid out
// like LIO's, and refuse there what the kernel refuses. Importing it is enough:
//
//	import _ "github.com/cwedgwood/glitr/lio/configfs/configfstest"
//
// In configfs an object has its attributes and default groups for as long as it
// exists. A plain directory has only what a test puts there, so:
//
//   - WriteAttr creates an attribute that is missing.
//   - Rmdir removes an object with its attributes and default groups. Mkdir puts
//     back those that the test had put there, as they were before WriteAttr changed
//     them, but not enabled.
//   - A mapped LUN has a write_protect, which is empty and takes no value until the
//     mapping is linked, and again once it or its LUN is unlinked.
//
// So a test should put things there with package os: what it writes with WriteAttr
// counts as written by the code under test.
//
// What it can't show:
//
//   - Nothing loads res_aptpl_metadata. A reservation that is there after an object
//     was made again is the one that the test put there. That proves nothing about
//     what was written to restore it.
//   - Except for enable, an attribute comes back as the test put it there, not with
//     the kernel's default.
//   - There are no dynamic mappings, which have a write_protect before the link.
//   - A LUN with no backstore can be mapped, where the kernel gives EINVAL.
package configfstest

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/cwedgwood/glitr/lio/configfs/internal/plain"
)

func init() {
	plain.Open, plain.Mkdir, plain.Symlink, plain.Rmdir, plain.Unlink = open, mkdir, symlink, rmdir, unlink
}

// groups are LIO's default groups.
var groups = []string{
	"acls", "action", "alua", "attrib", "auth", "core", "default_lu_gp", "default_tg_pt_gp", "discovery_auth",
	"fabric_statistics", "lu_gps", "lun", "np", "param", "pr", "statistics", "wwn",
}

type node struct {
	path string
	attr []byte // nil for a directory
}

var (
	mu     sync.Mutex
	before = map[string][]byte{} // attributes that WriteAttr changed, nil if it made them
	gone   = map[string][]node{} // what each removed object had
)

func open(path string) (*os.File, error) {
	old, err := os.ReadFile(path)
	if dir := filepath.Dir(path); filepath.Base(path) == "write_protect" && mapped(dir) && len(bytes.TrimSpace(old)) == 0 {
		if _, err := os.Stat(dir); err == nil {
			return os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		}
	}
	if err != nil {
		old = nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0o644)
	mu.Lock()
	defer mu.Unlock()
	if _, ok := before[path]; !ok && err == nil {
		before[path] = old
	}
	return f, err
}

func mkdir(path string) error {
	if err := os.Mkdir(path, 0o755); err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	for _, n := range gone[path] {
		var err error
		if n.attr == nil {
			err = os.Mkdir(n.path, 0o755)
		} else {
			err = os.WriteFile(n.path, n.attr, 0o644)
		}
		if err != nil {
			return err
		}
	}
	delete(gone, path)
	return protect(path, "")
}

// rmdir, like configfs_rmdir, refuses a default group, an object that something
// links to, and one with anything but attributes in it or its default groups.
func rmdir(root, path string) error {
	if fi, err := os.Lstat(path); err != nil || !fi.IsDir() {
		return syscall.Rmdir(path)
	}
	if slices.Contains(groups, filepath.Base(path)) {
		return syscall.EPERM
	}
	if links, err := linksTo(root, path); err != nil {
		return err
	} else if len(links) > 0 {
		return syscall.EBUSY
	}
	mu.Lock()
	defer mu.Unlock()
	var had []node
	err := filepath.WalkDir(path, func(p string, e fs.DirEntry, err error) error {
		switch {
		case err != nil || p == path:
			return err
		case e.IsDir() && slices.Contains(groups, e.Name()):
			had = append(had, node{path: p})
			return nil
		case !e.Type().IsRegular():
			return syscall.ENOTEMPTY
		}
		attr, changed := before[p]
		if !changed {
			if attr, err = os.ReadFile(p); err != nil {
				return err
			}
		}
		if attr != nil && e.Name() == "enable" {
			attr = []byte("0\n")
		}
		if attr != nil {
			had = append(had, node{p, attr})
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	gone[path] = had
	maps.DeleteFunc(before, func(p string, _ []byte) bool { return strings.HasPrefix(p, path+"/") })
	return nil
}

func symlink(target, link string) error {
	if fi, err := os.Stat(target); err != nil {
		return err
	} else if !fi.IsDir() {
		return &os.LinkError{Op: "symlink", Old: target, New: link, Err: syscall.ENOTDIR}
	}
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	dir := filepath.Dir(link)
	mode, _ := os.ReadFile(filepath.Join(dir, "../../../attrib/prod_mode_write_protect"))
	if string(bytes.TrimSpace(mode)) != "1" {
		mode = []byte("0\n")
	}
	return protect(dir, string(mode))
}

func unlink(root, path string) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		return syscall.EPERM
	}
	if err := syscall.Unlink(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	links, err := linksTo(root, dir)
	for _, l := range append(links, path) {
		if err == nil {
			err = protect(filepath.Dir(l), "")
		}
	}
	return err
}

// mapped reports whether path is a mapped LUN: acls/<initiator>/lun_<n>.
func mapped(path string) bool {
	return filepath.Base(filepath.Dir(filepath.Dir(path))) == "acls" && strings.HasPrefix(filepath.Base(path), "lun_")
}

// protect sets write_protect if path is a mapped LUN.
func protect(path, value string) error {
	if !mapped(path) {
		return nil
	}
	return os.WriteFile(filepath.Join(path, "write_protect"), []byte(value), 0o644)
}

// linksTo returns the links under root to path or to anything in it.
func linksTo(root, path string) (links []string, err error) {
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.Type()&fs.ModeSymlink == 0 {
			return err
		}
		target, err := os.Readlink(p)
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(p), target)
		}
		if target == path || strings.HasPrefix(target, path+"/") {
			links = append(links, p)
		}
		return err
	})
	return links, err
}
