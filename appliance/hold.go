package appliance

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

const (
	eventPRHeld      = "pr.held"
	eventPRHoldEnded = "pr.hold_ended"
)

// hold says why the kernel is not given an object that the database has. An
// object with neither reason has no entry in Coordinator.holds.
//
// It is not recorded: a restart looks again.
type hold struct {
	clear clearState
	// why is set for an object that had a SCSI-3 reservation, if that could not
	// be shown to be restored when it was brought up. Nothing done meanwhile
	// counts as an explanation.
	why *lio.HeldBackstore
	// tried is the situation, from holdKey, it was last found wanting in, so
	// that only a change makes its hosts see it come and perhaps go again.
	tried string
}

// clearState is how far a clear of an object's reservation is.
type clearState int

const (
	clearNone       clearState = iota
	clearRemoving              // left out, so that the kernel drops the reservation
	clearRebuilding            // back in
	clearFailed                // left out until a clear succeeds: the saved reservation may be there
)

// out reports whether a clear keeps the object out of the kernel.
func (h hold) out() bool { return h.clear == clearRemoving || h.clear == clearFailed }

// setHold replaces what holds an object. Caller must hold c.mu.
func (c *Coordinator) setHold(uuid string, h hold) {
	if h == (hold{}) {
		delete(c.holds, uuid)
		return
	}
	if c.holds == nil {
		c.holds = map[string]hold{}
	}
	c.holds[uuid] = h
}

// setClear changes how far a clear of an object is. Caller must hold c.mu.
func (c *Coordinator) setClear(uuid string, s clearState) {
	h := c.holds[uuid]
	h.clear = s
	c.setHold(uuid, h)
}

// savedReservations is the lio.Manager.SetSavedReservations callback. Caller
// must hold c.mu.
func (c *Coordinator) savedReservations(b lio.Backstore) (lio.SavedReservations, error) {
	// A missing directory would read as "nothing was reserved".
	if err := c.checkPRStore(); err != nil {
		return lio.SavedReservations{}, err
	}
	saved, err := lio.ReadSavedReservations(c.cfg.DBRoot, b.WWN)
	return saved.Ended(c.detachedFrom(b)...), err
}

// detachedFrom returns the initiators detached from b since its reservations
// were last saved. Caller must hold c.mu.
func (c *Coordinator) detachedFrom(b lio.Backstore) []string {
	for uuid, d := range c.st.Detached {
		if backstoreName(uuid) != b.Name {
			continue
		}
		if v, _, err := savedPRVersion(lio.APTPLPath(c.cfg.DBRoot, b.WWN)); err == nil && v == d.SavedPR {
			return d.Initiators
		}
	}
	return nil
}

// holdKey identifies everything that decides whether an object can be brought
// up: its saved reservations and what it is attached to. Caller must hold c.mu.
func (c *Coordinator) holdKey(o *Object) string {
	saved, _, err := savedPRVersion(lio.APTPLPath(c.cfg.DBRoot, o.WWN))
	if serr := c.checkPRStore(); serr != nil {
		err = serr
	}
	if err != nil {
		saved = err.Error()
	}
	var at []string
	for _, cn := range c.connectionsOf(o.UUID) {
		if h := c.host(cn.HostUUID); h != nil {
			at = append(at, fmt.Sprintf("%d %q", cn.LUN, h.Bindings.IQNs))
		}
	}
	slices.Sort(at)
	return fmt.Sprintf("%s %d %s", saved, c.st.Exports[o.UUID], strings.Join(at, " "))
}

// ruledOut returns why an object that is not being served could not be brought up
// now, going by its saved reservations, or nil. Caller must hold c.mu.
func (c *Coordinator) ruledOut(o *Object) *lio.HeldBackstore {
	desired := c.desiredLIO(o.UUID)
	b := backstoreIn(desired, o.UUID)
	if b == nil {
		return nil
	}
	if c.holds[o.UUID].why != nil {
		// Whatever is held had a reservation, so a file without one doesn't
		// show that it is over, only that it can't be restored from here.
		saved, err := c.savedReservations(*b)
		if err == nil && !saved.Reserved() {
			return &lio.HeldBackstore{Name: b.Name, Reason: "it is no longer in the saved reservation file"}
		}
	}
	reason, err := c.lio.HeldBySaved(desired, *b)
	switch {
	case err != nil:
		return &lio.HeldBackstore{Name: b.Name, Unknown: true, Reason: err.Error()}
	case reason != "":
		return &lio.HeldBackstore{Name: b.Name, Reason: reason}
	}
	return nil
}

// changedHold returns a held object's situation if it is worth another try, or
// "". Caller must hold c.mu.
func (c *Coordinator) changedHold(uuid string) string {
	o, h := c.object(uuid), c.holds[uuid]
	if o == nil || h.why == nil || h.out() || len(c.connectionsOf(uuid)) == 0 {
		return ""
	}
	if key := c.holdKey(o); key != h.tried {
		return key
	}
	return ""
}

