package lio

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// A full Sync reads the whole live tree back and visits every object, so its
// cost grows with the tree: on one of 200 volumes, about 85 ms to read it and
// 60 to 80 ms to visit objects that didn't change. Diff and ApplyDelta are for
// a caller that knows what changed. They don't replace Sync, which alone finds
// out what is live, and must run at startup and whenever the caller's view may
// be wrong.

// ErrStaleScope reports that the live tree isn't what a delta was computed
// against. A retry won't help; a Sync will.
var ErrStaleScope = errors.New("lio: delta scope is stale")

// Delta is an incremental change to a live tree, computed by Diff and applied
// by ApplyDelta.
type Delta struct {
	Add    Config    // objects to create or update, applied like Apply
	Remove RemoveSet // objects to remove, in reverse dependency order
}

// Empty reports whether the delta would change nothing.
func (d Delta) Empty() bool {
	return len(d.Add.Backstores) == 0 && len(d.Add.Targets) == 0 && d.Remove.Empty()
}

// LUNRef identifies a TPG LUN.
type LUNRef struct {
	IQN   string
	Tag   int
	Index int
}

// MappedLUNRef identifies an ACL's mapped LUN.
type MappedLUNRef struct {
	IQN       string
	Tag       int
	Initiator string
	Index     int
}

// ACLRef identifies a NodeACL.
type ACLRef struct {
	IQN       string
	Tag       int
	Initiator string
}

// RemoveSet names objects to remove. Their order here doesn't matter:
// ApplyDelta removes mapped LUNs, ACLs, LUNs and then backstores, since the
// kernel refuses with EBUSY to remove an object that another links to.
type RemoveSet struct {
	MappedLUNs []MappedLUNRef
	ACLs       []ACLRef
	LUNs       []LUNRef
	Backstores []Backstore
}

// Empty reports whether there is nothing to remove.
func (r RemoveSet) Empty() bool {
	return len(r.MappedLUNs) == 0 && len(r.ACLs) == 0 && len(r.LUNs) == 0 && len(r.Backstores) == 0
}

// Diff computes the change from prev to next. Like the config of an Apply, what
// is in d.Add is created or updated, and is complete: a LUN in it comes with
// its backstore, even one that didn't change.
//
// ok is false if a delta can't express the change, and the caller must then use
// Sync. That is so when targets, TPGs, portals, TPG attributes or an enable
// flag change, when a backstore keeps its name but changes type or HBA, and
// when a TPG LUN changes backstore, which revokes mapped LUNs that didn't
// change.
func Diff(prev, next Config) (d Delta, ok bool) {
	var add Config
	var rm RemoveSet
	// --- backstores: keyed by full configfs identity ---
	prevBS := map[string]Backstore{}
	for _, b := range prev.Backstores {
		prevBS[backstoreKey(b)] = b
	}
	nextBS := map[string]bool{}
	for _, b := range next.Backstores {
		k := backstoreKey(b)
		nextBS[k] = true
		if old, had := prevBS[k]; !had || !backstoreEqual(old, b) {
			add.Backstores = append(add.Backstores, b)
		}
	}
	for k, b := range prevBS {
		if !nextBS[k] {
			rm.Backstores = append(rm.Backstores, b)
		}
	}
	// A LUN names its backstore only by name, so it would keep pointing at the
	// old object, whose removal would then fail with EBUSY.
	for _, b := range next.Backstores {
		if movedIdentity(prevBS, b) {
			return Delta{}, false
		}
	}

	// --- targets and TPGs must match structurally ---
	if len(prev.Targets) != len(next.Targets) {
		return Delta{}, false
	}
	prevT := map[string]Target{}
	for _, t := range prev.Targets {
		prevT[t.IQN] = t
	}
	for _, nt := range next.Targets {
		pt, had := prevT[nt.IQN]
		if !had || len(pt.TPGs) != len(nt.TPGs) {
			return Delta{}, false
		}
		prevG := map[int]TPG{}
		for _, g := range pt.TPGs {
			prevG[g.Tag] = g
		}
		var addTPGs []TPG
		for _, ng := range nt.TPGs {
			pg, had := prevG[ng.Tag]
			if !had || pg.Enable != ng.Enable ||
				!maps.Equal(pg.Attributes, ng.Attributes) ||
				!samePortals(pg.Portals, ng.Portals) {
				return Delta{}, false
			}
			ag, changed, ok := diffTPG(nt.IQN, pg, ng, &rm)
			if !ok {
				return Delta{}, false
			}
			if changed {
				addTPGs = append(addTPGs, ag)
			}
		}
		if len(addTPGs) > 0 {
			add.Targets = append(add.Targets, Target{IQN: nt.IQN, TPGs: addTPGs})
		}
	}
	addReferencedBackstores(&add, next)
	return Delta{Add: add, Remove: rm}, true
}

