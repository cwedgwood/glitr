package lio

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// SavedReservations is the SCSI-3 persistent reservation state saved for one
// backstore: its registrations and which of them holds the reservation. The zero
// value has none.
type SavedReservations struct{ recs []aptplRecord }

// aptplRecord is one saved registration, with every field the kernel writes
// (linux v6.6 drivers/target/target_core_pr.c, core_scsi3_update_aptpl_buf).
type aptplRecord struct {
	InitiatorFabric string // initiator_fabric
	Initiator       string // initiator_node
	ISID            string // initiator_sid, absent if it registered without one
	Key             uint64 // sa_res_key
	Holder          bool   // res_holder
	ResType         int    // res_type, written only for the holder
	AllTG           int    // res_all_tg_pt, 0 or 1
	MappedLUN       int    // mapped_lun: the ACL's index, not the TPG LUN
	TargetFabric    string // target_fabric
	Target          string // target_node
	TPGT            int    // tpgt
	RTPI            int    // port_rtpi
	TargetLUN       int    // target_lun: the TPG LUN the mapped LUN points at

	// Detached is not saved. See SavedReservations.Ended.
	Detached bool
}

// isidRE matches a session identifier.
var isidRE = regexp.MustCompile(`^[0-9a-f]{12}$`)

// APTPLPath is the file under dbRoot (see Manager.DBRoot) where the kernel saves
// the reservations of the backstore with serial wwn. The kernel never reads it
// back or removes it.
func APTPLPath(dbRoot, wwn string) string {
	return filepath.Join(dbRoot, "pr", "aptpl_"+wwn)
}

// ReadSavedReservations reads what the kernel saved under dbRoot for the
// backstore with serial wwn.
//
// No file means that nothing was saved. Whatever else keeps the reservations
// from being known in full is an error: a missing directory (its disk may not be
// mounted), or a file that is unreadable, damaged or cut short. The kernel
// truncates the file before it writes it, so a crash can leave part of it, or
// nothing.
func ReadSavedReservations(dbRoot, wwn string) (SavedReservations, error) {
	if !isHex16(wwn) {
		return SavedReservations{}, fmt.Errorf("no saved SCSI-3 reservations for malformed serial %q", wwn)
	}
	path := APTPLPath(dbRoot, wwn)
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return SavedReservations{}, fmt.Errorf("the directory where SCSI-3 reservations are saved can't be used, so what "+
			"was reserved is not known: mount or restore it, or create it if nothing was reserved: %w", err)
	}
	defer dir.Close()
	data, err := dir.ReadFile(filepath.Base(path))
	if errors.Is(err, fs.ErrNotExist) {
		return SavedReservations{}, nil
	}
	if err != nil {
		return SavedReservations{}, fmt.Errorf("read %s: %w", path, err)
	}
	recs, err := parseSaved(string(data))
	if err != nil {
		return SavedReservations{}, fmt.Errorf("saved SCSI-3 reservations %s: %w", path, err)
	}
	return SavedReservations{recs}, nil
}

// Reserved reports whether a reservation was saved, not only registrations. It
// may have ended since: see Ended.
func (s SavedReservations) Reserved() bool { return holderOf(s.recs).Holder }

// Ended returns s with the registrations of initiators marked as ended since
// they were saved, because their mapping of the backstore was taken away on
// purpose, which the kernel doesn't save. They are not restored, even if the
// same mapping is there again, and a reservation that had only them as its
// holders is over. Without the mark, a reservation whose holder is not mapped as
// it was keeps the backstore from being served.
//
// Leave out an initiator that may still be registered: one with another mapping
// of the backstore, or mapped again before the kernel had removed the old
// mapping.
func (s SavedReservations) Ended(initiators ...string) SavedReservations {
	recs := slices.Clone(s.recs)
	for i := range recs {
		recs[i].Detached = recs[i].Detached || slices.Contains(initiators, recs[i].Initiator)
	}
	return SavedReservations{recs}
}

