package lio

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// HeldBackstore is a desired backstore that was given to no host, because its
// saved SCSI-3 reservation could not be shown to be back in force, or could not be
// restored before a host writes. Serving it could let in a host that the
// reservation kept out.
type HeldBackstore struct {
	Name string
	// Unknown says the reservation's state could not be read. Otherwise it is
	// known not to be restored.
	Unknown bool
	Reason  string
}

func (h HeldBackstore) String() string {
	if h.Unknown {
		return "could not tell whether its saved SCSI-3 reservation was restored: " + h.Reason
	}
	return "its saved SCSI-3 reservation was not restored: " + h.Reason
}

// HeldBySaved returns why creating b for cfg, the complete desired config, would
// hold it, going by its saved reservation. It is "" if that doesn't rule out
// serving it. A pass can still hold it, for what it finds in the live tree.
func (m *Manager) HeldBySaved(cfg Config, b Backstore) (string, error) {
	saved, err := m.newApplyCtx(cfg).savedFor(b, "backstore/"+b.Name)
	if err != nil {
		return "", err
	}
	_, held := planAPTPL(cfg, b, saved)
	return held, nil
}

// unexplained returns why the reservation in recs can't be restored, or "" if
// staged restores it, it has ended, or there is none.
//
// Every registrant holds an All Registrants reservation, so that one has ended
// only if all of them were detached.
func unexplained(recs, staged []aptplRecord) string {
	h := holderOf(recs)
	if !h.Holder || holderOf(staged).Holder {
		return ""
	}
	var missing []string
	for _, r := range recs {
		if (r.Holder || allRegistrants(h.ResType)) && !r.Detached {
			missing = append(missing, fmt.Sprintf("%s (mapped LUN %d, target LUN %d)", r.Initiator, r.MappedLUN, r.TargetLUN))
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("it was reserved (%s) by %s, which is not mapped as it was then, and "+
		"there is no record of detaching it since", prTypes[h.ResType], strings.Join(missing, ", "))
}

// hold leaves b out of the rest of the pass.
func (a *applyCtx) hold(b Backstore, unknown bool, reason string) {
	a.held = append(a.held, HeldBackstore{Name: b.Name, Unknown: unknown, Reason: reason})
	a.desired.Targets = a.withoutHeld(a.desired.Targets)
	a.desired.Backstores = slices.DeleteFunc(slices.Clone(a.desired.Backstores),
		func(d Backstore) bool { return d.Name == b.Name })
}

func (a *applyCtx) isHeld(name string) bool {
	return slices.ContainsFunc(a.held, func(h HeldBackstore) bool { return h.Name == name })
}

// withoutHeld returns targets, which may be only a part of the config, without
// the exports of held backstores.
func (a *applyCtx) withoutHeld(targets []Target) []Target {
	if len(a.held) == 0 {
		return targets
	}
	out := slices.Clone(targets)
	for i, t := range out {
		out[i].TPGs = slices.Clone(t.TPGs)
		for j, g := range out[i].TPGs {
			held := map[int]bool{}
			for _, l := range g.LUNs {
				held[l.Index] = a.isHeld(l.Backstore)
			}
			g.LUNs = slices.DeleteFunc(slices.Clone(g.LUNs), func(l LUN) bool { return held[l.Index] })
			g.ACLs = slices.Clone(g.ACLs)
			for k, acl := range g.ACLs {
				g.ACLs[k].MappedLUNs = slices.DeleteFunc(slices.Clone(acl.MappedLUNs),
					func(m MappedLUN) bool { return held[m.TPGLUN] })
			}
			out[i].TPGs[j] = g
		}
	}
	return out
}

// admitsWriters reports whether a LUN linked in this TPG now could be written to
// through it without an explicit ACL. The kernel gives a new LUN to every
// initiator logged in like that (linux v6.6 drivers/target/target_core_device.c,
// core_dev_add_lun).
func (a *applyCtx) admitsWriters(iqn string, tag int) (bool, error) {
	for _, closed := range []struct{ val, attr string }{
		{"0", "enable"}, {"0", "attrib/generate_node_acls"}, {"1", "attrib/demo_mode_write_protect"},
	} {
		v, err := a.fs.ReadAttr(append(tpgPath(iqn, tag), strings.Split(closed.attr, "/")...)...)
		if err != nil {
			return false, errf(KindConfigfs, "apply", tpgID(iqn, tag)+" "+closed.attr, err)
		}
		if v == closed.val {
			return false, nil
		}
	}
	return true, nil
}

// unprovenMark is the alias of a backstore from before saved records are loaded
// onto it until they are all bound and its reservation is proven. Until then its
// mappings are read-only. The kernel does not use the alias, and lets it be
// written at any time (linux v6.6 drivers/target/target_core_configfs.c,
// target_dev_alias_store).
const unprovenMark = "saved SCSI-3 reservation not proven yet"

func (a *applyCtx) mark(b Backstore, alias string) error {
	if err := a.fs.WriteAttr(alias, append(b.objPath(), "alias")...); err != nil {
		return errf(KindKernelRejected, "apply", "backstore/"+string(b.Type)+"/"+b.Name+" alias", err)
	}
	return nil
}

// unfinished returns the live backstores with the mark, which an interrupted pass
// left. Creating one again is the only way to load the records that apply now, and
// to drop the ones that no longer do.
func (a *applyCtx) unfinished() ([]Backstore, error) {
	backstores, err := liveBackstores(a.fs)
	if err != nil {
		return nil, err
	}
	var out []Backstore
	for _, b := range backstores {
		alias, err := a.fs.ReadAttr(append(b.objPath(), "alias")...)
		if err != nil && !os.IsNotExist(err) {
			return nil, errf(KindConfigfs, "apply", "backstore/"+string(b.Type)+"/"+b.Name+" alias", err)
		}
		if alias == unprovenMark {
			out = append(out, b)
		}
	}
	return out, nil
}

// removeUnfinished takes down what an interrupted pass left, whether it is still
// desired or not. It comes before anything that could let a host write to it, and
// before the live serials are checked: one that has moved to another object would
// otherwise keep this one from ever being removed.
func (a *applyCtx) removeUnfinished() error {
	backstores, err := a.unfinished()
	if err != nil {
		return err
	}
	for _, b := range backstores {
		if err := a.takeDown(b); err != nil {
			return err
		}
	}
	return nil
}

// restoreReservations brings the records loaded in this pass into force, before
// any host can write to their backstores. A backstore for which that isn't shown
// is taken down and held.
func (a *applyCtx) restoreReservations() error {
	for _, b := range a.desired.Backstores {
		staged := a.staged[b.Name]
		if len(staged) == 0 {
			continue
		}
		unknown, reason, err := a.bindStaged(b, staged)
		if err != nil {
			return err
		}
		if reason == "" {
			if err := a.mark(b, ""); err != nil {
				return err
			}
			continue
		}
		if err := a.takeDown(b); err != nil {
			return err
		}
		a.hold(b, unknown, reason)
	}
	return nil
}

// bindStaged makes the mappings that bind the records loaded onto b, and returns
// why its state isn't the one they give, or "" if it is. The reservation comes
// first, as some types keep other hosts from reading too.
//
// Every mapping is read-only here. The kernel grants a mapping before it binds
// the records saved with it (linux v6.6 drivers/target/target_core_device.c,
// core_dev_add_initiator_node_lun_acl), and a record binds whatever has happened
// to the reservation since. A read-only mapping refuses PERSISTENT RESERVE OUT
// too, so nothing can happen to it until all records are bound.
//
// The PRgeneration counts the registrations made since the device was. The kernel
// binds none while an SPC-2 reservation is active, with no error (linux v6.6
// drivers/target/target_core_pr.c, core_scsi3_check_aptpl_registration), and the
// list that it shows of them can be cut off.
func (a *applyCtx) bindStaged(b Backstore, staged []aptplRecord) (unknown bool, reason string, err error) {
	bind := func(r aptplRecord) error {
		m := MappedLUN{Index: r.MappedLUN, TPGLUN: r.TargetLUN, WriteProtect: true}
		return a.ensureACL(r.Target, r.TPGT, ACL{InitiatorIQN: r.Initiator, MappedLUNs: []MappedLUN{m}})
	}
	if h := holderOf(staged); h.Holder {
		if err := bind(h); err != nil {
			return false, "", err
		}
		st, err := readPRState(a.fs, b)
		live := st.Reservation
		switch {
		case err != nil:
			return true, err.Error(), nil
		case live.Holder == "":
			return false, fmt.Sprintf("%s held it, and nothing holds a reservation now", h.Initiator), nil
		case !live.known():
			return true, "the type or target port of the live reservation could not be read", nil
		case !restores(staged, live):
			return false, fmt.Sprintf("%s held it, and now %s holds one", h.reservation(h.ResType), live), nil
		}
	}
	for _, r := range staged {
		if err := bind(r); err != nil {
			return false, "", err
		}
	}
	gen, err := a.fs.ReadAttr(append(b.objPath(), "pr", "res_pr_generation")...)
	if err != nil {
		return true, err.Error(), nil
	}
	if gen != fmt.Sprintf("0x%08x", len(staged)) {
		return false, fmt.Sprintf("the PRgeneration is %s after binding %d registrations", gen, len(staged)), nil
	}
	return false, "", nil
}

// exposes reports whether a live TPG LUN exposes b. Another backstore can have
// the same name, on another HBA.
func (a *applyCtx) exposes(iqn string, tag int, l LUN, b Backstore) (bool, error) {
	if l.Backstore != b.Name {
		return false, nil
	}
	_, target, err := a.fs.FindSymlink(lunPath(iqn, tag, l.Index)...)
	if err != nil && !os.IsNotExist(err) { // this pass may have removed it
		return false, errf(KindConfigfs, "apply", "lun/"+iqn+"/lun_"+itoa(l.Index), err)
	}
	return target == a.fs.Path(b.objPath()...), nil
}

// takeDown removes b and everything that exports it.
func (a *applyCtx) takeDown(b Backstore) error {
	targets, err := discoverTargets(a.fs)
	if err != nil {
		return err
	}
	for _, t := range targets {
		for _, g := range t.TPGs {
			for _, l := range g.LUNs {
				if ok, err := a.exposes(t.IQN, g.Tag, l, b); err != nil {
					return err
				} else if !ok {
					continue
				}
				if err := a.removeMappingsOf(t.IQN, g, l.Index); err != nil {
					return err
				}
				if err := a.removeLUN(t.IQN, g.Tag, l.Index); err != nil {
					return err
				}
			}
		}
	}
	return a.removeBackstore(b)
}

// removeMappingsOf removes every mapping of a TPG LUN. It reads the directories,
// as Discover omits mapped LUNs that grant no access.
func (a *applyCtx) removeMappingsOf(iqn string, g TPG, lun int) error {
	want := a.fs.Path(lunPath(iqn, g.Tag, lun)...)
	for _, acl := range g.ACLs {
		names, err := a.fs.ReadDir(aclPath(iqn, g.Tag, acl.InitiatorIQN)...)
		if err != nil {
			return errf(KindConfigfs, "remove", "acl/"+iqn+"/"+acl.InitiatorIQN, err)
		}
		for _, name := range names {
			idx, ok := parseLUN(name)
			if !ok {
				continue
			}
			_, cur, err := a.fs.FindSymlink(mappedLunPath(iqn, g.Tag, acl.InitiatorIQN, idx)...)
			if err != nil {
				return errf(KindConfigfs, "remove", "mappedlun/"+acl.InitiatorIQN+"/"+name, err)
			}
			if cur != want {
				continue
			}
			if err := a.removeMappedLUN(iqn, g.Tag, acl.InitiatorIQN, idx); err != nil {
				return err
			}
		}
	}
	return nil
}
