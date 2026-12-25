package setup

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckMountTargetRefusesToHideData: a mount over a data root that isn't empty
// hides its volumes, which looks like data loss.
func TestCheckMountTargetRefusesToHideData(t *testing.T) {
	// Empty data root: the normal path, must be allowed.
	empty := t.TempDir()
	if err := checkMountTarget(empty, "/dev/vdb", false); err != nil {
		t.Errorf("refused to mount over an empty data root: %v", err)
	}

	// Non-empty: must refuse, and must name the override.
	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "volumes.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := checkMountTarget(full, "/dev/vdb", false)
	if err == nil {
		t.Fatal("allowed a mount that would hide an existing volumes.json")
	}
	if !strings.Contains(err.Error(), "-force-mount") {
		t.Errorf("the refusal does not name the override: %v", err)
	}

	// ...and must yield when the operator says so explicitly.
	if err := checkMountTarget(full, "/dev/vdb", true); err != nil {
		t.Errorf("-force-mount did not override the guard: %v", err)
	}

	// A data root that does not exist yet is fine -- setup creates it.
	if err := checkMountTarget(filepath.Join(empty, "not-yet"), "/dev/vdb", false); err != nil {
		t.Errorf("refused to mount at a data root that does not exist yet: %v", err)
	}

	// Unreadable must NOT read as empty. This is the fail-open direction: a
	// directory whose contents cannot be listed is exactly the one where
	// hiding data is most likely to go unnoticed.
	noRead := t.TempDir()
	inner := filepath.Join(noRead, "locked")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "volumes.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(inner, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(inner, 0o755)
	if os.Geteuid() == 0 {
		t.Skip("running as root: mode 000 does not deny a read, so this case " +
			"cannot be exercised here")
	}
	if err := checkMountTarget(inner, "/dev/vdb", false); err == nil {
		t.Error("an unreadable data root was treated as empty -- 'I could not " +
			"look' must not take the same path as 'there is nothing there'")
	}
}

// scratchDisk writes a 64 MiB sparse image, with b at offset off, for the real
// wipefs to probe.
func scratchDisk(t *testing.T, off int64, b []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disk.img")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(64 << 20); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeMkfs puts an mkfs.xfs on PATH that only records its arguments, and
// returns a function reading them back ("" when it never ran).
func fakeMkfs(t *testing.T) func() string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := "#!/bin/sh\necho \"$*\" >>'" + log + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "mkfs.xfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH")+":/usr/sbin:/sbin")
	return func() string {
		b, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
}

func mbr() []byte {
	b := make([]byte, 512)
	b[446+4] = 0x83
	binary.LittleEndian.PutUint32(b[446+8:], 2048)
	binary.LittleEndian.PutUint32(b[446+12:], 100000)
	b[510], b[511] = 0x55, 0xaa
	return b
}

func xfsSuperblock() []byte {
	b := make([]byte, 512)
	copy(b, "XFSB")
	be := binary.BigEndian
	be.PutUint32(b[4:], 4096)     // block size
	be.PutUint64(b[8:], 16384)    // data blocks
	be.PutUint32(b[80:], 1)       // realtime extent size
	be.PutUint32(b[84:], 4096)    // blocks per allocation group
	be.PutUint32(b[88:], 4)       // allocation groups
	be.PutUint32(b[96:], 1024)    // log blocks
	be.PutUint16(b[100:], 0xb4a4) // version 4, which has no checksum
	be.PutUint16(b[102:], 512)    // sector size
	be.PutUint16(b[104:], 512)    // inode size
	be.PutUint16(b[106:], 8)      // inodes per block
	copy(b[120:], []byte{12, 9, 9, 3, 12, 0, 0, 25})
	return b
}

func TestFormatDataDisk(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []byte
		force   bool
		want    string // mkfs.xfs arguments before the device, "none" when it must not run
		refused bool
	}{
		{name: "blank", want: ""},
		{name: "raw data", content: []byte("records"), want: "none", refused: true},
		{name: "raw data, forced", content: []byte("records"), force: true, want: "-f "},
		{name: "partitioned", content: mbr(), want: "none", refused: true},
		{name: "partitioned, forced", content: mbr(), force: true, want: "-f "},
		{name: "xfs", content: xfsSuperblock(), want: "none"},
		{name: "xfs, forced", content: xfsSuperblock(), force: true, want: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := scratchDisk(t, 0, tc.content)
			ran := fakeMkfs(t)
			err := formatDataDisk(func(string, ...any) {}, dev, tc.force)
			if (err != nil) != tc.refused {
				t.Fatalf("err = %v, want refusal %v", err, tc.refused)
			}
			want := tc.want + dev
			if tc.want == "none" {
				want = ""
			}
			if got := ran(); got != want {
				t.Errorf("mkfs.xfs ran with %q, want %q", got, want)
			}
		})
	}

	t.Run("unprobeable", func(t *testing.T) {
		ran := fakeMkfs(t)
		if err := formatDataDisk(func(string, ...any) {}, filepath.Join(t.TempDir(), "gone"), false); err == nil {
			t.Error("a device that could not be probed was treated as blank")
		}
		if got := ran(); got != "" {
			t.Errorf("mkfs.xfs ran with %q", got)
		}
	})
}

