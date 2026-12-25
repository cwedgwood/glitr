package lio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// TestUnalignedSizeDoesNotFailWholeConfigValidation: the kernel rounds an
// unaligned size down and serves the rest, and an exported device can't change
// its block size. So one such device must not make Validate refuse the whole
// config.
func TestUnalignedSizeDoesNotFailWholeConfigValidation(t *testing.T) {
	bad := testBackstore()
	bad.Size = 1000001
	bad.Attributes = map[string]string{"block_size": "512"}

	if err := (Config{Backstores: []Backstore{bad}}).Validate(); err != nil {
		t.Fatalf("an unaligned size must not fail the whole config: %v", err)
	}

	// The value itself is still validated: that is static, and a block size
	// the kernel would refuse is worth naming before the write fails.
	bad.Attributes["block_size"] = "777"
	if err := (Config{Backstores: []Backstore{bad}}).Validate(); err == nil {
		t.Error("an invalid block_size VALUE must still be rejected")
	}
}

// TestUnalignedSizeIsRefusedOnCreate: a new device must not come out shorter
// than asked.
func TestUnalignedSizeIsRefusedOnCreate(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	b.Size = 1000001
	b.Attributes = map[string]string{"block_size": "512"}
	stageBackstoreDir(t, root, b)

	_, err := New(configfs.New(root)).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("creating a backstore whose size is not a whole number of blocks must be " +
			"refused: the kernel silently floors it and the caller gets a short device")
	}
	if !strings.Contains(err.Error(), "multiple of block_size") {
		t.Errorf("error must explain the alignment problem, got %v", err)
	}
}

// TestUnalignedBackingFileIsRefusedWhenSizeOmitted: without a Size the device
// takes the length of its backing file.
func TestUnalignedBackingFileIsRefusedWhenSizeOmitted(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	b.Size = 0
	b.Attributes = map[string]string{"block_size": "4096"}
	b.Dev = filepath.Join(t.TempDir(), "unaligned.img")
	stageBackstoreDir(t, root, b)
	f, err := os.Create(b.Dev)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1<<20 + 512); err != nil {
		t.Fatal(err)
	}
	f.Close()

	_, err = New(configfs.New(root)).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("an unaligned BACKING FILE must be refused even when Size is omitted")
	}
	if !strings.Contains(err.Error(), "multiple of block_size") {
		t.Errorf("error must explain the alignment problem, got %v", err)
	}
}

// TestFlooredSizeAgainstUnflooredLiveObjectIsNotAShrink: the kernel reports
// fd_dev_size as it was written. Measured on Azure Linux 3.0, kernel 6.6.144.1:
// a backstore created with 1000000 reports "Size: 1000000", and serves the 1953
// whole blocks in it, 999936 bytes. Both figures describe the same device.
func TestFlooredSizeAgainstUnflooredLiveObjectIsNotAShrink(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	b.Attributes = map[string]string{"block_size": "512"}
	b.Size = 999936 // 1000001 floored to a whole block
	stageBackstoreDir(t, root, b)
	fs := configfs.New(root)

	// Enabled with an unaligned size, which the kernel reports unrounded.
	for _, kv := range [][2]string{{"1", "enable"}, {b.Dev, "udev_path"}} {
		if err := stageAttr(fs, kv[0], append(b.objPath(), kv[1])...); err != nil {
			t.Fatal(err)
		}
	}
	if err := stageAttr(fs, "TCM FILEIO ID: 0  File: "+b.Dev+"  Size: 1000001  Mode: O_DSYNC",
		append(b.objPath(), "info")...); err != nil {
		t.Fatal(err)
	}
	if err := stageAttr(fs, "512", append(b.objPath(), "attrib", "block_size")...); err != nil {
		t.Fatal(err)
	}

	if _, err := New(fs).Apply(Config{Backstores: []Backstore{b}}); err != nil {
		t.Fatalf("a floored size against a live object reporting the unfloored one must be "+
			"treated as converged, as both describe the same device: %v", err)
	}
}

// TestGenuineShrinkIsStillRefused: a shrink would cut short a device that an
// initiator has mounted.
func TestGenuineShrinkIsStillRefused(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	b.Attributes = map[string]string{"block_size": "512"}
	b.Size = 512 << 10
	stageBackstoreDir(t, root, b)
	fs := configfs.New(root)

	for _, kv := range [][2]string{{"1", "enable"}, {b.Dev, "udev_path"}} {
		if err := stageAttr(fs, kv[0], append(b.objPath(), kv[1])...); err != nil {
			t.Fatal(err)
		}
	}
	if err := stageAttr(fs, "TCM FILEIO ID: 0  File: "+b.Dev+"  Size: 1048576  Mode: O_DSYNC",
		append(b.objPath(), "info")...); err != nil {
		t.Fatal(err)
	}
	if err := stageAttr(fs, "512", append(b.objPath(), "attrib", "block_size")...); err != nil {
		t.Fatal(err)
	}

	_, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("a real shrink (512KiB requested against a live 1MiB) must still be refused")
	}
	if !strings.Contains(err.Error(), "shrink unsupported") {
		t.Errorf("want a shrink error, got %v", err)
	}
}