// worthTrying returns the held objects for the pass about to run to try again,
// with their situations: those that have changed, unless their saved
// reservations still rule them out. Caller must hold c.mu.
func (c *Coordinator) worthTrying() map[string]string {
	try := map[string]string{}
	for uuid, h := range c.holds {
		key := c.changedHold(uuid)
		if key == "" {
			continue
		}
		if why := c.ruledOut(c.object(uuid)); why != nil {
			h.why, h.tried = why, key
			c.setHold(uuid, h)
			continue
		}
		try[uuid] = key
	}
	return try
}

// noteHeld records what a pass held, after trying the objects in tried. Caller
// must hold c.mu.
func (c *Coordinator) noteHeld(ctx context.Context, rep lio.Report, tried map[string]string) {
	for _, why := range rep.Held {
		for _, o := range c.st.Objects {
			if backstoreName(o.UUID) != why.Name {
				continue
			}
			h := c.holds[o.UUID]
			if h.why == nil {
				c.afterPublish = append(c.afterPublish, func() {
					applog.Warn(ctx, c.logger(), eventPRHeld,
						"not presented to any host, because a reservation it had may not be in force",
						"resource_kind", string(o.Kind), "resource_name", o.Name, "resource_id", o.UUID,
						"detail", why.String())
				})
			}
			key := tried[o.UUID]
			if key == "" {
				key = c.holdKey(o)
			}
			h.why, h.tried = &why, key
			c.setHold(o.UUID, h)
		}
	}
}

// settleHeld records what a pass that succeeded held, and that the other objects
// it tried are held no more. It returns the config that is now applied. Caller
// must hold c.mu.
func (c *Coordinator) settleHeld(ctx context.Context, desired lio.Config, rep lio.Report,
	tried map[string]string) lio.Config {

	c.noteHeld(ctx, rep, tried)
	for uuid, key := range tried {
		if c.holds[uuid].tried == key {
			continue // held again
		}
		how := "ended" // its holder was detached
		if b := backstoreIn(desired, uuid); b != nil {
			switch live, err := c.lio.PRState(*b); {
			case err != nil:
				how = "unknown"
			case live.Reservation.Holder != "" && !live.Reservation.SPC2:
				how = "restored"
			}
		}
		c.endHold(ctx, uuid, how)
	}
	return c.desiredLIO()
}

// endHold forgets that an object was held. Caller must hold c.mu, and publish.
func (c *Coordinator) endHold(ctx context.Context, uuid, how string) {
	h := c.holds[uuid]
	if h.why == nil {
		return
	}
	h.why, h.tried = nil, ""
	c.setHold(uuid, h)
	name := ""
	if o := c.object(uuid); o != nil {
		name = o.Name
	}
	c.afterPublish = append(c.afterPublish, func() {
		applog.Info(ctx, c.logger(), eventPRHoldEnded, "no longer held back for its reservation",
			"resource_name", name, "resource_id", uuid, "outcome", how)
	})
}

// refuseHeld returns the error for connecting an object that is held.
func refuseHeld(o *Object, why *lio.HeldBackstore, connection string) error {
	return statusErrCode(http.StatusConflict, CodeReservationHeld,
		"%s %q is held offline: %s. %s. If it can't be restored, take a snapshot, then clear the "+
			"reservation, once you know no host it kept out can still write", o.Kind, o.Name, why, connection)
}

// addConnection records a connection, unless the object would be held in spite
// of it. Caller must hold c.mu, and undo the change on an error.
func (c *Coordinator) addConnection(o *Object, cn *Connection) error {
	const refused = "The connection was not made: only one that maps the reservation holder as it was can help"
	held, attached := c.holds[o.UUID].why, len(c.connectionsOf(o.UUID)) > 0
	// Its holder is mapped and that was not enough, so another host can't help.
	if held != nil && attached && c.ruledOut(o) == nil {
		return refuseHeld(o, held, refused)
	}
	if err := c.exportIndex(o.UUID); err != nil {
		return err
	}
	c.st.Connections = append(c.st.Connections, cn)
	if held == nil && attached {
		return nil // it is being served
	}
	if why := c.ruledOut(o); why != nil {
		return refuseHeld(o, why, refused)
	}
	return nil
}

// checkHeld returns an error if an object is held, for a connection to it that
// is recorded. Caller must hold c.mu.
func (c *Coordinator) checkHeld(o *Object) error {
	if why := c.holds[o.UUID].why; why != nil {
		return refuseHeld(o, why, "The connection is recorded, and takes effect if the reservation is restored")
	}
	return nil
}
