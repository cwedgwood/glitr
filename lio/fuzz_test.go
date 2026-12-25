package lio

import (
	"strings"
	"testing"
)

// These parse text from the kernel. The seeds are its output, where the table
// tests have any, and inputs that failed.

func FuzzParseHolder(f *testing.F) {
	f.Add("SPC-3 Reservation: iSCSI Initiator: iqn.1993-08.org.debian:01:a,i,0x00023d000004")
	f.Add("SPC-2 Reservation: iSCSI Initiator: iqn.1993-08.org.debian:01:a")
	f.Add("No SPC-3 Reservation holder")
	f.Add("SPC-3 Reservation: iSCSI Initiator: iqn.x:a,i,0x") // the crasher
	f.Add("SPC-3 Reservation: iSCSI Initiator: iqn.x:a,i,0x   ")
	f.Fuzz(func(t *testing.T, s string) {
		r, ok := parseHolder(s)
		if !ok && r != (Reservation{}) {
			t.Fatalf("parseHolder(%q) = %+v, but not ok", s, r)
		}
		if ok && r.Holder == "" && s != noHolder {
			t.Fatalf("parseHolder(%q) says that there is no reservation", s)
		}
		if r.ISID != "" && !isidRE.MatchString(r.ISID) {
			t.Fatalf("parseHolder(%q) has session id %q", s, r.ISID)
		}
	})
}

func FuzzParseSessionISID(f *testing.F) {
	f.Add("InitiatorName: iqn.1993-08.org.debian:01:a\n" +
		"LIO Session ID: 1   ISID: 0x00 02 3d 00 00 01  TSIH: 1  SessionType: Normal")
	f.Add("InitiatorName: iqn.x:a\nNo active iSCSI Session")
	f.Add("LIO Session ID: 1   ISID: 0x00 02  TSIH: 1  SessionType: Normal")
	f.Fuzz(func(t *testing.T, s string) {
		if got := parseSessionISID(s); got != "" && !isidRE.MatchString(got) {
			t.Fatalf("parseSessionISID(%q) = %q", s, got)
		}
	})
}

func FuzzParseSaved(f *testing.F) {
	f.Add(savedFile)
	f.Add("No Registrations or Reservations\x00")
	f.Add("PR_REG_START: 0\nPR_REG_END: 0\n\x00")
	f.Add("")
	f.Fuzz(func(t *testing.T, s string) {
		recs, err := parseSaved(s)
		if err != nil && recs != nil {
			t.Fatalf("parseSaved(%q) returned records and %v", s, err)
		}
		if err == nil && len(recs) == 0 && !strings.Contains(s, "No Registrations") {
			t.Fatalf("parseSaved(%q) read text that does not say so as nothing saved", s)
		}
		for _, r := range recs {
			// What is loaded must read back as what was saved.
			again, err := newRecord(fieldsOf(r.metadata()))
			if err != nil || again != r {
				t.Fatalf("%+v is loaded as %q, which is %+v, %v", r, r.metadata(), again, err)
			}
		}
	})
}

func fieldsOf(rec string) map[string]string {
	fields := map[string]string{}
	for f := range strings.SplitSeq(rec, ",") {
		k, v, _ := strings.Cut(f, "=")
		fields[k] = v
	}
	return fields
}

func FuzzParseRegistrations(f *testing.F) {
	f.Add("SPC-3 PR Registrations:\n" +
		"iSCSI Node: iqn.x:a,i,0x00023d000004 Key: 0x000000000000aaaa PRgen: 0x00000000")
	f.Add("SPC-3 PR Registrations:\nNone")
	f.Add("SPC-3 PR Registrations:")
	f.Add("")
	f.Add("iSCSI Node:")
	f.Fuzz(func(t *testing.T, s string) {
		regs, complete := parseRegistrations(s)
		// Reading no registrations out of text that does not say so would
		// report a list the kernel never gave as proof that there are none.
		if complete && len(regs) == 0 && !strings.Contains(s, "None") {
			t.Fatalf("parseRegistrations(%q): no registrations, but called complete", s)
		}
	})
}

func FuzzParsePortal(f *testing.F) {
	f.Add("10.0.0.1:3260")
	f.Add("[fd00:10:10::1]:3260")
	f.Add("[fe80::1%eth0]:3260")
	f.Add("0.0.0.0:3260")
	f.Add("[::]:3260")
	f.Add(":")
	f.Fuzz(func(t *testing.T, s string) {
		p, ok := ParsePortal(s)
		if !ok {
			return
		}
		// The kernel names a portal by this string, so it must read back as the
		// same portal.
		if got := p.String(); got != s {
			if _, ok2 := ParsePortal(got); !ok2 {
				t.Fatalf("ParsePortal(%q) -> %q, which does not re-parse", s, got)
			}
		}
	})
}

func FuzzParseInfoLine(f *testing.F) {
	f.Add("TCM FILEIO ID: 0  File: /var/lib/glitr/x.img  Size: 134217728  Mode: O_DSYNC  Async: 0")
	f.Add("TCM FILEIO ID: 0  File: /x.img  Size: 1  Mode: Buffered-WCE  Async: 0")
	f.Add("Mode:")
	f.Add("Size:")
	f.Fuzz(func(t *testing.T, s string) {
		sz, mode := parseInfo(s)
		// There are two modes. Anything else must come back empty.
		if mode != "" && mode != "O_DSYNC" && mode != "Buffered-WCE" {
			t.Fatalf("parseInfo(%q) mode = %q: not a mode the kernel emits", s, mode)
		}
		// -1 means that there is no size to read.
		if sz < -1 || sz == -1 && mode != "" {
			t.Fatalf("parseInfo(%q) = %d, %q", s, sz, mode)
		}
	})
}

func FuzzParseTPGTAndLUN(f *testing.F) {
	f.Add("tpgt_1")
	f.Add("lun_0")
	f.Add("tpgt_")
	f.Add("lun_-1")
	f.Add("tpgt_99999999999999999999")
	f.Fuzz(func(t *testing.T, s string) {
		if n, ok := parseTPGT(s); ok && n < 0 {
			t.Fatalf("parseTPGT(%q) = %d: a negative tag would name a directory that cannot exist", s, n)
		}
		if n, ok := parseLUN(s); ok && n < 0 {
			t.Fatalf("parseLUN(%q) = %d: negative", s, n)
		}
	})
}
