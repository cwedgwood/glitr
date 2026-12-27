package appliance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// ClearedReservation is what a clear dropped. It is read before the tear-down,
// because nothing is left to read afterwards.
type ClearedReservation struct {
	// Object is the name of the volume or snapshot the reservation was on.
	Object string `json:"object"`
	// Held reports whether a reservation was in effect. Without HeldKnown it
	// says nothing: the state could not be read.
	Held      bool `json:"held"`
	HeldKnown bool `json:"held_known"`
	// Holder is the IQN that held it, "" if none did.
	Holder string `json:"holder,omitempty"`
	// ISID is the session the holder's registration was bound to. Empty means
	// the registration was not session-bound, not that it is unknown.
	ISID string `json:"isid,omitempty"`
	// Type is the kernel's rendering of the reservation type.
	Type string `json:"type,omitempty"`
	// SavedRecordDiscarded reports whether a saved APTPL record was removed.
	SavedRecordDiscarded bool `json:"saved_record_discarded"`
	// Warning is what the operator must act on.
	Warning string `json:"warning,omitempty"`
}

// addWarning adds a warning. Each is true whatever the others say, so none
// replaces another.
func (r *ClearedReservation) addWarning(s string) {
	if r.Warning != "" {
		r.Warning += ". "
	}
	r.Warning += s
}

// released says what the tear-down released, going by what was read before it.
func (r *ClearedReservation) released(o *Object) string {
	switch {
	case r.Held:
		return fmt.Sprintf("the reservation on %s %q was released", o.Kind, o.Name)
	case r.HeldKnown:
		return fmt.Sprintf("no reservation was seen on %s %q", o.Kind, o.Name)
	}
	return fmt.Sprintf("any reservation on %s %q was released", o.Kind, o.Name)
}