// TestUnalignedSizeRefusedWhenNoBlockSizeStated: the kernel uses 512 if
// block_size is not set.
func TestUnalignedSizeRefusedWhenNoBlockSizeStated(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	b.Size = 1000001
	b.Attributes = nil
	stageBackstoreDir(t, root, b)

	_, err := New(configfs.New(root)).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("an unaligned size must be refused even when no block_size is stated: " +
			"the kernel defaults to 512 and still truncates the tail")
	}
	if !strings.Contains(err.Error(), "multiple of block_size") {
		t.Errorf("error must explain the alignment problem, got %v", err)
	}
}

// A caller need not state block_size, so growth is checked against the live one.
func TestGrowIsCheckedAgainstTheLiveBlockSize(t *testing.T) {
	fs, b := stageLiveBackstore(t, "O_DSYNC")
	if err := stageAttr(fs, "4096", append(b.objPath(), "attrib", "block_size")...); err != nil {
		t.Fatal(err)
	}
	b.Size += 512
	if _, err := New(fs).Apply(Config{Backstores: []Backstore{b}}); err != nil {
		t.Errorf("a size that serves the same 4096-byte blocks: %v", err)
	}
	b.Size += 4096
	if _, err := New(fs).Apply(Config{Backstores: []Backstore{b}}); KindOf(err) != KindInvalidSpec {
		t.Errorf("grow to a partial 4096-byte block = %v, want an invalid-spec error", err)
	}
}

// The kernel answers reads past the end of a short file with zeros and a good
// status. A sparse file of the right length has nothing missing.
func TestSizePastTheEndOfTheFileIsRefused(t *testing.T) {
	const size = 1 << 20
	for _, tc := range []struct {
		name   string
		length int64
		ok     bool
	}{{"short", size - 512, false}, {"sparse", size, true}} {
		dev := filepath.Join(t.TempDir(), "disk.img")
		if err := os.WriteFile(dev, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(dev, tc.length); err != nil {
			t.Fatal(err)
		}

		root := t.TempDir()
		b := testBackstore()
		b.Dev = dev
		stageBackstoreDir(t, root, b)
		_, err := m0(root).Apply(Config{Backstores: []Backstore{b}})
		if ok := err == nil; ok != tc.ok || !ok && KindOf(err) != KindInvalidSpec {
			t.Errorf("%s: create = %v, want success %v", tc.name, err, tc.ok)
		}

		fs, b := stageLiveBackstore(t, "O_DSYNC")
		b.Dev = dev
		for attr, v := range map[string]string{
			"udev_path": dev,
			"info":      "TCM FILEIO ID: 0  File: " + dev + "  Size: 524288  Mode: O_DSYNC Async: 0",
		} {
			if err := stageAttr(fs, v, append(b.objPath(), attr)...); err != nil {
				t.Fatal(err)
			}
		}
		_, err = New(fs).Apply(Config{Backstores: []Backstore{b}})
		if ok := err == nil; ok != tc.ok || !ok && KindOf(err) != KindInvalidSpec {
			t.Errorf("%s: grow = %v, want success %v", tc.name, err, tc.ok)
		}
	}
}

// The kernel opens a fileio path with O_CREAT, so an explicit size must not let
// a missing file through: it would be exported as a new, empty device.
func TestCreateRefusesUnusableBacking(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  BackstoreType
		dev  string
	}{
		{"missing", FileIO, filepath.Join(t.TempDir(), "gone.img")},
		{"directory", FileIO, t.TempDir()},
		{"iblock on a file", IBlock, testDev},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := testBackstore()
			b.Type, b.Dev = tc.typ, tc.dev
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "core"), 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := m0(root).Apply(Config{Backstores: []Backstore{b}})
			if KindOf(err) != KindInvalidSpec {
				t.Fatalf("Apply = %v, want an invalid-spec error", err)
			}
			if exists(t, root, b.hbaPath()...) {
				t.Error("the refused backstore left an HBA directory behind")
			}
		})
	}
}

func TestGrowRefusesMissingBacking(t *testing.T) {
	fs, b := stageLiveBackstore(t, "O_DSYNC")
	b.Dev = filepath.Join(t.TempDir(), "gone.img")
	if err := stageAttr(fs, b.Dev, append(b.objPath(), "udev_path")...); err != nil {
		t.Fatal(err)
	}
	// Steady state must not depend on the path: the kernel holds the file open.
	if _, err := New(fs).Apply(Config{Backstores: []Backstore{b}}); err != nil {
		t.Fatalf("unchanged size: %v", err)
	}
	b.Size *= 2
	if _, err := New(fs).Apply(Config{Backstores: []Backstore{b}}); KindOf(err) != KindInvalidSpec {
		t.Fatalf("grow = %v, want an invalid-spec error", err)
	}
}
