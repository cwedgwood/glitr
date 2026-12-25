package lio

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// PRState is the SCSI-3 persistent reservation state of a backstore that the
// kernel has in force. What it saved can differ: see VerifyAPTPL.
type PRState struct {
	Registrations []PRRegistration
	// Truncated says that a registration can be missing from Registrations. The
	// kernel lists what fits in a page, about 17 long names, and doesn't say that
	// there are more (linux v6.6 drivers/target/target_core_configfs.c,
	// target_pr_res_pr_registered_i_pts_show).
	Truncated bool
	// Reservation is the zero value if there is none.
	Reservation Reservation
	// APTPLActive says that the kernel saves the state when it changes.
	APTPLActive bool
}

// PRRegistration is one registration. An initiator has one for each session that
// registered.
type PRRegistration struct {
	Initiator string
	// ISID is the identifier of the session that registered, 12 hex digits. If
	// it is "", the kernel takes commands from any session of the initiator.
	ISID string
	Key  uint64
}

// Reservation is a reservation in force.
type Reservation struct {
	// Holder is the initiator that has it, and ISID its registration's (see
	// PRRegistration). Under an All Registrants type, the kernel names one of
	// the holders.
	Holder, ISID string
	// Type is the kernel's wording, such as "Write Exclusive Access, Registrants
	// Only". It is "" if it could not be read.
	Type string
	// Target and TPGT are the target port that the holder registered through.
	// Target is "" if it could not be read.
	Target string
	TPGT   int
	// SPC2 marks one made with RESERVE. It has no type, registration or target
	// port, is never saved, and is not released when a mapping is removed.
	SPC2 bool
}

func (r Reservation) String() string {
	if r.SPC2 {
		return r.Holder + " (SPC-2)"
	}
	return fmt.Sprintf("%s (session id %q, %s tpgt_%d, %s)", r.Holder, r.ISID, r.Target, r.TPGT, r.Type)
}

// AllRegistrants reports whether every registrant holds r. The kernel then passes
// it on when its holder is unregistered or loses its mapping, and otherwise
// releases it (linux v6.6 drivers/target/target_core_pr.c,
// __core_scsi3_complete_pro_release).
func (r Reservation) AllRegistrants() bool {
	return r.Type == prTypes[prTypeWriteExclusiveAllReg] || r.Type == prTypes[prTypeExclusiveAccessAllReg]
}

// known reports whether enough was read to compare r with a saved reservation,
// which an SPC-2 one never is.
func (r Reservation) known() bool { return r.SPC2 || (r.Type != "" && r.Target != "") }

// SCSI-3 persistent reservation types (SPC-3 6.11.3.4).
const (
	prTypeWriteExclusive         = 0x01
	prTypeExclusiveAccess        = 0x03
	prTypeWriteExclusiveRegOnly  = 0x05
	prTypeExclusiveAccessRegOnly = 0x06
	prTypeWriteExclusiveAllReg   = 0x07
	prTypeExclusiveAccessAllReg  = 0x08
)

// prTypes is the kernel's wording of each type in pr/res_pr_type (linux v6.6
// drivers/target/target_core_pr.c, core_scsi3_pr_dump_type).
var prTypes = map[int]string{
	prTypeWriteExclusive:         "Write Exclusive Access",
	prTypeExclusiveAccess:        "Exclusive Access",
	prTypeWriteExclusiveRegOnly:  "Write Exclusive Access, Registrants Only",
	prTypeExclusiveAccessRegOnly: "Exclusive Access, Registrants Only",
	prTypeWriteExclusiveAllReg:   "Write Exclusive Access, All Registrants",
	prTypeExclusiveAccessAllReg:  "Exclusive Access, All Registrants",
}

func validPRType(t int) bool { return prTypes[t] != "" }

// registrantsWrite reports whether a reservation of type t lets in every
// registered initiator, not only its holder.
func registrantsWrite(t int) bool {
	return t == prTypeWriteExclusiveRegOnly || t == prTypeExclusiveAccessRegOnly || allRegistrants(t)
}

func allRegistrants(t int) bool {
	return t == prTypeWriteExclusiveAllReg || t == prTypeExclusiveAccessAllReg
}

// PRState reads the persistent reservation state of b. The reads are separate, so
// a change between them can show. If it is not certain whether there is a
// reservation, and whose, that is an error.
func (m *Manager) PRState(b Backstore) (PRState, error) { return readPRState(m.fs, b) }