// parseSaved parses the kernel's file: blocks numbered from 0, of one field on a
// line, or a text saying that there are none, and a NUL.
//
//	PR_REG_START: 0
//	initiator_fabric=iSCSI
//	...
//	PR_REG_END: 0
//
// Anything else is an error. The kernel writes the text and its NUL together, so
// without the NUL the file was cut short, even where what is left parses.
func parseSaved(data string) ([]aptplRecord, error) {
	text, whole := strings.CutSuffix(data, "\x00")
	if !whole {
		return nil, fmt.Errorf("incomplete (%d bytes): it must end in a NUL", len(data))
	}
	if strings.TrimSpace(text) == "No Registrations or Reservations" {
		return nil, nil
	}
	var recs []aptplRecord
	var block map[string]string // the one being read
	reserved := false
	for n, line := range strings.Split(text, "\n") {
		switch {
		case line == "":
		case block == nil && line == fmt.Sprintf("PR_REG_START: %d", len(recs)):
			block = map[string]string{}
		case block != nil && line == fmt.Sprintf("PR_REG_END: %d", len(recs)):
			r, err := newRecord(block)
			if err != nil {
				return nil, fmt.Errorf("registration %d: %w", len(recs), err)
			}
			if r.Holder && reserved {
				return nil, fmt.Errorf("registration %d is a second reservation holder", len(recs))
			}
			reserved = reserved || r.Holder
			recs, block = append(recs, r), nil
		default:
			k, v, _ := strings.Cut(line, "=")
			if _, again := block[k]; block == nil || again {
				return nil, fmt.Errorf("line %d: %q is out of place", n+1, line)
			}
			block[k] = v
		}
	}
	if block != nil || len(recs) == 0 {
		return nil, fmt.Errorf("ends before registration %d is complete", len(recs))
	}
	return recs, nil
}

// newRecord makes a record of the fields of a block, all of which it must know.
// The kernel ignores a field that it can't read or doesn't find when the record
// is loaded, and so would register something other than what was saved.
func newRecord(fields map[string]string) (aptplRecord, error) {
	var bad error
	take := func(k string) string {
		v := fields[k]
		delete(fields, k)
		return v
	}
	fail := func(k, v, want string) {
		if bad == nil {
			bad = fmt.Errorf("field %s is %q, want %s", k, v, want)
		}
	}
	text := func(k string) string {
		v := take(k)
		if v == "" || strings.ContainsFunc(v, func(c rune) bool { return c <= ' ' || c == ',' || c == 0x7f }) {
			fail(k, v, "a name")
		}
		return v
	}
	number := func(k string, base, bits int) uint64 {
		v := take(k)
		n, err := strconv.ParseUint(v, base, bits)
		if err != nil {
			fail(k, v, fmt.Sprintf("a number in base %d of %d bits", base, bits))
		}
		return n
	}
	r := aptplRecord{
		InitiatorFabric: text("initiator_fabric"),
		Initiator:       text("initiator_node"),
		Key:             number("sa_res_key", 10, 64),
		Holder:          number("res_holder", 2, 1) == 1,
		AllTG:           int(number("res_all_tg_pt", 2, 1)),
		MappedLUN:       int(number("mapped_lun", 10, strconv.IntSize-1)),
		TargetFabric:    text("target_fabric"),
		Target:          text("target_node"),
		TPGT:            int(number("tpgt", 10, 16)),
		RTPI:            int(number("port_rtpi", 10, 16)),
		TargetLUN:       int(number("target_lun", 10, strconv.IntSize-1)),
	}
	if r.Key == 0 {
		fail("sa_res_key", "0", "a registered key")
	}
	if v, ok := fields["initiator_sid"]; ok {
		// The kernel compares it as text, with one it renders in lower case.
		if r.ISID = strings.ToLower(take("initiator_sid")); !isidRE.MatchString(r.ISID) {
			fail("initiator_sid", v, "12 hex digits")
		}
	}
	if r.Holder {
		if r.ResType = int(number("res_type", 16, 8)); !validPRType(r.ResType) {
			fail("res_type", strconv.Itoa(r.ResType), "a reservation type")
		}
		if number("res_scope", 16, 8) != 0 {
			fail("res_scope", "not 0", "0, the whole logical unit")
		}
	}
	if bad == nil && len(fields) > 0 {
		bad = fmt.Errorf("unexpected field %q", slices.Sorted(maps.Keys(fields)))
	}
	return r, bad
}

