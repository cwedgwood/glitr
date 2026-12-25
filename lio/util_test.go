package lio

import (
	"net/netip"
	"testing"
)

func TestParseInfo(t *testing.T) {
	// The real shape: "SectorSize:" comes first, then the backing filename.
	line := func(dev, tail string) string {
		return "Status: ACTIVATED  Max Queue Depth: 0  SectorSize: 512  " +
			"HwMaxSectors: 16384\n        TCM FILEIO ID: 0        File: " + dev + tail
	}
	for _, tc := range []struct {
		name, info string
		size       int64
		mode       string
	}{
		{"write-through", line("/x.img", "  Size: 134217728  Mode: O_DSYNC Async: 0\n"), 134217728, "O_DSYNC"},
		{"buffered", line("/x.img", "  Size: 4096  Mode: Buffered-WCE Async: 0"), 4096, "Buffered-WCE"},
		{"fields in the filename", line("/x  Size: 1  Mode: O_DSYNC Async: 0",
			"  Size: 4096  Mode: Buffered-WCE Async: 0"), 4096, "Buffered-WCE"},
		{"unknown mode", line("/x.img", "  Size: 4096  Mode: DirectIO Async: 0"), 4096, ""},
		{"no mode", line("/x.img", "  Size: 4096"), -1, ""},
		{"no size", line("/x.img", "  Mode: O_DSYNC Async: 0"), -1, ""},
		{"size overflow", line("/x.img", "  Size: 99999999999999999999  Mode: O_DSYNC Async: 0"), -1, ""},
	} {
		if size, mode := parseInfo(tc.info); size != tc.size || mode != tc.mode {
			t.Errorf("%s: parseInfo = %d, %q; want %d, %q", tc.name, size, mode, tc.size, tc.mode)
		}
	}
}

func TestIsHex16(t *testing.T) {
	ok := []string{"1234567890abcdef", "00112233445566aa", "ffffffffffffffff"}
	bad := []string{"", "1234", "1234567890ABCDEF", "1234567890abcdeg",
		"1234567890abcdef0", "deadbeef-cafe-0001"}
	for _, s := range ok {
		if !isHex16(s) {
			t.Errorf("isHex16(%q) = false; want true", s)
		}
	}
	for _, s := range bad {
		if isHex16(s) {
			t.Errorf("isHex16(%q) = true; want false", s)
		}
	}
}

func TestBackstoreWWNValidation(t *testing.T) {
	for wwn, valid := range map[string]bool{"": false, "1234567890abcdef": true, "NOThex": false} {
		b := Backstore{Type: FileIO, Name: "d0", Dev: "/tmp/d0.img", WWN: wwn}
		if err := b.validate(); (err == nil) != valid {
			t.Errorf("serial %q: %v, want valid %v", wwn, err, valid)
		}
	}
}

// mustAddr parses a literal test address. Panics: a malformed constant in a
// test is a bug in the test, not a condition to handle.
func mustAddr(s string) netip.Addr { return netip.MustParseAddr(s) }
