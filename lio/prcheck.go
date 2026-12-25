package lio

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// VerifyAPTPL compares the saved reservations of the backstores of cfg, the
// complete desired config, with those in force, and describes each difference.
// It only reads, and can be used at any time. Without SetSavedReservations there
// is nothing to compare, and it returns nil.
//
// The kernel saves the state at each PERSISTENT RESERVE OUT with APTPL, not when
// a registration ends with its mapping. So a saved registration without its
// mapping is expected to be missing, and is not reported. The loss of a
// reservation is, if other initiators are mapped, as it kept them out.
//
// The saved session identifier is compared with the one the registration has,
// not with the initiator's session now: see StrandedReservations.
func (m *Manager) VerifyAPTPL(cfg Config) []string {
	if m.saved == nil {
		return nil
	}
	var out []string
	for _, b := range cfg.Backstores {
		diffs := m.compareSaved(cfg, b)
		if len(diffs) > 0 {
			// A command between the reads looks like a difference too, but only once.
			diffs = m.compareSaved(cfg, b)
		}
		for _, d := range diffs {
			out = append(out, "backstore/"+string(b.Type)+"/"+b.Name+": "+d)
		}
	}
	return out
}

func (m *Manager) compareSaved(cfg Config, b Backstore) (diffs []string) {
	diff := func(format string, args ...any) { diffs = append(diffs, fmt.Sprintf(format, args...)) }
	saved, err := m.saved(b)
	if err != nil {
		diff("its saved SCSI-3 reservations can't be read, so whether they are in effect is UNKNOWN, and it "+
			"can't be created again: %v", err)
		return diffs
	}
	exports := exportsOf(cfg, b)
	want := recordsToStage(exports, saved.recs)
	h := holderOf(saved.recs)
	live, err := readPRState(m.fs, b)
	if err != nil {
		if len(want) > 0 || h.Holder {
			diff("it has saved SCSI-3 reservations, and whether they are in effect is UNKNOWN: %v", err)
		}
		return diffs
	}

	unmatched := map[PRRegistration]int{}
	for _, g := range live.Registrations {
		unmatched[g]++
	}
	take := func(r aptplRecord) bool {
		g := PRRegistration{Initiator: r.Initiator, ISID: r.ISID, Key: r.Key}
		if unmatched[g] == 0 {
			return false
		}
		unmatched[g]--
		return true
	}
	missing := map[string]bool{} // by initiator
	for _, r := range want {
		if take(r) {
			continue
		}
		missing[r.Initiator] = true
		if !live.Truncated {
			diff("%s (session id %q, mapped LUN %d) has a saved registration with key 0x%x that is NOT live: "+
				"it has to register again", r.Initiator, r.ISID, r.MappedLUN, r.Key)
		}
	}
	typ := holderOf(want).ResType
	if registrantsWrite(typ) {
		for _, r := range saved.recs {
			if !r.Detached && !r.exported(exports) {
				take(r) // its mapping may not have been removed yet
			}
		}
		for _, g := range live.Registrations {
			// One reported above with another key or session is not a second fault.
			if unmatched[g] > 0 && !missing[g.Initiator] {
				unmatched[g]--
				is := "NOT in the saved state"
				if slices.ContainsFunc(saved.recs, func(r aptplRecord) bool {
					return r.Detached && r.Initiator == g.Initiator && r.ISID == g.ISID && r.Key == g.Key
				}) {
					is = "saved as one that has ended, so it would NOT be restored"
				}
				diff("%s (session id %q) is registered with key 0x%x, which is %s: the saved "+
					"reservation (%s) lets in every registered initiator, so it may have kept this one out",
					g.Initiator, g.ISID, g.Key, is, prTypes[typ])
			}
		}
	}
	if live.Truncated && (len(missing) > 0 || registrantsWrite(typ)) {
		diff("the kernel's list of registrations is cut off or could not be parsed, so whether it has all " +
			"the saved ones, and no others, is UNKNOWN: READ KEYS from an initiator shows the keys")
	}
	if d := compareHolder(saved.recs, want, live, exports); d != "" {
		diffs = append(diffs, d)
	}
	return diffs
}

// compareHolder describes how the reservation in recs, the saved records, differs
// from the live one. want are the records that would be loaded now.
func compareHolder(recs, want []aptplRecord, live PRState, exports []export) string {
	h, res := holderOf(recs), live.Reservation
	mapped := h.exported(exports)
	others := slices.ContainsFunc(exports, func(e export) bool { return e.initiator != h.Initiator })
	switch {
	case restores(want, res), !h.Holder && res.Holder == "":
		return ""
	case !mapped && live.APTPLActive && res.known() && !res.SPC2:
		if restores(recs, res) {
			return fmt.Sprintf("the reservation held by %s is saved, but would not be restored with this "+
				"configuration, so a restart would lose it", res)
		}
		// The kernel answers GOOD even if it could not save the change.
		return fmt.Sprintf("the reservation held by %s is NOT in the saved state, so a restart would lose it, "+
			"although APTPL is active: the kernel saves it when an initiator registers again with APTPL", res)
	case !h.Holder, !mapped && !others:
		return ""
	}
	saved := fmt.Sprintf("the saved RESERVATION HOLDER is %s", h.reservation(h.ResType))
	if h.Detached {
		saved += ", which was detached since"
	} else if !mapped {
		saved += ", which is not mapped any more"
	}
	out := "initiators other than the holder"
	if registrantsWrite(h.ResType) {
		out = "initiators that are not registered"
	}
	switch {
	case res.Holder == "":
		return fmt.Sprintf("%s, but there is no reservation: it is NOT in effect and doesn't keep out %s", saved, out)
	case !res.known():
		return fmt.Sprintf("%s, but the type or target port of the one that %s holds could not be read: whether "+
			"it is the saved one is UNKNOWN", saved, res.Holder)
	}
	return fmt.Sprintf("%s, but another reservation is in force, held by %s: the saved one is NOT in effect, and "+
		"this one may let in %s", saved, res, out)
}

