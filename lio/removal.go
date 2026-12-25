package lio

import (
	"os"
	"slices"
)

// Every helper here returns its errors: a LUN or mapped LUN that isn't removed
// still gives an initiator access.

// tpgRef identifies a TPG.
type tpgRef struct {
	iqn string
	tag int
}

// closeWrites stops the writes through what is about to go: the ACLs and mapped
// LUNs of rm, and tpgs. It comes before the first removal, for all of it, because
// removing a reservation holder's mapping ends the reservation (linux v6.6
// drivers/target/target_core_device.c, core_disable_device_list_for_node), and a
// host that it kept out could write until its own mapping went. If the pass then
// fails they stay stopped, until a later one wants the object.
//
// Disabling a TPG ends its sessions and waits for their commands
// (drivers/target/iscsi/iscsi_target.c, iscsit_release_sessions_for_tpg). In a TPG
// that stays, a mapped LUN is made read-only. The kernel looks at that when a
// command arrives (transport_lookup_cmd_lun), so a write that is already waiting
// for its data can still land. Linking a LUN or a mapped LUN elsewhere also ends a
// holder's reservation. Like removing only the holder, that is up to the caller.
func (a *applyCtx) closeWrites(rm RemoveSet, tpgs []tpgRef) error {
	// change writes to if the attribute is from. A mapped LUN that isn't linked is
	// neither.
	change := func(id, from, to string, attr []string) error {
		cur, err := a.fs.ReadAttr(attr...)
		if os.IsNotExist(err) || err == nil && cur != from {
			return nil
		}
		if err == nil {
			err = a.fs.WriteAttr(to, attr...)
		}
		if err != nil {
			return errf(KindKernelRejected, "remove", id, err)
		}
		a.note(id + "=" + to)
		return nil
	}

	for _, g := range tpgs {
		if err := change(tpgID(g.iqn, g.tag)+" enable", "1", "0", append(tpgPath(g.iqn, g.tag), "enable")); err != nil {
			return err
		}
	}
	mapped := slices.Clone(rm.MappedLUNs)
	for _, r := range rm.ACLs {
		names, err := a.fs.ReadDir(aclPath(r.IQN, r.Tag, r.Initiator)...)
		if err != nil && !notADir(err) {
			return errf(KindConfigfs, "remove", "acl/"+r.IQN+"/"+r.Initiator, err)
		}
		for _, name := range names {
			if idx, ok := parseLUN(name); ok {
				mapped = append(mapped, MappedLUNRef{r.IQN, r.Tag, r.Initiator, idx})
			}
		}
	}
	for _, r := range mapped {
		if err := change("mappedlun/"+r.Initiator+"/lun_"+itoa(r.Index)+" write_protect", "0", "1",
			append(mappedLunPath(r.IQN, r.Tag, r.Initiator, r.Index), "write_protect")); err != nil {
			return err
		}
	}
	return nil
}

// removeLUN unlinks a LUN's backstore symlink and removes the LUN dir.
func (a *applyCtx) removeLUN(iqn string, tag, index int) error {
	if err := a.unlinkAll(lunPath(iqn, tag, index)); err != nil {
		return errf(classifyRemove(err, KindConfigfs), "remove", "lun/"+iqn+"/lun_"+itoa(index), err)
	}
	if err := a.fs.Rmdir(lunPath(iqn, tag, index)...); err != nil {
		return errf(classifyRemove(err, KindBusy), "remove", "lun/"+iqn+"/lun_"+itoa(index), err)
	}
	return nil
}

// removeMappedLUN unlinks a mapped LUN's symlink and removes its dir.
func (a *applyCtx) removeMappedLUN(iqn string, tag int, initiator string, index int) error {
	if err := a.unlinkAll(mappedLunPath(iqn, tag, initiator, index)); err != nil {
		return errf(classifyRemove(err, KindConfigfs), "remove", "mappedlun/"+initiator+"/lun_"+itoa(index), err)
	}
	if err := a.fs.Rmdir(mappedLunPath(iqn, tag, initiator, index)...); err != nil {
		return errf(classifyRemove(err, KindBusy), "remove", "mappedlun/"+initiator+"/lun_"+itoa(index), err)
	}
	return nil
}

// removeACL removes an ACL's mapped LUNs then the ACL dir.
func (a *applyCtx) removeACL(iqn string, tag int, initiator string) error {
	children, err := a.fs.ReadDir(aclPath(iqn, tag, initiator)...)
	if err != nil && !os.IsNotExist(err) {
		return errf(KindConfigfs, "list", "acl/"+initiator, err)
	}
	for _, c := range children {
		if idx, ok := parseLUN(c); ok {
			if err := a.removeMappedLUN(iqn, tag, initiator, idx); err != nil {
				return err
			}
		}
	}
	if err := a.fs.Rmdir(aclPath(iqn, tag, initiator)...); err != nil {
		return errf(classifyRemove(err, KindBusy), "remove", "acl/"+iqn+"/"+initiator, err)
	}
	return nil
}

// removePortal removes a portal, if it is there.
func (a *applyCtx) removePortal(iqn string, tag int, p Portal) error {
	id := "portal/" + iqn + "/" + p.String()
	name, err := a.portalName(iqn, tag, p)
	if err != nil {
		return errf(KindConfigfs, "prune", id, err)
	}
	if name == "" {
		return nil
	}
	if err := a.fs.Rmdir(append(tpgPath(iqn, tag), "np", name)...); err != nil {
		return errf(classifyRemove(err, KindBusy), "prune", id, err)
	}
	a.note("pruned " + id)
	return nil
}

// removeTPG removes a TPG's ACLs, LUNs and portals, then the TPG. The kernel
// would let it while the TPG is enabled, but see closeWrites.
func (a *applyCtx) removeTPG(iqn string, tag int) error {
	id := tpgID(iqn, tag)
	// children lists a child group. One that is absent has nothing to remove.
	children := func(group string) ([]string, error) {
		names, err := a.fs.ReadDir(append(tpgPath(iqn, tag), group)...)
		if err != nil {
			if notADir(err) {
				return nil, nil
			}
			return nil, errf(KindConfigfs, "remove", id+"/"+group, err)
		}
		return names, nil
	}

	acls, err := children("acls")
	if err != nil {
		return err
	}
	for _, aclName := range acls {
		isDir, err := a.fs.IsDir(aclPath(iqn, tag, aclName)...)
		if err != nil && !notADir(err) {
			return errf(KindConfigfs, "remove", "acl/"+iqn+"/"+aclName, err)
		}
		if isDir {
			if err := a.removeACL(iqn, tag, aclName); err != nil {
				return err
			}
		}
	}
	luns, err := children("lun")
	if err != nil {
		return err
	}
	for _, ln := range luns {
		if idx, ok := parseLUN(ln); ok {
			if err := a.removeLUN(iqn, tag, idx); err != nil {
				return err
			}
		}
	}
	nps, err := children("np")
	if err != nil {
		return err
	}
	for _, np := range nps {
		if err := a.fs.Rmdir(append(tpgPath(iqn, tag), "np", np)...); err != nil {
			return errf(classifyRemove(err, KindBusy), "remove", "portal/"+iqn+"/"+np, err)
		}
	}
	if err := a.fs.Rmdir(tpgPath(iqn, tag)...); err != nil {
		return errf(classifyRemove(err, KindBusy), "remove", tpgID(iqn, tag), err)
	}
	return nil
}