// TestSetupDataDiskChecksTheMountBeforeFormatting: a refusal to mount is no
// use once the disk has been wiped.
func TestSetupDataDiskChecksTheMountBeforeFormatting(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "volumes.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, mountpoint := range []string{root, "/proc"} {
		ran := fakeMkfs(t)
		err := setupDataDisk(func(string, ...any) {}, SetupOptions{
			DataRoot: mountpoint, DataDisk: scratchDisk(t, 0, nil), Force: true,
		})
		if err == nil {
			t.Errorf("%s: accepted", mountpoint)
		}
		if got := ran(); got != "" {
			t.Errorf("%s: formatted (%q) before refusing", mountpoint, got)
		}
	}
}

// TestDataDiskMustBeMountedWhole: fstab names the disk, so a data root that is a
// bind mount of one of its directories would show something else after a boot.
func TestDataDiskMustBeMountedWhole(t *testing.T) {
	table := filepath.Join(t.TempDir(), "mountinfo")
	defer func(old string) { mountInfo = old }(mountInfo)
	mountInfo = table
	for subdir, ok := range map[string]bool{"/": true, "/glitr": false} {
		line := "1 0 8:0 / /data rw - xfs /dev/zero rw\n" +
			"2 1 8:1 " + subdir + " /data rw,noatime shared:7 - xfs /dev/null rw\n"
		if err := os.WriteFile(table, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
		src, err := checkMountPoint(SetupOptions{DataRoot: "/data", DataDisk: "/dev/null"})
		if (err == nil) != ok || ok && src != "/dev/null" {
			t.Errorf("%s of the disk mounted: src=%q err=%v", subdir, src, err)
		}
	}
}

func TestSameDeviceFollowsLinks(t *testing.T) {
	link := filepath.Join(t.TempDir(), "by-id")
	if err := os.Symlink("/dev/null", link); err != nil {
		t.Fatal(err)
	}
	if !sameDevice("/dev/null", link) {
		t.Error("a by-id link to the mounted device counted as another device")
	}
	if sameDevice("/dev/zero", link) {
		t.Error("two different devices counted as one")
	}
}

func TestDataRootMustNotBeALink(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := refuseLinks(root); err != nil {
		t.Error(err)
	}
	if err := refuseLinks(link); err == nil || !strings.Contains(err.Error(), root) {
		t.Errorf("%v, want a refusal that names %s", err, root)
	}
}

func TestCheckDataRoot(t *testing.T) {
	if err := checkDataRoot("/srv/glitr-1"); err != nil {
		t.Error(err)
	}
	for _, root := range []string{"srv/glitr", "/srv/my disk", "/srv/a\nb", "/srv/%h", `/srv/a\040b`, `/srv/"a"`, "/srv/a,b", "/", ""} {
		if checkDataRoot(root) == nil {
			t.Errorf("accepted %q", root)
		}
	}
}

// TestCheckEnvRoot: setup keeps an existing env file, so it must not prepare a
// data root that file does not name.
func TestCheckEnvRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "glitr", "applianced.env")
	if err := checkEnvRoot(path, "/srv/a"); err != nil {
		t.Errorf("no env file yet: %v", err)
	}
	if err := writeEnvFile(path, "/srv/a"); err != nil {
		t.Fatal(err)
	}
	if err := checkEnvRoot(path, "/srv/a"); err != nil {
		t.Errorf("the file setup writes: %v", err)
	}
	for env, want := range map[string]string{
		"GLITR_ARGS=-listen :8080\n":                                  defaultDataRoot,
		"# GLITR_ARGS=-root /srv/b\nGLITR_ARGS=--root=/srv/c/ -x\n":   "/srv/c",
		"# don't\n; don't\nX=\"1\"\nGLITR_ARGS=\"-x -root /srv/c\"\n": "/srv/c",
		"GLITR_ARGS='-root /srv/c'":                                   "/srv/c",
		"GLITR_ARGS=-root /srv/c -listen 0.0.0.0:8080 -portals a:1":   "/srv/c",
	} {
		if err := os.WriteFile(path, []byte(env), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := checkEnvRoot(path, want); err != nil {
			t.Errorf("%q with %s: %v", env, want, err)
		}
		if checkEnvRoot(path, "/srv/other") == nil {
			t.Errorf("%q: accepted a different root", env)
		}
	}
	for _, env := range []string{
		"GLITR_ARGS=-x \\\n  -root /srv/c\n",
		"# note \\\nGLITR_ARGS=-root /srv/c\n",
		"GLITR_ARGS=\"-x -root '/srv/c'\"\n",
		"GLITR_ARGS=-root \"/srv/c\"\n",
		"GLITR_ARGS=-root /srv/\\c\n",
		"GLITR_ARGS=-root /srv/c\nGLITR_ARGS=-root /srv/b\n",
		" GLITR_ARGS = -root /srv/c\n",
		"# x\rGLITR_ARGS=-root /srv/c\n",
		"GLITR_ARGS=\"-x\n -root /srv/c\"\n",
		"X=\"1\nGLITR_ARGS=-root /srv/c\n\"\n",
	} {
		if err := os.WriteFile(path, []byte(env), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, root := range []string{defaultDataRoot, "/srv/b", "/srv/c"} {
			if checkEnvRoot(path, root) == nil {
				t.Errorf("%q: guessed that the data root is %s", env, root)
			}
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if checkEnvRoot(path, defaultDataRoot) == nil {
		t.Error("an unreadable env file was taken as agreeing")
	}
}
