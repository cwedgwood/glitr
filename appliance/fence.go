package appliance

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// eventPRDetachUnrecorded reports a detach that a later start cannot explain.
const eventPRDetachUnrecorded = "pr.detach_unrecorded"

// savedPRVersion reads a saved reservation file and identifies that write of
// it. The time is part of it because an initiator that registers the same key
// again makes the kernel write the same contents.
func savedPRVersion(path string) (version string, data []byte, err error) {
	// Before the contents, so that a write in between leaves a version that
	// matches nothing.
	fi, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	if data, err = os.ReadFile(path); err != nil {
		return "", nil, err
	}
	if !bytes.HasSuffix(data, []byte{0}) {
		return "", nil, fmt.Errorf("%s is incomplete", path)
	}
	return fmt.Sprintf("%d-%x", fi.ModTime().UnixNano(), sha256.Sum256(data)), data, nil
}

// noteDetached brings the record of detached initiators in step with a change
// about to be saved; was is who was attached before it. It has to be saved with
// the change: the kernel ends the registrations right after, and a restart may
// follow at any point.
//
// A PR command between this read and the kernel's removal leaves a file the
// record does not match, so that detach goes unexplained. Attaching again does
// not undo a record: the registrations ended, and only a PR command, which
// writes a new file, makes others. A detach from an object that is not being
// served explains nothing: its reservation had already left the kernel, and
// only the saved file still has it. Caller must hold c.mu.
func (c *Coordinator) noteDetached(ctx context.Context, was map[string][]string) {
	if c.cfg.DBRoot == "" {
		return
	}
	now := c.st.attached()
	for uuid, iqns := range was {
		o, gone := c.object(uuid), without(iqns, now[uuid])
		if o == nil || len(gone) == 0 || !c.served(o) {
			continue
		}
		version, data, err := savedPRVersion(lio.APTPLPath(c.cfg.DBRoot, o.WWN))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			applog.Warn(ctx, c.logger(), eventPRDetachUnrecorded,
				"could not record which saved SCSI-3 PR state this detach applies to",
				"resource_kind", string(o.Kind), "resource_name", o.Name, "resource_id", uuid,
				"initiators", strings.Join(gone, ", "), "error", err.Error())
			continue
		}
		gone = slices.DeleteFunc(gone, func(iqn string) bool {
			return !bytes.Contains(data, []byte("\ninitiator_node="+iqn+"\n"))
		})
		if d := c.st.Detached[uuid]; d.SavedPR == version {
			gone = append(gone, d.Initiators...)
		}
		c.setDetached(uuid, version, gone)
	}
}

// served reports whether the kernel has an object that is connected, given that
// the last reconcile succeeded. Caller must hold c.mu.
func (c *Coordinator) served(o *Object) bool {
	h := c.holds[o.UUID]
	return o.State == stateReady && !h.out() && h.why == nil
}

// setDetached replaces an object's record. Caller must hold c.mu.
func (c *Coordinator) setDetached(uuid, version string, iqns []string) {
	if len(iqns) == 0 {
		delete(c.st.Detached, uuid)
		return
	}
	if c.st.Detached == nil {
		c.st.Detached = map[string]detachment{}
	}
	slices.Sort(iqns)
	c.st.Detached[uuid] = detachment{SavedPR: version, Initiators: slices.Compact(iqns)}
}

// attached lists the initiators each connected object is mapped to.
func (d *db) attached() map[string][]string {
	iqns := make(map[string][]string, len(d.Hosts))
	for _, h := range d.Hosts {
		iqns[h.UUID] = h.Bindings.IQNs
	}
	out := map[string][]string{}
	for _, cn := range d.Connections {
		out[cn.ObjectUUID] = append(out[cn.ObjectUUID], iqns[cn.HostUUID]...)
	}
	return out
}