// ClearReservation ends the persistent reservation and all registrations on an
// object, and keeps the object, its data, its WWN and its mappings.
//
// The kernel has no way to release another initiator's reservation from the
// target side: everything in a backstore's pr/ group is read-only except
// res_aptpl_metadata, which is refused while the device is exported (linux
// v6.6 drivers/target/target_core_configfs.c:2042, :2207). Only destroying the
// backstore frees them all (target_free_device, target_core_device.c:1002). So
// this withholds the object from the desired configuration, reconciles, puts
// it back and reconciles again. The database does not change.
//
// Creating a backstore loads its saved APTPL record, which would bring the
// reservation back, so the record is discarded in between. Not before: until
// the backstore is gone, an initiator's PR OUT can write it again.
//
// Initiators see the device disappear and return, with I/O errors for whatever
// has it open.
//
// It is never done on the appliance's own account. A healthy reservation and
// one left behind look the same from here, so an operator has to decide, and
// confirms it with the object's name. An object without a reservation is not
// an error, because it can have registrations left over.
func (c *Coordinator) ClearReservation(ctx context.Context, kind Kind, ref, confirm string) (out ClearedReservation, err error) {
	ev := c.beginOp(ctx, eventPRCleared, "resource_kind", string(kind), "ref", ref)
	begun := false
	defer func() {
		if begun {
			ev.set("saved_record_discarded", out.SavedRecordDiscarded,
				"held", out.Held, "held_known", out.HeldKnown, "holder", out.Holder)
			if err != nil {
				out.addWarning(fmt.Sprintf("the clear failed: check whether %s %q is presented, and "+
					"whether it is fenced, before relying on it", kind, out.Object))
			}
		}
		ev.finish(err)
	}()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return out, err
	}
	defer c.mu.Unlock()

	v, err := c.resolveObject(kind, ref)
	if err != nil {
		return out, err
	}
	if confirm != v.Name {
		return out, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
			"clearing a reservation drops fencing and interrupts every initiator "+
				"using %s %q, so it must be confirmed by name: expected confirm=%q, got %q",
			kind, v.Name, v.Name, confirm)
	}
	if v.State != stateReady {
		return out, statusErrCode(http.StatusConflict, CodeUnsupportedState,
			"%s %q is %s, so it has no backstore to clear", kind, v.Name, v.State)
	}

	if err := c.healIfDegraded(ctx, ev); err != nil {
		return out, err
	}
	// Before the hosts lose the device: without the right directory the saved
	// record can't be discarded, and the object would stay withheld.
	if err := c.checkPRStore(); err != nil {
		return out, statusErrWrap(http.StatusConflict, CodeUnsupportedState, err,
			"nothing was cleared, because the saved reservations can't be reached: %v", err)
	}

	out.Object = v.Name

	// Not a reason to refuse: a state nobody can read is one to clear.
	if bs := c.backstoreOf(v.UUID); bs == nil {
		out.HeldKnown = true // no device, so nothing holds it
	} else if st, err := c.lio.PRState(*bs); err != nil {
		out.addWarning(fmt.Sprintf("the reservation state could not be read before clearing (%v), "+
			"so what was dropped is not recorded", err))
	} else {
		r := st.Reservation
		out.HeldKnown, out.Held = true, r.Holder != ""
		out.Holder, out.ISID, out.Type = r.Holder, r.ISID, r.Type
		if r.SPC2 { // it ends with the device too
			out.Type = "SPC-2 reservation"
		}
	}

	ev.set("resource_name", v.Name, "resource_id", v.UUID, "wwn", v.WWN)
	applog.Warn(ctx, c.logger(), eventPRClearing,
		"clearing SCSI-3 reservation state; an initiator using the device will see it "+
			"disappear and return",
		"resource_kind", string(kind), "resource_name", v.Name, "resource_id", v.UUID,
		"wwn", v.WWN, "holder", out.Holder, "isid", out.ISID, "reservation_type", out.Type)

	// On /health for as long as it lasts, because the object is absent meanwhile.
	begun = true
	uuid := v.UUID
	was := c.holds[uuid]
	defer func() {
		if c.holds[uuid].clear != clearFailed {
			c.setClear(uuid, clearNone)
		}
		c.publish(ctx, nil)
	}()

	// Phase 1: remove the backstore.
	c.setClear(uuid, clearRemoving)
	c.publish(ctx, nil)
	rep, err := c.reconcile(ctx, ev)
	// A removal that failed may already have released the reservation, so a
	// failed prune counts as a change whatever its report lists.
	ev.changed = err != nil || rep.Changed()
	if err != nil {
		// Put it back: losing the volume is far worse than failing to drop a
		// fence. One that an earlier clear left out stays out.
		c.setClear(uuid, cmp.Or(was.clear, clearRebuilding))
		return out, c.recoverFromFailedPrune(ctx, ev, out, v, err)
	}

	// Phase 2: discard the saved record. If that can't be proven, the object
	// stays out until a clear of it succeeds, or a restart loads the record:
	// rebuilding it now could bring the reservation back.
	out.SavedRecordDiscarded, err = c.discardSavedPR(v.WWN)
	ev.changed = ev.changed || out.SavedRecordDiscarded || err != nil
	if err != nil {
		c.setClear(uuid, clearFailed)
		path := lio.APTPLPath(c.cfg.DBRoot, v.WWN)
		fix := fmt.Sprintf("Delete the FILE %s (NOT the %s)", path, kind)
		if errors.Is(err, errDiscardNotDurable) {
			fix = "The record is gone, but a power cut could bring it back. Fix the filesystem holding " + path
		}
		return out, statusErrWrap(http.StatusConflict, CodeFenceDropped, err,
			"%s, but its saved record could NOT be discarded for good (%v). Loading it would restore "+
				"the reservation in it, so the %s is NOT presented to its initiators, and /health "+
				"reports withheld_after_failed_clear, until a clear succeeds. %s and re-run the clear",
			out.released(v), err, kind, fix)
	}

	// Phase 3: build it again, and show that nothing came back.
	c.endHold(ctx, uuid, "cleared")
	c.setClear(uuid, clearRebuilding)
	if _, err := c.reconcile(ctx, ev); err != nil {
		return out, c.reportFailedRebuild(out, v, err)
	}
	if err := c.verifyCleared(v); err != nil {
		return out, err
	}

	// The database, not backstoreOf: a clear repeated after a failed one starts
	// with no backstore, yet its nodes did lose the device. Those of a held one
	// did not have it.
	if was.why == nil && slices.ContainsFunc(c.st.Connections, func(cn *Connection) bool { return cn.ObjectUUID == uuid }) {
		out.addWarning("an initiator using this device saw it disappear and return; " +
			"anything holding it open will have seen I/O errors, and any reservation " +
			"relied on for fencing is gone. Every REGISTRATION on this device was " +
			"freed too, not just the holder's, so every node that had registered a " +
			"key must re-register before it can fence again")
	} else if out.SavedRecordDiscarded {
		out.addWarning("the saved reservation state was discarded, so nodes that had " +
			"registered a key must re-register once connected before they can fence again")
	}
	return out, nil
}

// backstoreOf returns the desired backstore for an object, or nil if it has
// none. Caller must hold c.mu.
func (c *Coordinator) backstoreOf(objectUUID string) *lio.Backstore {
	return backstoreIn(c.desiredLIO(), objectUUID)
}

// backstoreIn returns an object's backstore in cfg, or nil. One must not be
// built by hand: its HBA is an allocated index, and could be another object's.
func backstoreIn(cfg lio.Config, objectUUID string) *lio.Backstore {
	for i := range cfg.Backstores {
		if cfg.Backstores[i].Name == backstoreName(objectUUID) {
			return &cfg.Backstores[i]
		}
	}
	return nil
}