// restores reports whether loading staged gives the reservation live.
//
// Every registrant holds an All Registrants reservation, and the kernel passes
// the nominal holder on at a detach without saving that, so any of its records
// may be the live holder's.
func restores(staged []aptplRecord, live Reservation) bool {
	h := holderOf(staged)
	return h.Holder && slices.ContainsFunc(staged, func(r aptplRecord) bool {
		return (r.Holder || allRegistrants(h.ResType)) && r.reservation(h.ResType) == live
	})
}

// StrandedReservation is a reservation in force whose holder can't release it.
type StrandedReservation struct {
	Backstore Backstore
	Reservation
	// SessionISID is the identifier of the holder's session now, on the target
	// port that it registered through. Reservation.ISID is the one it needs.
	SessionISID string
}

func (s StrandedReservation) String() string {
	return fmt.Sprintf("backstore/%s/%s: %s can't release its reservation (%s): it registered in session id %s, and "+
		"now has session id %s. The reservation still keeps others out, and may be meant to. If not, REGISTER AND "+
		"IGNORE EXISTING KEY from any session, then PREEMPT or CLEAR", s.Backstore.Type, s.Backstore.Name,
		s.Holder, s.Type, s.ISID, s.SessionISID)
}

// StrandedReservations returns the reservations of cfg's backstores that are
// certain to be stranded. It only reads.
//
// The kernel takes a command on a reservation only from the session identifier
// (ISID) and target port of its registration (linux v6.6
// drivers/target/target_core_pr.c, __core_scsi3_locate_pr_reg). An initiator that
// logs out and in again can get another ISID; open-iscsi does. The restart of a
// target doesn't change it.
//
// The kernel shows only the last active session of an ACL. So nothing is reported
// for an initiator that may have others, as with multipath: if the target has
// more sessions than are shown, or their number is not known. Nor is it for a
// holder that is not logged in, as it may return with the same ISID, or for an All
// Registrants reservation, which any registrant can release. So this says nothing
// of a reservation that it doesn't return.
func (m *Manager) StrandedReservations(cfg Config) []StrandedReservation {
	var out []StrandedReservation
	for _, b := range cfg.Backstores {
		st, err := readPRState(m.fs, b)
		res := st.Reservation
		if err != nil || res.ISID == "" || !res.known() || res.AllRegistrants() {
			continue
		}
		isid := m.sessionISID(res.Target, res.TPGT, res.Holder)
		if isid == "" || isid == res.ISID || !m.showsEverySession(cfg, res.Target) {
			continue
		}
		// It may have changed while the sessions were counted.
		st, err = readPRState(m.fs, b)
		if err == nil && st.Reservation == res && m.sessionISID(res.Target, res.TPGT, res.Holder) == isid {
			out = append(out, StrandedReservation{Backstore: b, Reservation: res, SessionISID: isid})
		}
	}
	return out
}

// sessionISIDRE matches the session in an ACL's info attribute:
//
//	LIO Session ID: 1   ISID: 0x00 02 3d 00 00 01  TSIH: 1  SessionType: Normal
var sessionISIDRE = regexp.MustCompile(`ISID: 0x([0-9a-f]{2}(?: [0-9a-f]{2}){5})  TSIH`)

// parseSessionISID returns the ISID in an ACL's info attribute, or "".
func parseSessionISID(info string) string {
	f := sessionISIDRE.FindStringSubmatch(info)
	if f == nil {
		return ""
	}
	return strings.ReplaceAll(f[1], " ", "")
}

// sessionISID returns the ISID of the session that the kernel shows for an ACL, or
// "" if it shows none.
func (m *Manager) sessionISID(iqn string, tag int, initiator string) string {
	info, err := m.fs.ReadAttr(append(aclPath(iqn, tag, initiator), "info")...)
	if err != nil {
		return ""
	}
	return parseSessionISID(info)
}

// showsEverySession reports whether the ACLs of a target show as many sessions as
// it has. MEASURED on Azure Linux 3.0, kernel 6.6.144.1: the count is of the
// sessions there are, and goes back to 0 when they log out.
func (m *Manager) showsEverySession(cfg Config, iqn string) bool {
	shown := 0
	for _, t := range cfg.Targets {
		if t.IQN != iqn {
			continue
		}
		for _, g := range t.TPGs {
			// The kernel's ACLs, as cfg can have others.
			names, err := m.fs.ReadDir(append(tpgPath(iqn, g.Tag), "acls")...)
			if err != nil {
				return false
			}
			for _, n := range names {
				if m.sessionISID(iqn, g.Tag, n) != "" {
					shown++
				}
			}
		}
	}
	count, err := m.fs.ReadAttr(append(targetPath(iqn), "fabric_statistics", "iscsi_instance", "sessions")...)
	return err == nil && count == strconv.Itoa(shown)
}
