package lio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// stageLiveBackstore builds an enabled fileio backstore whose info line has the
// given mode, with the emulate_write_cache that the kernel sets for it on
// creation.
func stageLiveBackstore(t *testing.T, mode string) (*configfs.FS, Backstore) {
	t.Helper()
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	fs := configfs.New(root)

	wce := "0"
	if mode == "Buffered-WCE" {
		wce = "1"
	}
	for _, kv := range [][2]string{
		{"1", "enable"},
		{b.Dev, "udev_path"},
		{"TCM FILEIO ID: 0  File: " + b.Dev + "  Size: 1048576  Mode: " + mode + " Async: 0", "info"},
	} {
		if err := stageAttr(fs, kv[0], append(b.objPath(), kv[1])...); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"emulate_write_cache": wce, "block_size": "512"} {
		if err := stageAttr(fs, v, append(b.objPath(), "attrib", k)...); err != nil {
			t.Fatal(err)
		}
	}
	return fs, b
}

func liveWCE(t *testing.T, fs *configfs.FS, b Backstore) string {
	t.Helper()
	v, err := fs.ReadAttr(append(b.objPath(), "attrib", "emulate_write_cache")...)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestWriteCacheNeverLiesAboutBufferedBacking: whether fileio writes are
// buffered is fixed when the backstore is created, while emulate_write_cache
// can be written at any time. A buffered device that claims to have no cache
// loses acknowledged writes, as the initiator then has no reason to flush.
//
// Measured on Azure Linux 3.0, kernel 6.6.144.1: the kernel accepts that write.
// emulate_write_cache_store refuses only if the backend has get_write_cache,
// which fileio doesn't.
func TestWriteCacheNeverLiesAboutBufferedBacking(t *testing.T) {
	fs, b := stageLiveBackstore(t, "Buffered-WCE")

	// Desired: write-through, on a device created as buffered.
	b.BufferedIO = false
	b.Attributes = map[string]string{"emulate_write_cache": "0"}

	rep, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err != nil {
		t.Fatalf("a mode mismatch must not be fatal: %v", err)
	}
	if got := liveWCE(t, fs, b); got != "1" {
		t.Errorf("emulate_write_cache = %q, want \"1\": the backing file is still open "+
			"without O_DSYNC, so advertising no write cache tells the initiator a "+
			"lie it cannot detect and cannot defend against", got)
	}
	if len(rep.Drift) != 1 {
		t.Fatalf("the override must be REPORTED, not silent: an operator who asked for "+
			"write-through and did not get it has to be told. drift = %v", rep.Drift)
	}
	d := rep.Drift[0]
	if d.Attr != "emulate_write_cache" || d.Live != "1" || d.Desired != "0" {
		t.Errorf("drift must carry the applied value so the applied view records what the "+
			"engine DID, not what it asked for; got %+v", d)
	}
	if s := d.String(); !strings.Contains(s, "WRITE CACHE MODE MISMATCH") ||
		!strings.Contains(s, "next boot") {
		t.Errorf("operator message must name the fault and the remedy, got %q", s)
	}
}

// TestWriteCacheIsReportedAsItIs: a correction that didn't happen is not reported.
func TestWriteCacheIsReportedAsItIs(t *testing.T) {
	fs, b := stageLiveBackstore(t, "Buffered-WCE")
	b.Attributes = map[string]string{"emulate_write_cache": "0"}
	attr := append(b.objPath(), "attrib", "emulate_write_cache")
	if err := stageAttr(fs, "0", attr...); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fs.Path(attr...), 0o444); err != nil {
		t.Fatal(err)
	}
	rep, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err == nil || len(rep.Drift) != 1 || rep.Drift[0].Live != "0" {
		t.Errorf("apply = %v, drift %v, want an error, and the value that is still there", err, rep.Drift)
	}
}

// TestWriteCacheNeverClaimsAbsentCache is the other direction: a write-through
// device must not claim a cache.
func TestWriteCacheNeverClaimsAbsentCache(t *testing.T) {
	fs, b := stageLiveBackstore(t, "O_DSYNC")

	b.BufferedIO = true
	b.Attributes = map[string]string{"emulate_write_cache": "1"}

	rep, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := liveWCE(t, fs, b); got != "0" {
		t.Errorf("emulate_write_cache = %q, want \"0\": the file is opened O_DSYNC, so "+
			"there is no cache to flush", got)
	}
	if len(rep.Drift) != 1 {
		t.Fatalf("drift = %v, want the unhonoured -write-back reported", rep.Drift)
	}
}

// TestWriteCacheAgreeingModeIsNotDrift: nothing changes and nothing is reported
// if the live mode is the desired one.
func TestWriteCacheAgreeingModeIsNotDrift(t *testing.T) {
	for _, tc := range []struct{ mode, wce string }{
		{"O_DSYNC", "0"},
		{"Buffered-WCE", "1"},
	} {
		fs, b := stageLiveBackstore(t, tc.mode)
		b.BufferedIO = tc.mode == "Buffered-WCE"
		b.Attributes = map[string]string{"emulate_write_cache": tc.wce}

		rep, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
		if err != nil {
			t.Fatalf("%s: %v", tc.mode, err)
		}
		if len(rep.Drift) != 0 {
			t.Errorf("%s: drift = %v, want none -- the live mode is what was asked for",
				tc.mode, rep.Drift)
		}
		if got := liveWCE(t, fs, b); got != tc.wce {
			t.Errorf("%s: emulate_write_cache = %q, want %q", tc.mode, got, tc.wce)
		}
	}
}

