package lio

import (
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// stagePR writes attributes of b's pr directory.
func stagePR(t *testing.T, fs *configfs.FS, b Backstore, attrs map[string]string) {
	t.Helper()
	for attr, v := range attrs {
		if err := stageAttr(fs, v, append(b.objPath(), "pr", attr)...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPRState(t *testing.T) {
	const (
		// Captured on Azure Linux 3.0, kernel 6.6.144.1.
		regs = `SPC-3 PR Registrations:
iSCSI Node: iqn.1993-08.org.debian:01:glitr-init-a,i,0x00023d000004 Key: 0x000000000000aaaa PRgen: 0x00000000
iSCSI Node: iqn.1993-08.org.debian:01:glitr-init-b,i,0x00023d000002 Key: 0x000000000000bbbb PRgen: 0x00000001`
		held = "SPC-3 Reservation: iSCSI Initiator: " + iqnA
		wero = "Write Exclusive Access, Registrants Only"
	)
	port := func(st Reservation) Reservation { st.Target, st.TPGT = testTargetIQN, 2; return st }
	for name, tc := range map[string]struct {
		holder string
		want   Reservation
		fails  bool
	}{
		"held":            {holder: held + ",i,0x00023d000004", want: port(Reservation{Holder: iqnA, ISID: "00023d000004", Type: wero})},
		"for any session": {holder: held, want: port(Reservation{Holder: iqnA, Type: wero})},
		"SPC-2":           {holder: "SPC-2 Reservation: iSCSI Initiator: " + iqnA, want: Reservation{Holder: iqnA, SPC2: true}},
		"none":            {holder: "No SPC-3 Reservation holder"},
		// None of these may read as no reservation, nor as one of any session.
		"empty":                 {holder: "", fails: true},
		"not emulated":          {holder: "SPC_RESERVATIONS_DISABLED", fails: true},
		"passed through":        {holder: "Passthrough", fails: true},
		"session identifier":    {holder: held + ",i,0x", fails: true},
		"short session":         {holder: held + ",i,0x0002", fails: true},
		"long session":          {holder: held + ",i,0x00023d00000400", fails: true},
		"no initiator":          {holder: "SPC-3 Reservation: iSCSI Initiator: ", fails: true},
		"something after it":    {holder: held + ",i,0x00023d000004 more", fails: true},
		"none, and one as well": {holder: "No SPC-3 Reservation holder\n" + held, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := testBackstore()
			root := t.TempDir()
			stageBackstoreDir(t, root, b)
			m := New(configfs.New(root))
			stagePR(t, m.fs, b, map[string]string{
				"res_pr_registered_i_pts": regs,
				"res_holder":              tc.holder,
				"res_pr_type":             "SPC-3 Reservation Type: " + wero,
				"res_aptpl_active":        "APTPL Bit Status: Activated",
			})
			stageHolderPort(t, m.fs, b, testTargetIQN, 2)
			st, err := m.PRState(b)
			if tc.fails {
				if err == nil {
					t.Errorf("read as %+v", st)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if st.Reservation != tc.want || !st.APTPLActive || st.Truncated || !slices.Equal(st.Registrations, []PRRegistration{
				{iqnA, "00023d000004", 0xaaaa}, {iqnB, "00023d000002", 0xbbbb},
			}) {
				t.Errorf("got %+v, want %+v", st, tc.want)
			}
		})
	}
}

// Without a session identifier the registration takes commands from any session.
func TestRegistrationForAnySession(t *testing.T) {
	regs, complete := parseRegistrations("SPC-3 PR Registrations:\niSCSI Node: " + iqnA +
		" Key: 0x000000000000aaaa PRgen: 0x00000000")
	if !complete || !slices.Equal(regs, []PRRegistration{{Initiator: iqnA, Key: 0xaaaa}}) {
		t.Errorf("got %+v, complete %v", regs, complete)
	}
}

// The fields of a line are two spaces or more apart, and the bytes of the
// identifier one.
func TestParseSessionISID(t *testing.T) {
	// Captured on Azure Linux 3.0, kernel 6.6.144.1.
	const info = `InitiatorName: iqn.1993-08.org.debian:01:glitr-init-a
InitiatorAlias: initiator
LIO Session ID: 1   ISID: 0x00 02 3d 00 00 01  TSIH: 1  SessionType: Normal
Session State: TARG_SESS_STATE_LOGGED_IN`
	for in, want := range map[string]string{
		info: "00023d000001",
		strings.Replace(info, " 00 01  TSIH", "  TSIH", 1):          "",
		strings.Replace(info, " 00 01  TSIH", " 00 01 02  TSIH", 1): "",
		strings.Replace(info, "  TSIH", "  AB CD  TSIH", 1):         "",
		"InitiatorName: " + iqnA + "\nNo active iSCSI Session":      "",
	} {
		if got := parseSessionISID(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
