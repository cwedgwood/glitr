package main

import (
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
)

// TestMain runs applianced instead of the tests if runMain asked for it.
func TestMain(m *testing.M) {
	if os.Getenv("GLITR_TEST_MAIN") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// runMain runs applianced in a process of its own, because it exits. It returns
// what that printed, and the exit status.
func runMain(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "GLITR_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// TestServeRefusesBadFlagsFirst: before the lock, which can be taken, and the
// storage root, which it would create.
func TestServeRefusesBadFlagsFirst(t *testing.T) {
	for flag, val := range map[string]string{"-iqn": "disk1", "-portals": "0.0.0.0,10.0.0.1"} {
		dir := t.TempDir()
		out, status := runMain(t, "serve", "-lock", filepath.Join(dir, "lock"), "-root", filepath.Join(dir, "root"), flag, val)
		if status != 1 || !strings.Contains(out, "lifecycle.startup_failed") || !strings.Contains(out, flag) {
			t.Errorf("%s %s: exit status %d, printed %s", flag, val, status, out)
		}
		if made, err := os.ReadDir(dir); err != nil || len(made) > 0 {
			t.Errorf("%s %s: refused after making %v (%v)", flag, val, made, err)
		}
	}
}

func TestPreflightPort(t *testing.T) {
	for port, want := range map[string]string{"0": "", "65537": "FATAL"} {
		out, _ := runMain(t, "preflight", "-port", port, "-listen", "127.0.0.1:0")
		line := ""
		for l := range strings.Lines(out) {
			if strings.Contains(l, "port:iscsi") {
				line = l
			}
		}
		if !strings.Contains(out, "port:rest") || (line == "") != (want == "") || !strings.Contains(line, want) {
			t.Errorf("-port %s: want %q for the port, got:\n%s", port, want, out)
		}
	}
}

// TestExtraArgsAreRefused: a space where a comma belongs must not drop a portal.
func TestExtraArgsAreRefused(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		refused string
	}{
		{[]string{"-portals", "10.10.0.1:3260", "10.10.0.11:3260"}, "10.10.0.11:3260"},
		{[]string{"-portals", "10.10.0.1:3260,10.10.0.11:3260"}, ""},
		{nil, ""},
	} {
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		fs.String("portals", "0.0.0.0", "")
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		err := extraArgsError(fs)
		if (err != nil) != (tc.refused != "") || err != nil && !strings.Contains(err.Error(), tc.refused) {
			t.Errorf("%q: got %v, want %q refused", tc.args, err, tc.refused)
		}
	}
}

// TestServeFlagRanges: as a uint16, 65537 is port 1, and a negative interval
// would turn the fencing check off.
func TestServeFlagRanges(t *testing.T) {
	for _, tc := range []struct {
		port     int
		interval time.Duration
		ok       bool
	}{
		{1, 0, true},
		{65535, time.Second, true},
		{0, time.Second, false},
		{-1, time.Second, false},
		{65537, time.Second, false},
		{3260, -time.Second, false},
	} {
		if err := checkServeFlags(tc.port, tc.interval); (err == nil) != tc.ok {
			t.Errorf("-port %d -pr-recheck-interval %s: %v, want accepted %t", tc.port, tc.interval, err, tc.ok)
		}
	}
}

// TestInspectSaysWhenTheHolderIsUnknown: an answer inspect can't read is not
// "no reservation held".
func TestInspectSaysWhenTheHolderIsUnknown(t *testing.T) {
	b := lio.Backstore{Type: lio.FileIO, HBA: 0, Name: "vol"}
	for _, tc := range []struct{ holder, regs, want string }{
		{"No SPC-3 Reservation holder", "None", ""},
		{"No SPC-3 Reservation holder", "iSCSI Node: iqn.x:a Key: 0x0000000000000001 PRgen: 0x00000000", "no reservation held"},
		{"SPC-3 Reservation: iSCSI Initiator: iqn.x:a", "iSCSI Node: iqn.x:a Key: 0x0000000000000001 PRgen: 0x00000000",
			"RESERVED by iqn.x:a [Write Exclusive Access]; 1 registration(s)"},
		{"SPC-2 Reservation: iSCSI Initiator: iqn.x:a", "None", "RESERVED by iqn.x:a; 0 registration(s)"},
		{"something new", "None", "UNREADABLE"},
		{"something new", "iSCSI Node: iqn.x:a Key: 0x0000000000000001 PRgen: 0x00000000", "UNREADABLE"},
	} {
		root := t.TempDir()
		pr := filepath.Join(root, "core", "fileio_0", "vol", "pr")
		if err := os.MkdirAll(pr, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, v := range map[string]string{"res_holder": tc.holder,
			"res_pr_type":             "SPC-3 Reservation Type: Write Exclusive Access",
			"res_pr_registered_i_pts": "SPC-3 PR Registrations:\n" + tc.regs} {
			if err := os.WriteFile(filepath.Join(pr, name), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got := describePR(lio.New(configfs.New(root)), b)
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("holder %q, registrations %q: got %q, want %q", tc.holder, tc.regs, got, tc.want)
		}
	}
}

// TestInspectDoesNotPromiseThatAPTPLPersists: the bit stays set when a later
// save fails (linux v6.6.144 drivers/target/target_core_pr.c:2026).
func TestInspectDoesNotPromiseThatAPTPLPersists(t *testing.T) {
	root := t.TempDir()
	pr := filepath.Join(root, "core", "fileio_0", "vol", "pr")
	if err := os.MkdirAll(pr, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{"res_holder": "No SPC-3 Reservation holder",
		"res_pr_registered_i_pts": "SPC-3 PR Registrations:\niSCSI Node: iqn.x:a Key: 0x01",
		"res_aptpl_active":        "APTPL Bit Status: Activated"} {
		if err := os.WriteFile(filepath.Join(pr, name), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := describePR(lio.New(configfs.New(root)), lio.Backstore{Type: lio.FileIO, HBA: 0, Name: "vol"})
	if !strings.Contains(got, "APTPL active") || strings.Contains(got, "persists") {
		t.Errorf("got %q, want the bit reported without a promise", got)
	}
}

// TestInspectSaysWhenOrphansCannotBeChecked: silence means none were found.
func TestInspectSaysWhenOrphansCannotBeChecked(t *testing.T) {
	var out strings.Builder
	reportOrphanPRState(&out, lio.New(configfs.New(t.TempDir())), lio.Config{})
	if !strings.Contains(out.String(), "cannot check") {
		t.Errorf("printed %q with dbroot unreadable", out.String())
	}
}
