package configfstest

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// stage makes a tree: a path ending in / is a directory, and one with -> a link.
func stage(t *testing.T, paths map[string]string) *configfs.FS {
	t.Helper()
	root := t.TempDir()
	for p, v := range paths {
		full := filepath.Join(root, p)
		err := os.MkdirAll(filepath.Dir(full), 0o755)
		switch {
		case err != nil:
		case p[len(p)-1] == '/':
			err = os.MkdirAll(full, 0o755)
		case len(v) > 2 && v[:2] == "->":
			err = os.Symlink(filepath.Join(root, v[2:]), full)
		default:
			err = os.WriteFile(full, []byte(v), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return configfs.New(root)
}

func check(t *testing.T, fs *configfs.FS, want string, attr ...string) {
	t.Helper()
	if v, err := fs.ReadAttr(attr...); err != nil || v != want {
		t.Errorf("%v = %q, %v, want %q", attr, v, err, want)
	}
}

func TestRmdir(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths map[string]string
		rmdir string
		want  error
	}{
		{"attributes", map[string]string{"obj/b": ""}, "obj", nil},
		{"default groups", map[string]string{"obj/attrib/b": "", "obj/pr/": ""}, "obj", nil},
		{"a default group itself", map[string]string{"obj/attrib/b": ""}, "obj/attrib", syscall.EPERM},
		{"a child", map[string]string{"obj/lun_0/": ""}, "obj", syscall.ENOTEMPTY},
		{"a child of a group", map[string]string{"obj/lun/lun_0/": ""}, "obj", syscall.ENOTEMPTY},
		{"a link", map[string]string{"other/": "", "obj/link": "->other"}, "obj", syscall.ENOTEMPTY},
		{"linked to", map[string]string{"other/link": "->obj"}, "obj", syscall.EBUSY},
		{"a group linked to", map[string]string{"other/link": "->obj/pr", "obj/pr/": ""}, "obj", syscall.EBUSY},
		{"one of a similar name linked to", map[string]string{"obj2/": "", "other/link": "->obj2"}, "obj", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.paths["obj/a"] = "1"
			fs := stage(t, tc.paths)
			if err := fs.Rmdir(strings.Split(tc.rmdir, "/")...); !errors.Is(err, tc.want) {
				t.Errorf("Rmdir = %v, want %v", err, tc.want)
			}
			// A refusal costs the object nothing.
			for p := range tc.paths {
				p, ok := strings.CutPrefix(filepath.Clean(p), "obj/")
				if !ok {
					continue
				}
				if left, err := fs.Exists(append([]string{"obj"}, strings.Split(p, "/")...)...); err != nil || left != (tc.want != nil) {
					t.Errorf("%s is left = %v, %v, want %v", p, left, err, tc.want != nil)
				}
			}
			if left, err := fs.Exists("obj"); err != nil || left != (tc.want != nil) {
				t.Errorf("the object is left = %v, %v, want %v", left, err, tc.want != nil)
			}
		})
	}
}

func TestMkdirBringsBackWhatWasStaged(t *testing.T) {
	fs := stage(t, map[string]string{"obj/enable": "1", "obj/a": "staged", "obj/attrib/b": "staged", "obj/pr/": ""})
	// A write that fails is no change, and what is staged after it counts.
	if err := fs.WriteAttr("x", "obj", "param", "c"); err == nil {
		t.Fatal("wrote an attribute of a group that isn't there")
	}
	if err := errors.Join(os.Mkdir(fs.Path("obj", "param"), 0o755),
		os.WriteFile(fs.Path("obj", "param", "c"), []byte("staged"), 0o644)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := errors.Join(fs.WriteAttr("x", "obj", "a"), fs.WriteAttr("y", "obj", "a"),
			fs.WriteAttr("x", "obj", "attrib", "b"), fs.WriteAttr("x", "obj", "pr", "new"),
			fs.Rmdir("obj"), fs.Mkdir("obj")); err != nil {
			t.Fatal(err)
		}
		check(t, fs, "0", "obj", "enable")
		check(t, fs, "staged", "obj", "a")
		check(t, fs, "staged", "obj", "attrib", "b")
		check(t, fs, "staged", "obj", "param", "c")
		if ok, err := fs.Exists("obj", "pr"); err != nil || !ok {
			t.Errorf("group pr is back = %v, %v", ok, err)
		}
		if ok, err := fs.Exists("obj", "pr", "new"); err != nil || ok {
			t.Errorf("what WriteAttr made is back = %v, %v", ok, err)
		}
	}
}

func TestWriteProtectComesWithTheMapping(t *testing.T) {
	lun, acl := []string{"tpgt_1", "lun", "lun_0"}, []string{"tpgt_1", "acls", "i", "lun_0"}
	wp, link := append(acl[:4:4], "write_protect"), append(acl[:4:4], "l")
	for _, tc := range []struct{ mode, want string }{{"0", "0"}, {"1", "1"}} {
		fs := stage(t, map[string]string{
			"vol/": "", "tpgt_1/lun/lun_0/l": "->vol", "tpgt_1/acls/i/": "",
			"tpgt_1/attrib/prod_mode_write_protect": tc.mode,
		})
		if err := fs.Mkdir(acl...); err != nil {
			t.Fatal(err)
		}
		for _, unmap := range [][]string{link, append(lun[:3:3], "l")} {
			check(t, fs, "", wp...)
			if err := fs.WriteAttr("1", wp...); err != nil {
				t.Fatal(err)
			}
			check(t, fs, "", wp...)
			if err := fs.Symlink(fs.Path(lun...), link...); err != nil {
				t.Fatal(err)
			}
			check(t, fs, tc.want, wp...)
			if err := fs.WriteAttr("1", wp...); err != nil {
				t.Fatal(err)
			}
			check(t, fs, "1", wp...)
			if err := fs.Unlink(unmap...); err != nil {
				t.Fatal(err)
			}
		}
		check(t, fs, "", wp...)
	}
}

func TestLinksAreToObjects(t *testing.T) {
	fs := stage(t, map[string]string{"obj/a": "1"})
	for target, want := range map[string]error{"none": syscall.ENOENT, "obj/a": syscall.ENOTDIR} {
		if err := fs.Symlink(filepath.Join(fs.Root, target), "obj", "l"); !errors.Is(err, want) {
			t.Errorf("Symlink to %s = %v, want %v", target, err, want)
		}
	}
	if ok, err := fs.Exists("obj", "l"); err != nil || ok {
		t.Errorf("a refused link is there = %v, %v", ok, err)
	}
	if err := fs.Unlink("obj", "a"); !errors.Is(err, syscall.EPERM) {
		t.Errorf("Unlink of an attribute = %v, want EPERM", err)
	}
	check(t, fs, "1", "obj", "a")
}