// discardSavedPR removes an object's saved APTPL record, which the kernel never
// does, and proves that it is gone. It reports whether there was one.
// The backstore must be gone too, or an initiator could write it again.
func (c *Coordinator) discardSavedPR(wwn string) (removed bool, err error) {
	if c.cfg.DBRoot == "" || wwn == "" {
		return false, nil
	}
	if err := c.checkPRStore(); err != nil { // a file in another directory is not this object's
		return false, err
	}
	path := lio.APTPLPath(c.cfg.DBRoot, wwn)
	if err := os.Remove(path); err == nil {
		removed = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if _, err := os.Stat(path); err == nil {
		return removed, fmt.Errorf("%s still exists after removal", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return removed, fmt.Errorf("could not confirm that it is gone: %w", err)
	}
	// Even with nothing to remove: an earlier clear may have removed it and
	// failed here.
	if err := syncDir(filepath.Dir(path)); err != nil {
		return removed, fmt.Errorf("%w: %w", errDiscardNotDurable, err)
	}
	return removed, nil
}

// errDiscardNotDurable reports that the saved APTPL record is gone, but a power
// cut could bring it back.
var errDiscardNotDurable = errors.New("saved APTPL record removed but not proven durable")

// fence is what could be established about the reservation on an object. It
// answers only that, and not whether a clear did all it promises: a
// registration can outlive the reservation.
type fence struct {
	code   string // for an operation that failed and left it like this
	text   string
	holder string
	clean  bool // no reservation and no registrations
}

// fenceNow reads the fence on an object. Caller must hold c.mu.
func (c *Coordinator) fenceNow(objectUUID string) fence {
	const down = "no reservation is in effect on it now, so the fence is DOWN"
	bs := c.backstoreOf(objectUUID)
	if bs == nil { // no device, so nothing can reserve it
		return fence{code: CodeFenceDropped, text: down, clean: true}
	}
	st, err := c.lio.PRState(*bs)
	switch holder := st.Reservation.Holder; {
	case err != nil:
		return fence{code: CodeFenceUnknown, text: fmt.Sprintf("whether it is fenced now is UNKNOWN: %v", err)}
	case holder != "":
		return fence{code: CodeClearUnverified, text: fmt.Sprintf("it is fenced now, held by %q", holder), holder: holder}
	case len(st.Registrations) > 0:
		count := strconv.Itoa(len(st.Registrations))
		if st.Truncated {
			count = "at least " + count
		}
		// A registrants-only reservation admits every registered nexus (linux
		// v6.6 drivers/target/target_core_pr.c:528), so these get through the
		// next one.
		return fence{code: CodeFenceDropped, text: fmt.Sprintf("%s, but %s registration(s) survived, which "+
			"keep write access under a registrants-only reservation", down, count)}
	case st.Truncated:
		return fence{code: CodeFenceDropped, text: down + ", but the kernel truncated its list of " +
			"registrations, so some may have survived"}
	}
	return fence{code: CodeFenceDropped, text: down, clean: true}
}

// errClearVerify reports that the tear-down completed, and what is left is not
// shown to be free of reservations and registrations.
var errClearVerify = errors.New("not shown to be clear")

// verifyCleared shows that a rebuilt object has no reservation and no
// registrations, or fails. Caller must hold c.mu.
func (c *Coordinator) verifyCleared(o *Object) error {
	f := c.fenceNow(o.UUID)
	if f.clean {
		return nil
	}
	if f.code == CodeFenceUnknown {
		f.code = CodeClearUnverified // it was torn down, so this is not in doubt
	}
	return statusErrWrap(http.StatusConflict, f.code, errClearVerify,
		"%s %q was rebuilt, but is %v: %s", o.Kind, o.Name, errClearVerify, f.text)
}

// reportFailedRebuild says what a failed phase 3 left behind. A reconcile stops
// at the first failure and undoes nothing, so the object can be absent, partly
// built, or presented and already reserved again. Caller must hold c.mu.
func (c *Coordinator) reportFailedRebuild(out ClearedReservation, o *Object, cause error) error {
	f := c.fenceNow(o.UUID)
	return statusErrWrap(http.StatusServiceUnavailable, f.code, cause,
		"%s, but rebuilding the %s failed (%v), so it may be absent or only partly presented; %s -- see /health",
		out.released(o), o.Kind, cause, f.text)
}

// recoverFromFailedPrune puts the object back after a failed phase 1, and says
// what the fence is now. The reservation may be gone: LUN mappings are removed
// first, and removing the holder's releases it (linux v6.6
// drivers/target/target_core_device.c:454, target_core_pr.c:1342).
func (c *Coordinator) recoverFromFailedPrune(ctx context.Context, ev *opLog, out ClearedReservation, o *Object, cause error) error {
	if _, err := c.reconcile(ctx, ev); err != nil {
		return statusErrWrap(http.StatusConflict, CodeFenceUnknown, cause,
			"could not clear the reservation on %s %q (%v) or restore its export afterwards (%v); whether it is "+
				"presented to its initiators, and whether it is fenced, is UNKNOWN -- see /health",
			o.Kind, o.Name, cause, err)
	}
	f := c.fenceNow(o.UUID)
	if f.holder != "" && out.HeldKnown && out.Holder != f.holder {
		f.text += fmt.Sprintf(", which is not what was read before the clear (%q)", out.Holder)
	}
	return statusErrWrap(http.StatusConflict, f.code, cause,
		"could not clear the reservation on %s %q (%v); %s. Its saved record was not discarded, so a later rebuild "+
			"may restore the reservation in it: re-run the clear", o.Kind, o.Name, cause, f.text)
}