// addReferencedBackstores adds to add the backstores that its LUNs name, from
// next. ensureLUN looks them up there.
func addReferencedBackstores(add *Config, next Config) {
	have := map[string]bool{}
	for _, b := range add.Backstores {
		have[b.Name] = true
	}
	byName := map[string]Backstore{}
	for _, b := range next.Backstores {
		byName[b.Name] = b
	}
	for _, t := range add.Targets {
		for _, g := range t.TPGs {
			for _, l := range g.LUNs {
				if have[l.Backstore] {
					continue
				}
				b, ok := byName[l.Backstore]
				if !ok {
					continue // Validate will report it
				}
				add.Backstores = append(add.Backstores, b)
				have[l.Backstore] = true
			}
		}
	}
}

// diffTPG computes the change within a TPG, adding removals to rm. ok is false
// if an existing LUN changed backstore; see Diff.
//
// The TPG it returns has only the LUNs and ACLs to apply. Enable is what both
// have: ensureTargets always writes it, so leaving it false would disable the
// TPG.
func diffTPG(iqn string, prev, next TPG, rm *RemoveSet) (out TPG, changed, ok bool) {
	out = TPG{Tag: next.Tag, Enable: next.Enable}

	prevLUN := map[int]LUN{}
	for _, l := range prev.LUNs {
		prevLUN[l.Index] = l
	}
	nextLUN := map[int]bool{}
	for _, l := range next.LUNs {
		nextLUN[l.Index] = true
		old, had := prevLUN[l.Index]
		if had && old != l {
			return TPG{}, false, false
		}
		if !had {
			out.LUNs = append(out.LUNs, l)
			changed = true
		}
	}
	for idx := range prevLUN {
		if !nextLUN[idx] {
			rm.LUNs = append(rm.LUNs, LUNRef{IQN: iqn, Tag: prev.Tag, Index: idx})
		}
	}

	prevACL := map[string]ACL{}
	for _, a := range prev.ACLs {
		prevACL[a.InitiatorIQN] = a
	}
	nextACL := map[string]bool{}
	for _, na := range next.ACLs {
		nextACL[na.InitiatorIQN] = true
		pa, had := prevACL[na.InitiatorIQN]
		if !had {
			out.ACLs = append(out.ACLs, na)
			changed = true
			continue
		}
		prevML := map[int]MappedLUN{}
		for _, ml := range pa.MappedLUNs {
			prevML[ml.Index] = ml
		}
		var addML []MappedLUN
		nextML := map[int]bool{}
		for _, ml := range na.MappedLUNs {
			nextML[ml.Index] = true
			if old, had := prevML[ml.Index]; !had || old != ml {
				addML = append(addML, ml)
			}
		}
		for idx := range prevML {
			if !nextML[idx] {
				rm.MappedLUNs = append(rm.MappedLUNs, MappedLUNRef{
					IQN: iqn, Tag: prev.Tag, Initiator: na.InitiatorIQN, Index: idx})
			}
		}
		if len(addML) > 0 {
			out.ACLs = append(out.ACLs, ACL{InitiatorIQN: na.InitiatorIQN, MappedLUNs: addML})
			changed = true
		}
	}
	for iqnKey := range prevACL {
		if !nextACL[iqnKey] {
			rm.ACLs = append(rm.ACLs, ACLRef{IQN: iqn, Tag: prev.Tag, Initiator: iqnKey})
		}
	}
	return out, changed, true
}