// without returns the elements of a that are not in b.
func without[T comparable](a, b []T) []T {
	var out []T
	for _, v := range a {
		if !slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

// fenceRisk is a reservation a change may cost the volume, as read before it.
type fenceRisk struct {
	action  string
	losing  []string
	bs      lio.Backstore
	before  lio.Reservation
	readErr error

	kind, name, uuid string // what the change was made to
}

// fenceRiskOf reports whether taking a volume away from the losing initiators
// can end its reservation, or nil if it cannot. The kernel releases a
// reservation whose holder loses its mapped LUN, whether that comes from a
// detach or from dropping a binding.
//
// An unreadable holder is a risk, not an error: failing the change would trade
// a real operation for a diagnostic. Caller must hold c.mu.
func (c *Coordinator) fenceRiskOf(objectUUID string, losing []string, action string) *fenceRisk {
	bs := c.backstoreOf(objectUUID)
	if bs == nil {
		return nil
	}
	st, err := c.lio.PRState(*bs)
	if err == nil && !heldBy(st.Reservation, losing) {
		return nil
	}
	return &fenceRisk{action: action, losing: losing,
		bs: *bs, before: st.Reservation, readErr: err}
}

// heldBy reports whether one of iqns holds a SCSI-3 reservation. An SPC-2 one
// does not count: it lives in dev->reservation_holder, which losing a mapped
// LUN never touches (linux v6.6 drivers/target/target_core_pr.c:1342-1377).
func heldBy(res lio.Reservation, iqns []string) bool {
	return res.Holder != "" && !res.SPC2 && slices.Contains(iqns, res.Holder)
}

// reportFenceRisks says what became of each reservation at risk, once the
// change has been committed or has failed. It logs each and returns the text
// for the caller, which has to go back with an error too: a change can be
// durable, and its fence lost, when the reconcile after it fails.
// Caller must hold c.mu.
func (c *Coordinator) reportFenceRisks(ctx context.Context, op *opLog, risks []*fenceRisk,
	kind, name, uuid string) string {

	if !op.persisted {
		return "" // rolled back before it reached the kernel
	}
	var warnings []string
	for _, r := range risks {
		r.kind, r.name, r.uuid = kind, name, uuid
		released, warning := c.logFenceOutcome(ctx, r)
		if warning == "" {
			continue
		}
		if !released && c.lastReconcileErr != nil {
			c.fencesPending = append(c.fencesPending, r)
		}
		warnings = append(warnings, warning)
	}
	all := strings.Join(warnings, " | ")
	if all != "" {
		op.set("warning", all)
	}
	return all
}

// logFenceOutcome logs what became of a reservation at risk, if it needs
// saying, and returns it. Caller must hold c.mu.
func (c *Coordinator) logFenceOutcome(ctx context.Context, r *fenceRisk) (released bool, warning string) {
	released, warning = c.fenceOutcome(r)
	switch {
	case warning == "":
	case released:
		c.logFenceReleased(ctx, warning, r.kind, r.name, r.uuid)
	default:
		applog.Warn(ctx, c.logger(), eventPRReleaseUnproven, warning,
			"resource_kind", r.kind, "resource_name", r.name, "resource_id", r.uuid)
	}
	return released, warning
}

// fenceOutcome compares the reservation now with the one that was at risk.
//
// The type does not settle it. An All Registrants reservation passes to
// another registration if there is one, and is released with the last (linux
// v6.6 drivers/target/target_core_pr.c:2463-2478), so only the holder read
// afterwards says which happened. Caller must hold c.mu.
func (c *Coordinator) fenceOutcome(r *fenceRisk) (released bool, warning string) {
	st, err := c.lio.PRState(r.bs)
	after := st.Reservation
	gone := errors.Is(err, fs.ErrNotExist)
	if gone {
		after, err = lio.Reservation{}, nil // the backstore's reservation went with it
	}
	held := err == nil && after.Holder != "" && !after.SPC2
	switch {
	case held && slices.Contains(r.losing, after.Holder):
		return false, fmt.Sprintf("%s has been recorded, but the kernel still "+
			"shows %s holding the SCSI-3 reservation. Finishing the change will release it "+
			"unless another registered initiator takes it over; verify fencing before relying "+
			"on it", r.action, after.Holder)
	case gone && r.readErr != nil:
		return false, fmt.Sprintf("the volume has no backstore after %s, so nothing can write to "+
			"it through the target until it is attached again. Whether it had a SCSI-3 "+
			"reservation could not be read before (%v), and re-attaching does not restore one; "+
			"verify fencing before allowing writes", r.action, r.readErr)
	case r.readErr != nil || err != nil:
		return false, fmt.Sprintf("whether a SCSI-3 reservation protects this "+
			"volume could NOT be determined (%v), so it is unknown whether %s released one; "+
			"verify fencing before relying on it", cmp.Or(r.readErr, err), r.action)
	case held && r.before.AllRegistrants() && after.AllRegistrants():
		return false, ""
	case held:
		return false, fmt.Sprintf("%s ended the SCSI-3 reservation %s held. %s holds one "+
			"now, but the volume may have been unprotected in between, and the new one need "+
			"not fence the same initiators; verify fencing before relying on it",
			r.action, r.before.Holder, after.Holder)
	}
	effect := "Initiators this reservation was fencing can write to the volume NOW, and " +
		"re-attaching does not restore it"
	if gone {
		effect = "The volume has no backstore now, so nothing can write to it through the " +
			"target until it is attached again, and re-attaching does not restore the reservation"
	}
	return true, fmt.Sprintf("%s RELEASED the SCSI-3 reservation it held (%s, type: "+
		"%s). %s. Every other registration that initiator held on the volume is gone too, so a "+
		"preempt-based recovery may have lost the one it needed. If a cluster still uses the "+
		"volume, re-establish fencing before allowing writes",
		r.action, r.before.Holder, cmp.Or(r.before.Type, "could not be read"), effect)
}