func readPRState(fs *configfs.FS, b Backstore) (PRState, error) {
	read := func(attr string) (string, error) { return fs.ReadAttr(append(b.objPath(), "pr", attr)...) }
	fail := func(attr string, err error) (PRState, error) {
		return PRState{}, errf(KindConfigfs, "read", "backstore/"+b.Name+" pr/"+attr, err)
	}
	regs, err := read("res_pr_registered_i_pts")
	if err != nil {
		return fail("res_pr_registered_i_pts", err)
	}
	holder, err := read("res_holder")
	if err != nil {
		return fail("res_holder", err)
	}
	var st PRState
	var ok bool
	if st.Reservation, ok = parseHolder(holder); !ok {
		return fail("res_holder", fmt.Errorf("can't tell whether there is a reservation from %q", holder))
	}
	var complete bool
	st.Registrations, complete = parseRegistrations(regs)
	st.Truncated = !complete
	// These only add to it, so what can't be read is left out.
	if v, err := read("res_aptpl_active"); err == nil {
		st.APTPLActive = v == "APTPL Bit Status: Activated"
	}
	if r := &st.Reservation; r.Holder != "" && !r.SPC2 {
		if v, err := read("res_pr_type"); err == nil {
			r.Type = parsePRType(v)
		}
		if v, err := read("res_pr_holder_tg_port"); err == nil {
			r.Target, r.TPGT = parseHolderPort(v)
		}
	}
	return st, nil
}

// noHolder is all of pr/res_holder if there is no reservation (linux v6.6
// drivers/target/target_core_configfs.c, target_core_dev_pr_show_spc3_res).
const noHolder = "No SPC-3 Reservation holder"

// holderRE matches pr/res_holder if there is one. The kernel leaves out ",i,0x..."
// if any session will do (linux v6.6 drivers/target/target_core_pr.c,
// core_pr_dump_initiator_port).
//
//	SPC-3 Reservation: iSCSI Initiator: iqn.1993-08.org.debian:01:host,i,0x00023d000004
var holderRE = regexp.MustCompile(`^SPC-([23]) Reservation: \S+ Initiator: ([^\s,]+)(?:,i,0x([0-9a-f]{12}))?$`)

// parseHolder parses pr/res_holder. It is not ok if the text is neither of the
// two, which must not be taken for no reservation, nor for one of any session.
func parseHolder(s string) (r Reservation, ok bool) {
	if s == noHolder {
		return r, true
	}
	f := holderRE.FindStringSubmatch(s)
	if f == nil {
		return r, false
	}
	return Reservation{SPC2: f[1] == "2", Holder: f[2], ISID: f[3]}, true
}

// parsePRType parses pr/res_pr_type, or returns "".
func parsePRType(s string) string {
	_, typ, _ := strings.Cut(s, "SPC-3 Reservation Type: ")
	return typ
}

// holderPortRE matches pr/res_pr_holder_tg_port:
//
//	SPC-3 Reservation: iSCSI Target Node Endpoint: iqn.2026-01.example:t
//	SPC-3 Reservation: Relative Port Identifier Tag: 1 iSCSI Portal Group Tag: 1 iSCSI Logical Unit: 0
var holderPortRE = regexp.MustCompile(` Target Node Endpoint: (\S+)\n.* Portal Group Tag: (\d{1,5}) `)

func parseHolderPort(s string) (iqn string, tag int) {
	f := holderPortRE.FindStringSubmatch(s)
	if f == nil {
		return "", 0
	}
	tag, _ = strconv.Atoi(f[2]) // five digits always fit
	return f[1], tag
}

// prPageSize is where the kernel stops listing registrations.
var prPageSize = os.Getpagesize()

// prMaxRegLine is the longest line of that list. The kernel stops before a line
// that doesn't fit, so a list that was cut off can be shorter than the page by
// this much.
const prMaxRegLine = 384

// registrationRE matches one line of pr/res_pr_registered_i_pts.
var registrationRE = regexp.MustCompile(
	`^\S+ Node: ([^\s,]+)(?:,i,0x([0-9a-f]{12}))? Key: 0x([0-9a-f]{16}) PRgen: 0x[0-9a-f]{8}$`)

// parseRegistrations parses pr/res_pr_registered_i_pts, one line for each
// registration, or "None":
//
//	SPC-3 PR Registrations:
//	iSCSI Node: iqn.1993-08.org.debian:01:host,i,0x00023d000004 Key: 0x000000000000aaaa PRgen: 0x00000000
//
// Unless it is complete, a registration missing from regs may still exist.
func parseRegistrations(s string) (regs []PRRegistration, complete bool) {
	body, headed := strings.CutPrefix(s, "SPC-3 PR Registrations:")
	complete = headed && len(s) < prPageSize-prMaxRegLine
	if strings.TrimSpace(body) == "None" {
		return nil, complete
	}
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			continue
		}
		f := registrationRE.FindStringSubmatch(line)
		if f == nil {
			complete = false
			continue
		}
		key, _ := strconv.ParseUint(f[3], 16, 64) // 16 hex digits always fit
		regs = append(regs, PRRegistration{Initiator: f[1], ISID: f[2], Key: key})
	}
	return regs, complete && len(regs) > 0
}
