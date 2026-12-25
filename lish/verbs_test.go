package lish

import (
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
)

// TestVerbMutatesClassification pins which verbs need the writer lock. A read-only
// one that took it could not run while applianced does.
func TestVerbMutatesClassification(t *testing.T) {
	for verb, want := range map[string]bool{
		"save": false, "saveconfig": false, "tree": false, "ls": false, "info": false, "get": false,
		"cd": false, "pwd": false, "help": false, "?": false, "exit": false, "quit": false,
		"restore": true, "restoreconfig": true, "clear": true, "clearconfig": true,
		"create": true, "delete": true, "set": true, "enable": true, "disable": true, "map": true, "unmap": true,
		"some-verb-invented-later": true,
	} {
		if got := verbMutates(verb); got != want {
			t.Errorf("verbMutates(%q) = %t, want %t", verb, got, want)
		}
	}
}

// TestParsePortRefusesOutOfRange is the regression test for a truncation
// CodeQL found on its first run against the public repository.
//
// strconv.Atoi returns an int, and narrowing it with uint16(...) silently
// wraps: "70000" became 4464, so the shell created a portal on a port nobody
// asked for. lio.Portal.Port was made a uint16 so that value could not be
// represented -- and a mechanical conversion at the parse boundary put the bug
// back at the one place untrusted input arrives.
func TestParsePortRefusesOutOfRange(t *testing.T) {
	for _, bad := range []string{"70000", "65536", "-1", "4294967296", "", "http", "3260x"} {
		if got, err := parsePort(bad); err == nil {
			t.Errorf("parsePort(%q) = %d, want an error", bad, got)
		}
	}
	for in, want := range map[string]uint16{"0": 0, "1": 1, "3260": 3260, "65535": 65535} {
		got, err := parsePort(in)
		if err != nil {
			t.Errorf("parsePort(%q): %v", in, err)
		}
		if got != want {
			t.Errorf("parsePort(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestParseMappedLUN(t *testing.T) {
	for in, want := range map[string]lio.MappedLUN{
		"2 1":       {Index: 2, TPGLUN: 1},
		"2 1 rw":    {Index: 2, TPGLUN: 1},
		"2 1 false": {Index: 2, TPGLUN: 1},
		"2 1 ro":    {Index: 2, TPGLUN: 1, WriteProtect: true},
		"2 1 true":  {Index: 2, TPGLUN: 1, WriteProtect: true},
	} {
		if got, err := parseMappedLUN(strings.Fields(in)); err != nil || got != want {
			t.Errorf("map %s = %+v, %v; want %+v", in, got, err, want)
		}
	}
	// A mistyped read-only flag must not become a writable mapping.
	for _, in := range []string{"2 1 r0", "2 1 RO", "2 1 readonly", "2 1 ro extra", "2"} {
		if got, err := parseMappedLUN(strings.Fields(in)); err == nil {
			t.Errorf("map %s was accepted as %+v", in, got)
		}
	}
}
