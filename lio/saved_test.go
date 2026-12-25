package lio

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// savedFile is what the kernel saves after two initiators registered and the
// second took a Write Exclusive, Registrants Only reservation: a capture, with
// the fields of core_scsi3_update_aptpl_buf (linux v6.6
// drivers/target/target_core_pr.c), which writes res_type and res_scope for the
// holder only.
const savedFile = `PR_REG_START: 0
initiator_fabric=iSCSI
initiator_node=iqn.1993-08.org.debian:01:glitr-init-b
initiator_sid=00023d000001
sa_res_key=48059
res_holder=0
res_all_tg_pt=0
mapped_lun=40
target_fabric=iSCSI
target_node=iqn.2026-01.dev.glitr:appliance
tpgt=1
port_rtpi=1
target_lun=0
PR_REG_END: 0
PR_REG_START: 1
initiator_fabric=iSCSI
initiator_node=iqn.1993-08.org.debian:01:glitr-init-a
initiator_sid=00023d000001
sa_res_key=43690
res_holder=1
res_type=05
res_scope=00
res_all_tg_pt=0
mapped_lun=40
target_fabric=iSCSI
target_node=iqn.2026-01.dev.glitr:appliance
tpgt=1
port_rtpi=1
target_lun=0
PR_REG_END: 1
` + "\x00"

// savedText frames comma-joined records as the kernel saves them.
func savedText(recs ...string) string {
	if len(recs) == 0 {
		return "No Registrations or Reservations\x00"
	}
	out := ""
	for i, r := range recs {
		out += fmt.Sprintf("PR_REG_START: %d\n%s\nPR_REG_END: %d\n", i, strings.ReplaceAll(r, ",", "\n"), i)
	}
	return out + "\x00"
}

// supply gives m saved reservations as comma-joined records.
func supply(m *Manager, fn func(Backstore) ([]string, error)) {
	m.SetSavedReservations(func(b Backstore) (SavedReservations, error) {
		text, err := fn(b)
		if err != nil {
			return SavedReservations{}, err
		}
		recs, err := parseSaved(savedText(text...))
		return SavedReservations{recs}, err
	})
}

// detach marks the registrations of initiators as ended in what m is given for b.
func detach(m *Manager, b Backstore, initiators ...string) {
	saved := m.saved
	m.SetSavedReservations(func(bs Backstore) (SavedReservations, error) {
		s, err := saved(bs)
		if bs.Name == b.Name {
			s = s.Ended(initiators...)
		}
		return s, err
	})
}

func TestSavedReservationsAreReadInFull(t *testing.T) {
	recs, err := parseSaved(savedFile)
	if err != nil || len(recs) != 2 {
		t.Fatalf("read %+v, %v, want two registrations", recs, err)
	}
	want := aptplRecord{InitiatorFabric: "iSCSI", Initiator: "iqn.1993-08.org.debian:01:glitr-init-a",
		ISID: "00023d000001", Key: 43690, Holder: true, ResType: prTypeWriteExclusiveRegOnly, MappedLUN: 40,
		TargetFabric: "iSCSI", Target: "iqn.2026-01.dev.glitr:appliance", TPGT: 1, RTPI: 1}
	if recs[1] != want {
		t.Errorf("read the holder as\n%+v, want\n%+v", recs[1], want)
	}
	if recs[0].Holder || recs[0].Key != 48059 {
		t.Errorf("read the other as %+v", recs[0])
	}
	// The kernel ends the placeholder with a newline only when APTPL is turned
	// off (core_scsi3_update_and_write_aptpl).
	for _, none := range []string{"No Registrations or Reservations\x00", "No Registrations or Reservations\n\x00"} {
		if recs, err := parseSaved(none); err != nil || len(recs) != 0 {
			t.Errorf("%q read as %+v, %v, want nothing saved", none, recs, err)
		}
	}
}