// movedIdentity reports whether prev has a backstore of the same name with
// another type or HBA.
func movedIdentity(prev map[string]Backstore, b Backstore) bool {
	for k, p := range prev {
		if p.Name == b.Name && k != backstoreKey(b) {
			return true
		}
	}
	return false
}

func backstoreEqual(a, b Backstore) bool {
	return a.Type == b.Type && a.HBA == b.HBA && a.Name == b.Name &&
		a.Dev == b.Dev && a.Size == b.Size && a.WWN == b.WWN &&
		a.BufferedIO == b.BufferedIO &&
		a.VendorID == b.VendorID && a.ProductID == b.ProductID &&
		a.Revision == b.Revision && maps.Equal(a.Attributes, b.Attributes)
}

func samePortals(a, b []Portal) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[netip.AddrPort]int{}
	for _, p := range a {
		seen[p.key()]++
	}
	for _, p := range b {
		seen[p.key()]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// ApplyDelta creates and updates what is in d.Add, then removes what is in
// d.Remove, so that a mapped LUN moved to a new TPG LUN has it before the old
// one goes.
//
// desired must be the complete config that d was computed for. First, all of it
// that d doesn't add is looked for in the live tree, and ErrStaleScope returned
// if something is missing. A tree that has been emptied would otherwise go
// unnoticed, since removing what isn't there succeeds. It also returns
// ErrStaleScope if an interrupted pass left a backstore unfinished, which Sync
// and Apply take down first.
//
// Like Sync it stops at the first error and undoes nothing. A backstore that it
// creates is held if its saved reservation can't be restored: see Report.Held.
// It doesn't check registrations, so Report.APTPLUnbound is nil, which says
// nothing; see VerifyAPTPL.
func (m *Manager) ApplyDelta(desired Config, d Delta) (Report, error) {
	var tm SyncTimings
	if err := desired.Validate(); err != nil {
		return Report{}, err
	}

	a := m.newApplyCtx(desired)
	if left, err := a.unfinished(); err != nil {
		return Report{}, err
	} else if len(left) > 0 {
		return Report{}, fmt.Errorf("%w: the pass that created backstore/%s did not finish", ErrStaleScope, left[0].Name)
	}
	if err := m.checkSerials(desired); err != nil {
		return Report{}, err
	}
	if err := m.checkScope(desired, d.Add); err != nil {
		return Report{}, err
	}

	for _, b := range d.Add.Backstores {
		if !slices.ContainsFunc(desired.Backstores, func(o Backstore) bool { return backstoreEqual(o, b) }) {
			return Report{}, errf(KindInvalidSpec, "apply-delta", "backstore/"+b.Name,
				wrapf("the desired config has no such backstore"))
		}
	}

	t0 := time.Now()
	if err := a.ensureBackstores(d.Add.Backstores); err != nil {
		tm.Apply = time.Since(t0)
		return Report{Changes: a.changes, Drift: a.drift, Held: a.held, Timings: tm}, err
	}
	if err := a.ensureTargets(d.Add.Targets); err != nil {
		tm.Apply = time.Since(t0)
		return Report{Changes: a.changes, Drift: a.drift, Held: a.held, Timings: tm}, err
	}
	tm.Apply = time.Since(t0)

	t0 = time.Now()
	err := a.closeWrites(d.Remove, nil)
	if err == nil {
		err = a.applyRemovals(d.Remove)
	}
	if err != nil {
		tm.Prune = time.Since(t0)
		return Report{Changes: a.changes, Drift: a.drift, Held: a.held, Timings: tm}, err
	}
	tm.Prune = time.Since(t0)

	return Report{Changes: a.changes, Drift: a.drift, Held: a.held, Timings: tm}, nil
}

// checkScope reports ErrStaleScope if an object of desired is absent and, unless
// it is a TPG or portal, isn't in add.
//
// It only lists directories, so it costs far less than Sync. It doesn't detect
// that an object was edited in place.
func (m *Manager) checkScope(desired, add Config) error {
	a := &applyCtx{fs: m.fs}
	for _, t := range desired.Targets {
		for _, g := range t.TPGs {
			id := tpgID(t.IQN, g.Tag)
			if ok, err := m.fs.Exists(tpgPath(t.IQN, g.Tag)...); err != nil {
				return errf(KindConfigfs, "apply-delta", id, err)
			} else if !ok {
				return fmt.Errorf("%w: %s is absent", ErrStaleScope, id)
			}
			for _, p := range g.Portals {
				if name, err := a.portalName(t.IQN, g.Tag, p); err != nil {
					return errf(KindConfigfs, "apply-delta", "portal/"+t.IQN+"/"+p.String(), err)
				} else if name == "" {
					return fmt.Errorf("%w: portal/%s/%s is absent", ErrStaleScope, t.IQN, p)
				}
			}
		}
	}

	found := map[string]bool{} // what is live, or added
	for _, p := range objectPaths(add) {
		found[m.fs.Path(p...)] = true
	}
	listed := map[string]bool{}
	for _, p := range objectPaths(desired) {
		dir := p[:len(p)-1]
		if full := m.fs.Path(dir...); !listed[full] {
			listed[full] = true
			names, err := m.fs.ReadDir(dir...)
			if err != nil && !os.IsNotExist(err) {
				return errf(KindConfigfs, "apply-delta", full, err)
			}
			for _, n := range names {
				found[filepath.Join(full, n)] = true
			}
		}
		if full := m.fs.Path(p...); !found[full] {
			return fmt.Errorf("%w: %s is absent", ErrStaleScope, full)
		}
	}
	return nil
}

// objectPaths lists the backstores, targets, LUNs, ACLs and mapped LUNs of cfg.
func objectPaths(cfg Config) (paths [][]string) {
	for _, b := range cfg.Backstores {
		paths = append(paths, b.objPath())
	}
	for _, t := range cfg.Targets {
		paths = append(paths, targetPath(t.IQN))
		for _, g := range t.TPGs {
			for _, l := range g.LUNs {
				paths = append(paths, lunPath(t.IQN, g.Tag, l.Index))
			}
			for _, acl := range g.ACLs {
				paths = append(paths, aclPath(t.IQN, g.Tag, acl.InitiatorIQN))
				for _, ml := range acl.MappedLUNs {
					paths = append(paths, mappedLunPath(t.IQN, g.Tag, acl.InitiatorIQN, ml.Index))
				}
			}
		}
	}
	return paths
}

// applyRemovals removes rm's objects in reverse dependency order. closeWrites has
// to come first.
func (a *applyCtx) applyRemovals(rm RemoveSet) error {
	for _, r := range rm.MappedLUNs {
		if err := a.removeMappedLUN(r.IQN, r.Tag, r.Initiator, r.Index); err != nil {
			return err
		}
		a.note(fmt.Sprintf("removed mappedlun/%s/lun_%d", r.Initiator, r.Index))
	}
	for _, r := range rm.ACLs {
		if err := a.removeACL(r.IQN, r.Tag, r.Initiator); err != nil {
			return err
		}
		a.note("removed acl/" + r.IQN + "/" + r.Initiator)
	}
	for _, r := range rm.LUNs {
		if err := a.removeLUN(r.IQN, r.Tag, r.Index); err != nil {
			return err
		}
		a.note(fmt.Sprintf("removed lun/%s/lun_%d", r.IQN, r.Index))
	}
	for _, b := range rm.Backstores {
		if err := a.removeBackstore(b); err != nil {
			return err
		}
	}
	return nil
}
