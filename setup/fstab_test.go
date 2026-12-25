package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAddFstab: a wrong entry for the data root stops the disk from mounting at
// boot, or without nofail stops the host. Every other line is the operator's.
func TestAddFstab(t *testing.T) {
	const (
		src  = "UUID=new"
		line = src + " /srv/glitr xfs nofail,x-systemd.device-timeout=10s 0 0\n"
		root = "UUID=root  /  ext4 defaults 0 1\n"
	)
	for _, tc := range []struct {
		name, in, want string // want is "" for a refusal
	}{
		{"empty", "", line},
		{"others", "#UUID=old /srv/glitr xfs nofail 0 0\n" + root, "#UUID=old /srv/glitr xfs nofail 0 0\n" + root + line},
		{"no final newline", strings.TrimSpace(root), strings.TrimSpace(root) + "\n" + line},
		{"below the data root", "UUID=a /srv/glitr/b xfs nofail 0 0\n", "UUID=a /srv/glitr/b xfs nofail 0 0\n" + line},
		{"ours", root + line, root + line},
		{"operator's options", "UUID=new\t/srv/glitr/\txfs\tnoatime,nofail\n", "UUID=new\t/srv/glitr/\txfs\tnoatime,nofail\n"},
		{"stale", root + "UUID=old /srv/glitr xfs nofail 0 0\n", ""},
		{"stale, trailing slash", "UUID=old /srv/glitr/ xfs nofail 0 0\n", ""},
		{"stale after ours", line + "UUID=old /srv/glitr xfs nofail 0 0\n", ""},
		{"stops the boot", "UUID=new /srv/glitr xfs defaults 0 0\n", ""},
		{"another filesystem", "UUID=new /srv/glitr ext4 nofail 0 0\n", ""},
		{"read-only", "UUID=new /srv/glitr xfs nofail,ro 0 0\n", ""},
		{"no options", "UUID=new /srv/glitr xfs\n", ""},
	} {
		path := filepath.Join(t.TempDir(), "fstab")
		if err := os.WriteFile(path, []byte(tc.in), 0o640); err != nil {
			t.Fatal(err)
		}
		err := addFstab(path, src, "/srv/glitr")
		want := tc.want
		if want == "" {
			want = tc.in
			if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(line)) {
				t.Errorf("%s: %v, want a refusal with the right line", tc.name, err)
			}
		} else if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, want)
		}
	}

	path := filepath.Join(t.TempDir(), "fstab")
	if err := addFstab(path, src, "/srv/glitr"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != line {
		t.Errorf("no fstab yet: %q, %v", got, err)
	}
}