func TestDamagedSavedReservationsAreRefused(t *testing.T) {
	with := func(old, new string) string {
		t.Helper()
		if !strings.Contains(savedFile, old) {
			t.Fatalf("no %q to replace", old)
		}
		return strings.Replace(savedFile, old, new, 1)
	}
	cases := map[string]string{
		"only a NUL":           "\x00",
		"only blank lines":     "\n\n\x00",
		"two final NULs":       "No Registrations or Reservations\n\x00\x00",
		"NUL in the text":      "No Registrations\x00 or Reservations\n\x00",
		"NUL in a field":       with("res_type=05", "res_type=0\x005"),
		"not framed":           "initiator_node=iqn.x:a\nsa_res_key=1\n\x00",
		"first block missing":  savedFile[strings.Index(savedFile, "PR_REG_START: 1"):],
		"line after a block":   with("PR_REG_END: 1\n", "PR_REG_END: 1\nleftover\n"),
		"field after a block":  with("PR_REG_END: 1\n", "PR_REG_END: 1\ntpgt=1\n"),
		"wrong start":          with("PR_REG_START: 1", "PR_REG_START: 0"),
		"wrong end":            with("PR_REG_END: 1", "PR_REG_END: 0"),
		"no start":             with("PR_REG_START: 1\n", ""),
		"no end":               with("PR_REG_END: 0\n", ""),
		"last block cut":       with("PR_REG_END: 1\n", ""),
		"empty block":          with("PR_REG_START: 0\n", "PR_REG_START: 0\nPR_REG_END: 0\n"),
		"not a field":          with("tpgt=1", "tpgt=1\n<<corrupt>>"),
		"repeated field":       with("tpgt=1", "tpgt=1\ntpgt=1"),
		"unknown field":        with("initiator_sid", "initiator_sjd"),
		"comma in a name":      with("glitr-init-b", "glitr-init-b,res_holder=1"),
		"space in a name":      with("glitr-init-b", "glitr init-b"),
		"control character":    with("glitr-init-b", "glitr\x7finit-b"),
		"empty name":           with("iqn.1993-08.org.debian:01:glitr-init-b", ""),
		"zero key":             with("sa_res_key=48059", "sa_res_key=0"),
		"key in hex":           with("sa_res_key=48059", "sa_res_key=0xbbbb"),
		"res_holder not a bit": with("res_holder=0", "res_holder=2"),
		"all_tg_pt not a bit":  with("res_all_tg_pt=0", "res_all_tg_pt=2"),
		"negative tpgt":        with("tpgt=1", "tpgt=-1"),
		"oversized tpgt":       with("tpgt=1", "tpgt=65537"),
		"negative LUN":         with("mapped_lun=40", "mapped_lun=-1"),
		"oversized LUN":        with("target_lun=0", "target_lun=9223372036854775808"),
		"oversized port":       with("port_rtpi=1", "port_rtpi=65536"),
		"short session id":     with("00023d000001", "00023d00000"),
		"session id not hex":   with("00023d000001", "00023d00000g"),
		"unknown type":         with("res_type=05", "res_type=02"),
		"scope not the unit":   with("res_scope=00", "res_scope=01"),
		"type on no holder":    with("res_holder=0", "res_holder=0\nres_type=05"),
		"second holder":        with("res_holder=0", "res_holder=1\nres_type=05\nres_scope=00"),
	}
	for line := range strings.SplitSeq(savedFile[strings.Index(savedFile, "PR_REG_START: 1"):], "\n") {
		// A registration can have been made without a session identifier.
		if k, _, ok := strings.Cut(line, "="); ok && k != "initiator_sid" {
			i := strings.LastIndex(savedFile, line+"\n")
			cases["no "+k] = savedFile[:i] + savedFile[i+len(line)+1:]
		}
	}
	for name, text := range cases {
		if recs, err := parseSaved(text); err == nil {
			t.Errorf("%s: read as %+v", name, recs)
		}
	}
}

// TestSavedRecordIsLoadedInTheKernelsTerms: the kernel ignores a number it can't
// read, and an upper case session identifier never matches a session.
func TestSavedRecordIsLoadedInTheKernelsTerms(t *testing.T) {
	want := savedRec(iqnA, 1, 0, false)
	recs, err := parseSaved(savedText(strings.NewReplacer("tpgt=1", "tpgt=01", "mapped_lun=0", "mapped_lun=00",
		"port_rtpi=1", "port_rtpi=08", "00023d", "00023D").Replace(want)))
	if err != nil {
		t.Fatal(err)
	}
	if got := recs[0].metadata(); got != strings.Replace(want, "port_rtpi=1", "port_rtpi=8", 1) {
		t.Errorf("loaded as %q", got)
	}
}

func TestReadSavedReservations(t *testing.T) {
	dir := t.TempDir()
	if s, err := ReadSavedReservations(dir, testWWN); err == nil {
		t.Errorf("read %+v from a missing directory", s)
	}
	if err := os.Mkdir(filepath.Join(dir, "pr"), 0o755); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadSavedReservations(dir, testWWN); err != nil || len(s.recs) != 0 {
		t.Errorf("no file: %+v, %v, want nothing saved", s, err)
	}
	for _, wwn := range []string{"", "../aptpl_" + testWWN, strings.ToUpper("abcdef0123456789")} {
		if s, err := ReadSavedReservations(dir, wwn); err == nil {
			t.Errorf("read %+v for malformed serial %q", s, wwn)
		}
	}
	// A file cut between two registrations is still well formed but for the NUL.
	for n := range len(savedFile) + 1 {
		if err := os.WriteFile(APTPLPath(dir, testWWN), []byte(savedFile[:n]), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := ReadSavedReservations(dir, testWWN)
		if whole := n == len(savedFile); (err == nil) != whole || s.Reserved() != whole {
			t.Errorf("%d of %d bytes: %+v, %v", n, len(savedFile), s, err)
		}
	}
	if os.Geteuid() == 0 {
		return // root can read it
	}
	if err := os.Chmod(APTPLPath(dir, testWWN), 0); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadSavedReservations(dir, testWWN); err == nil {
		t.Errorf("read %+v from an unreadable file", s)
	}
}

// TestEndedMarksAndKeepsTheRecords: what ended still says what was reserved, and
// for an All Registrants reservation the others go on holding it.
func TestEndedMarksAndKeepsTheRecords(t *testing.T) {
	recs, err := parseSaved(savedFile)
	if err != nil {
		t.Fatal(err)
	}
	was := slices.Clone(recs)
	s := SavedReservations{recs}.Ended(was[1].Initiator).Ended("iqn.x:unknown")
	if len(s.recs) != 2 || s.recs[0].Detached || !s.recs[1].Detached || !s.Reserved() {
		t.Errorf("marked %+v", s.recs)
	}
	if !slices.Equal(recs, was) {
		t.Errorf("the original changed to %+v", recs)
	}
}
