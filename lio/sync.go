package lio

import (
	"net/netip"
	"slices"
	"time"
)

// Sync makes the live tree match desired exactly: it creates and updates like
// Apply, and removes every live object that isn't in desired. A backstore whose
// saved reservation can't be restored is not served: see Report.Held.
//
// It is not transactional. It stops at the first error, with a Report of what
// it did until then, and another Sync finishes the job. Nothing else may change
// the tree while it runs. It makes the tree right even if that disrupts an
// initiator, for example by giving a LUN another backstore.
func (m *Manager) Sync(desired Config) (Report, error) {
	if err := desired.Validate(); err != nil {
		return Report{}, err
	}

	var (
		tm     SyncTimings
		live   Config
		actual Config
		rep    Report
	)
	a := m.newApplyCtx(desired)
	for _, phase := range []struct {
		took *time.Duration
		run  func() error
	}{
		{&tm.Prune, a.removeUnfinished},
		{&tm.Prune, func() error { return m.checkSerials(desired) }},
		{&tm.Prune, func() (err error) { live, err = m.Discover(); return err }},
		{&tm.Apply, func() error { return a.ensureBackstores(desired.Backstores) }},
		// Everything else is added before anything is removed, so that no LUN
		// is missing in between. Portals can't be: a wildcard and an address
		// can't share a port, because the kernel sets SO_REUSEADDR but not
		// SO_REUSEPORT (linux v6.6 drivers/target/iscsi/iscsi_target_login.c,
		// iscsit_setup_np), so adding the second fails with EADDRINUSE.
		//
		// Removing a portal closes only its listening socket. MEASURED:
		// existing sessions go on serving I/O, and only new logins fail until
		// it is back.
		{&tm.Prune, func() error { return a.pruneConflictingPortals(desired, live) }},
		{&tm.Apply, func() error { return a.ensureTargets(desired.Targets) }},
		{&tm.Discover, func() (err error) { actual, err = m.Discover(); return err }},
		{&tm.Prune, func() error { return a.prune(a.desired, actual) }},
		// Last, as removing a holder's mapping ends its reservation.
		{&tm.Verify, func() error { rep.APTPLUnbound = m.VerifyAPTPL(a.desired); return nil }},
	} {
		t0 := time.Now()
		err := phase.run()
		*phase.took += time.Since(t0)
		rep.Changes, rep.Drift, rep.Held, rep.Timings = a.changes, a.drift, a.held, tm
		if err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// Clear removes every LIO object — reconcile to the empty configuration.
func (m *Manager) Clear() (Report, error) { return m.Sync(Config{}) }

// leftovers lists what is in actual but not in desired, without backstores. In a
// TPG that is to go, it lists only the TPG.
func (a *applyCtx) leftovers(desired, actual Config) (rm RemoveSet, tpgs []tpgRef, err error) {
	want := map[string]bool{}
	for _, p := range objectPaths(desired) {
		want[a.fs.Path(p...)] = true
	}
	wanted := func(p []string) bool { return want[a.fs.Path(p...)] }
	for _, t := range actual.Targets {
		for _, g := range t.TPGs {
			if _, ok := desiredTPG(desired, t.IQN, g.Tag); !ok {
				tpgs = append(tpgs, tpgRef{t.IQN, g.Tag})
				continue
			}
			for _, acl := range g.ACLs {
				dir := aclPath(t.IQN, g.Tag, acl.InitiatorIQN)
				if !wanted(dir) {
					rm.ACLs = append(rm.ACLs, ACLRef{t.IQN, g.Tag, acl.InitiatorIQN})
					continue
				}
				// Read the directory: Discover omits mapped LUNs that grant no access.
				names, err := a.fs.ReadDir(dir...)
				if err != nil {
					return RemoveSet{}, nil, errf(KindConfigfs, "prune", "acl/"+t.IQN+"/"+acl.InitiatorIQN, err)
				}
				for _, name := range names {
					if idx, ok := parseLUN(name); ok && !wanted(mappedLunPath(t.IQN, g.Tag, acl.InitiatorIQN, idx)) {
						rm.MappedLUNs = append(rm.MappedLUNs, MappedLUNRef{t.IQN, g.Tag, acl.InitiatorIQN, idx})
					}
				}
			}
			for _, l := range g.LUNs {
				if !wanted(lunPath(t.IQN, g.Tag, l.Index)) {
					rm.LUNs = append(rm.LUNs, LUNRef{t.IQN, g.Tag, l.Index})
				}
			}
		}
	}
	return rm, tpgs, nil
}

// prune removes every live object in actual that is absent from desired, each
// before what it links to: ACLs before LUNs, and LUNs before backstores.
func (a *applyCtx) prune(desired, actual Config) error {
	rm, tpgs, err := a.leftovers(desired, actual)
	if err != nil {
		return err
	}
	if err := a.closeWrites(rm, tpgs); err != nil {
		return err
	}
	for _, t := range actual.Targets {
		if !slices.ContainsFunc(desired.Targets, func(d Target) bool { return d.IQN == t.IQN }) {
			if err := a.removeTarget(t.IQN); err != nil {
				return err
			}
			continue
		}
		for _, g := range t.TPGs {
			if dg, ok := desiredTPG(desired, t.IQN, g.Tag); !ok {
				if err := a.removeTPG(t.IQN, g.Tag); err != nil {
					return err
				}
			} else if err := a.prunePortals(t.IQN, g, dg); err != nil {
				return err
			}
		}
	}
	for _, b := range actual.Backstores {
		if !slices.ContainsFunc(desired.Backstores, func(d Backstore) bool { return backstoreKey(d) == backstoreKey(b) }) {
			rm.Backstores = append(rm.Backstores, b)
		}
	}
	return a.applyRemovals(rm)
}

// backstoreKey identifies a backstore as configfs does, by plugin, HBA and
// name.
func backstoreKey(b Backstore) string {
	return string(b.Type) + "_" + itoa(b.HBA) + "/" + b.Name
}

func (a *applyCtx) prunePortals(iqn string, actual, desired TPG) error {
	for _, p := range actual.Portals {
		if !hasPortal(desired, p) {
			if err := a.removePortal(iqn, actual.Tag, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasPortal(g TPG, p Portal) bool {
	return slices.ContainsFunc(g.Portals, func(q Portal) bool { return q.key() == p.key() })
}

// pruneConflictingPortals removes the live portals that would keep a desired
// one from binding, and no others.
func (a *applyCtx) pruneConflictingPortals(desired, actual Config) error {
	for _, at := range actual.Targets {
		for _, ag := range at.TPGs {
			dg, _ := desiredTPG(desired, at.IQN, ag.Tag)
			for _, live := range ag.Portals {
				var conflict bool
				if hasPortal(dg, live) {
					conflict = portalConflictsWithAny(live, dg.Portals, ag.Portals)
				} else {
					conflict = undesiredPortalConflicts(at.IQN, live, desired)
				}
				if !conflict {
					continue
				}
				if err := a.removePortal(at.IQN, ag.Tag, live); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// undesiredPortalConflicts reports whether a portal of iqn that is due to go
// anyway must go first. Sockets are shared by the whole host, so a wildcard
// conflicts across targets, but the kernel refuses the same address twice only
// within one target.
func undesiredPortalConflicts(iqn string, live Portal, desired Config) bool {
	for _, t := range desired.Targets {
		for _, g := range t.TPGs {
			if t.IQN == iqn && hasPortal(g, live) || portalConflictsWithAny(live, g.Portals, nil) {
				return true
			}
		}
	}
	return false
}

func desiredTPG(cfg Config, iqn string, tag int) (TPG, bool) {
	for _, t := range cfg.Targets {
		if t.IQN != iqn {
			continue
		}
		for _, g := range t.TPGs {
			if g.Tag == tag {
				return g, true
			}
		}
	}
	return TPG{}, false
}

// portalConflictsWithAny reports whether live must go before all of desired can
// bind, given the portals that are alive.
//
// One that is itself desired stays, unless a desired wildcard on its port isn't
// there yet. It is then added back after the wildcard; see portalApplyOrder.
func portalConflictsWithAny(live Portal, desired, alive []Portal) bool {
	for _, d := range desired {
		if live.key() != d.key() {
			continue
		}
		return blockedWildcardOnPort(live, desired, alive)
	}
	for _, d := range desired {
		if live.port() != d.port() {
			continue
		}
		if wildcardPrecludes(live.IP, d.IP) || wildcardPrecludes(d.IP, live.IP) {
			return true
		}
	}
	return false
}

// blockedWildcardOnPort reports whether live is in the way of a desired
// wildcard on its port that isn't alive. If the wildcard is alive, the two
// already coexist, and removing live would only interrupt it on every pass.
func blockedWildcardOnPort(live Portal, desired, alive []Portal) bool {
	if live.wildcard() {
		return false // live IS the wildcard; nothing to clear for it
	}
	for _, d := range desired {
		if d.port() != live.port() || !d.wildcard() {
			continue
		}
		bound := false
		for _, a := range alive {
			if a.key() == d.key() {
				bound = true
				break
			}
		}
		if !bound {
			return true
		}
	}
	return false
}

// wildcardPrecludes reports whether w is a wildcard, which can't be added on a
// port where other is.
//
// "::" also covers IPv4, unless net.ipv6.bindv6only is set. "0.0.0.0" covers
// only IPv4, and works beside an IPv6 portal, but only if it is added first.
// The kernel's check for a duplicate portal reads the existing address as if it
// had the new one's family (linux v6.6 drivers/target/iscsi/iscsi_target.c,
// iscsit_check_np_match). For a new IPv4 portal that compares its address with
// the IPv6 portal's sin6_flowinfo, normally zero, so 0.0.0.0 is refused with
// EEXIST and any other address isn't. MEASURED on Azure Linux 3.0, kernel 6.6,
// one TPG:
//
//	[fd00:10:10::1]:9270  first          accepted
//	0.0.0.0:9270          after it       refused
//	10.10.0.99:9270       after it       accepted
//	[fd00:10:10::9]       after an IPv4  accepted
//
// With 0.0.0.0 first, both served discovery sessions.
//
// Removing a portal that needn't go delays new logins for a moment. Leaving one
// that must go fails the pass.
func wildcardPrecludes(w, other netip.Addr) bool {
	return other.IsValid() && w.Unmap().IsUnspecified()
}