// TestDiscoverRoundTripsWriteCacheState: the attribute is read from attrib/ and
// the mode from the info line, the only place that shows it. A config without
// them would make a write-back device write-through.
func TestDiscoverRoundTripsWriteCacheState(t *testing.T) {
	fs, b := stageLiveBackstore(t, "Buffered-WCE")

	got, err := discoverBackstores(fs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("discovered %d backstores, want 1", len(got))
	}
	d := got[0]
	if !d.BufferedIO {
		t.Error("BufferedIO must be recovered from the info line: it is create-time, " +
			"so a restore that loses it rebuilds the device with different durability " +
			"than the operator chose")
	}
	if d.Attributes["emulate_write_cache"] != "1" {
		t.Errorf("emulate_write_cache = %q, want \"1\" -- the advertised half of the "+
			"weld must round-trip with the backing half or the two restore inconsistent",
			d.Attributes["emulate_write_cache"])
	}
	_ = b

	// A write-through device must not come back as buffered.
	fs2, _ := stageLiveBackstore(t, "O_DSYNC")
	got2, err := discoverBackstores(fs2)
	if err != nil {
		t.Fatal(err)
	}
	if got2[0].BufferedIO {
		t.Error("an O_DSYNC device must not be discovered as buffered")
	}
	if got2[0].Attributes["emulate_write_cache"] != "0" {
		t.Errorf("emulate_write_cache = %q, want \"0\"", got2[0].Attributes["emulate_write_cache"])
	}
}

// A mode that cannot be determined supports neither claim about the cache, so
// the live attribute stays as it is and the doubt is reported.
func TestUnknownModeLeavesTheWriteCacheAlone(t *testing.T) {
	fs, b := stageLiveBackstore(t, "DirectIO")
	if err := stageAttr(fs, "1", append(b.objPath(), "attrib", "emulate_write_cache")...); err != nil {
		t.Fatal(err)
	}
	b.Attributes = map[string]string{"emulate_write_cache": "0"}

	rep, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err != nil {
		t.Fatal(err)
	}
	if got := liveWCE(t, fs, b); got != "1" {
		t.Errorf("emulate_write_cache = %q, want it left at \"1\"", got)
	}
	if len(rep.Drift) != 1 || rep.Drift[0].Err == nil {
		t.Errorf("drift = %v, want one entry saying the mode is unknown", rep.Drift)
	}
}

// TestDiscoverRefusesAnUninterpretableInfoLine: only the info line shows the
// mode, and its format can change between kernels. BufferedIO=false claims that
// every write reaches stable storage, so it must not stand for "unknown".
func TestDiscoverRefusesAnUninterpretableInfoLine(t *testing.T) {
	stage := func(t *testing.T, info string) *Manager {
		t.Helper()
		root := t.TempDir()
		dir := filepath.Join(root, "core", "fileio_0", "vol0")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "wwn"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"udev_path":           "/var/lib/glitr/vol0.img\n",
			"wwn/vpd_unit_serial": "T10 VPD Unit Serial Number: aaaabbbbccccdddd\n",
			"info":                info + "\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return New(configfs.New(root))
	}

	for name, info := range map[string]string{
		"unknown mode": "Status: ACTIVATED  Max Queue Depth: 128  SectorSize: 512  Size: 1048576  Mode: Something-New",
		"no mode":      "Status: ACTIVATED  SectorSize: 512  Size: 1048576",
		"no size":      "Status: ACTIVATED  SectorSize: 512  Mode: O_DSYNC",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := stage(t, info).Discover(); err == nil {
				t.Error("an uninterpretable info line was accepted; the backing mode " +
					"would have defaulted to a durability claim")
			}
		})
	}

	// Both lines that the kernel writes must still work.
	for name, info := range map[string]string{
		"o_dsync":  "Status: ACTIVATED  SectorSize: 512  Size: 1048576  Mode: O_DSYNC",
		"buffered": "Status: ACTIVATED  SectorSize: 512  Size: 1048576  Mode: Buffered-WCE",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := stage(t, info).Discover()
			if err != nil {
				t.Fatalf("a real info line was refused: %v", err)
			}
			if len(cfg.Backstores) != 1 {
				t.Fatalf("discovered %d backstores, want 1", len(cfg.Backstores))
			}
			if want := info == "Status: ACTIVATED  SectorSize: 512  Size: 1048576  Mode: Buffered-WCE"; cfg.Backstores[0].BufferedIO != want {
				t.Errorf("BufferedIO = %v, want %v", cfg.Backstores[0].BufferedIO, want)
			}
		})
	}
}