// metadata renders the record for pr/res_aptpl_metadata, as the kernel saves it
// except for the numbers. The kernel reads those by C's base prefixes, silently
// ignoring one that does not parse, so they are decimal without leading zeros:
// it would drop the 08 that it writes for res_type itself.
func (r aptplRecord) metadata() string {
	isid, holder := "", "res_holder=0"
	if r.ISID != "" {
		isid = "initiator_sid=" + r.ISID + ","
	}
	if r.Holder {
		holder = fmt.Sprintf("res_holder=1,res_type=%d,res_scope=0", r.ResType)
	}
	return fmt.Sprintf("initiator_fabric=%s,initiator_node=%s,%ssa_res_key=%d,%s,res_all_tg_pt=%d,"+
		"mapped_lun=%d,target_fabric=%s,target_node=%s,tpgt=%d,port_rtpi=%d,target_lun=%d",
		r.InitiatorFabric, r.Initiator, isid, r.Key, holder, r.AllTG,
		r.MappedLUN, r.TargetFabric, r.Target, r.TPGT, r.RTPI, r.TargetLUN)
}

// holderOf returns the reservation holder's record, or a zero record.
func holderOf(recs []aptplRecord) aptplRecord {
	for _, r := range recs {
		if r.Holder {
			return r
		}
	}
	return aptplRecord{}
}

// export is what the kernel binds a loaded registration by (linux v6.6
// drivers/target/target_core_pr.c, __core_scsi3_check_aptpl_registration). It
// doesn't look at the session.
type export struct {
	target    string
	tpgt      int
	initiator string
	mappedLUN int
	targetLUN int
}

// exportsOf returns every mapping of b in cfg.
func exportsOf(cfg Config, b Backstore) (out []export) {
	for _, t := range cfg.Targets {
		for _, g := range t.TPGs {
			for _, l := range g.LUNs {
				if l.Backstore != b.Name {
					continue
				}
				for _, acl := range g.ACLs {
					for _, ml := range acl.MappedLUNs {
						if ml.TPGLUN == l.Index {
							out = append(out, export{t.IQN, g.Tag, acl.InitiatorIQN, ml.Index, l.Index})
						}
					}
				}
			}
		}
	}
	return out
}

// exported reports whether r's registration can be restored: the mapping it was
// made through is in exports, and was not taken away in between.
func (r aptplRecord) exported(exports []export) bool {
	return !r.Detached && slices.Contains(exports, export{r.Target, r.TPGT, r.Initiator, r.MappedLUN, r.TargetLUN})
}

// reservation returns the live reservation of type t that r's registration holds
// once it is restored.
func (r aptplRecord) reservation(t int) Reservation {
	return Reservation{Holder: r.Initiator, ISID: r.ISID, Type: prTypes[t], Target: r.Target, TPGT: r.TPGT}
}

// recordsToStage returns the saved records to load onto a backstore as it is
// created: the ones with their mapping in exports, which has to have all that are
// desired.
//
// The kernel would keep any other for as long as the backstore exists, and can't
// show or withdraw it. If its mapping came back later it would bind then, and a
// holder's takes the reservation from whoever holds it by that time.
//
// An All Registrants reservation outlives its holder: when the holder's mapping
// goes, the kernel makes the first registration left the holder, and does not
// save that. The first record left takes its place here too.
func recordsToStage(exports []export, recs []aptplRecord) []aptplRecord {
	var out []aptplRecord
	orphaned := 0 // type of an All Registrants reservation left without a holder
	for _, r := range recs {
		switch {
		case r.exported(exports):
			out = append(out, r)
		case r.Holder && allRegistrants(r.ResType):
			orphaned = r.ResType
		}
	}
	if orphaned != 0 && len(out) > 0 {
		out[0].Holder, out[0].ResType = true, orphaned
	}
	return out
}
