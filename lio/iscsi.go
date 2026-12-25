package lio

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// ensureTargets builds every target up to its LUNs, restores saved reservations,
// and only then gives hosts their access and sets the TPGs' enable flags.
func (a *applyCtx) ensureTargets(targets []Target) error {
	for _, t := range targets {
		if err := a.ensureTarget(t); err != nil {
			return err
		}
	}
	if err := a.restoreReservations(); err != nil {
		return err
	}
	targets = a.withoutHeld(targets)
	for _, t := range targets {
		for _, g := range t.TPGs {
			for _, acl := range g.ACLs {
				if err := a.ensureACL(t.IQN, g.Tag, acl); err != nil {
					return err
				}
			}
		}
	}
	for _, t := range targets {
		for _, g := range t.TPGs {
			if err := a.ensureEnable(t.IQN, g); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureTarget creates iscsi/<iqn> if absent, and its TPGs. It neither enables
// them nor maps hosts; see ensureTargets.
func (a *applyCtx) ensureTarget(t Target) error {
	id := "target/" + t.IQN
	// Loading iscsi_target_mod doesn't create the iscsi directory; mkdir does.
	if err := a.fs.Mkdir("iscsi"); err != nil {
		return errf(classifyCreate(err, KindConfigfs), "apply", id, err)
	}
	if ok, err := a.fs.Exists(targetPath(t.IQN)...); err != nil {
		return errf(KindConfigfs, "apply", id, err)
	} else if !ok {
		if err := a.fs.Mkdir(targetPath(t.IQN)...); err != nil {
			return errf(classifyCreate(err, KindKernelRejected), "apply", id, err)
		}
		a.note("created " + id)
	}
	for i := range t.TPGs {
		if err := a.ensureTPG(t.IQN, t.TPGs[i]); err != nil {
			return err
		}
	}
	return nil
}

// ensureTPG reconciles a TPG, its portals and its LUNs. It leaves the ACLs and
// the enable flag to ensureTargets.
func (a *applyCtx) ensureTPG(iqn string, tpg TPG) error {
	id := tpgID(iqn, tpg.Tag)
	if ok, err := a.fs.Exists(tpgPath(iqn, tpg.Tag)...); err != nil {
		return errf(KindConfigfs, "apply", id, err)
	} else if !ok {
		if err := a.fs.Mkdir(tpgPath(iqn, tpg.Tag)...); err != nil {
			return errf(classifyCreate(err, KindKernelRejected), "apply", id, err)
		}
		a.note("created " + id)
	}

	if err := a.ensureTPGAttrs(iqn, tpg); err != nil {
		return err
	}
	for _, p := range portalApplyOrder(tpg.Portals) {
		if err := a.ensurePortal(iqn, tpg.Tag, p); err != nil {
			return err
		}
	}
	for _, l := range tpg.LUNs {
		if err := a.ensureLUN(iqn, tpg.Tag, l); err != nil {
			return err
		}
	}
	return nil
}

// ensureTPGAttrs writes tpg's listed attributes. One that this kernel lacks is
// skipped, as discoverTPG does, and becomes drift.
func (a *applyCtx) ensureTPGAttrs(iqn string, tpg TPG) error {
	var written []string
	defer func() { a.tpgDrift(iqn, tpg, written) }()
	for _, k := range tpgAttrOrder(tpg) {
		p := append(tpgPath(iqn, tpg.Tag), "attrib", k)
		cur, err := a.fs.ReadAttr(p...)
		if os.IsNotExist(err) || (err == nil && cur == tpg.Attributes[k]) {
			continue
		}
		if err != nil {
			return errf(KindConfigfs, "apply", tpgID(iqn, tpg.Tag)+" attrib/"+k, err)
		}
		if err := a.fs.WriteAttr(tpg.Attributes[k], p...); err != nil {
			return errf(KindKernelRejected, "apply", tpgID(iqn, tpg.Tag)+" attrib/"+k, err)
		}
		written = append(written, k)
	}
	return nil
}

// tpgAttrOrder lists tpg's attributes in the order to write them, with
// cache_dynamic_acls last: the kernel ignores a 0 while generate_node_acls is 1,
// and sets it to 1 when generate_node_acls is.
func tpgAttrOrder(tpg TPG) []string {
	keys := sortedKeys(tpg.Attributes)
	if i := slices.Index(keys, "cache_dynamic_acls"); i >= 0 {
		keys = append(slices.Delete(keys, i, i+1), "cache_dynamic_acls")
	}
	return keys
}

// tpgDrift records each of tpg's attributes whose live value is not known to be
// the one asked for, and notes a change for those written that have it. A write
// that succeeds proves nothing: the kernel can accept a value and keep the old
// one (linux v6.6 drivers/target/iscsi/iscsi_target_tpg.c,
// iscsit_ta_cache_dynamic_acls).
func (a *applyCtx) tpgDrift(iqn string, tpg TPG, written []string) {
	for _, k := range tpgAttrOrder(tpg) {
		d := AttrDrift{Target: iqn, TPG: tpg.Tag, Attr: k, Desired: tpg.Attributes[k]}
		d.Live, d.Err = a.fs.ReadAttr(append(tpgPath(iqn, tpg.Tag), "attrib", k)...)
		if d.Err != nil || d.Live != d.Desired {
			a.drift = append(a.drift, d)
		} else if slices.Contains(written, k) {
			a.note(tpgID(iqn, tpg.Tag) + " attrib/" + k + "=" + d.Live)
		}
	}
}

func (a *applyCtx) ensureEnable(iqn string, tpg TPG) error {
	id := tpgID(iqn, tpg.Tag)
	want := "0"
	if tpg.Enable {
		want = "1"
	}
	ep := append(tpgPath(iqn, tpg.Tag), "enable")
	cur, err := a.fs.ReadAttr(ep...)
	if err != nil {
		return errf(KindConfigfs, "apply", id+" enable", err)
	}
	if cur != want {
		if err := a.fs.WriteAttr(want, ep...); err != nil {
			return errf(KindKernelRejected, "apply", id+" enable", err)
		}
		a.note(id + " enable=" + want)
	}
	return nil
}

// portalName finds the np/ entry for p, or "" if there is none. The kernel keeps
// the spelling given to mkdir, so another tool's entry may not be canonical.
func (a *applyCtx) portalName(iqn string, tag int, p Portal) (string, error) {
	names, err := a.fs.ReadDir(append(tpgPath(iqn, tag), "np")...)
	if err != nil {
		return "", err
	}
	for _, name := range names {
		if live, ok := ParsePortal(name); ok && live.key() == p.key() {
			return name, nil
		}
	}
	return "", nil
}

// ensurePortal creates np/<ip>:<port> if absent.
func (a *applyCtx) ensurePortal(iqn string, tag int, p Portal) error {
	id := "portal/" + iqn + "/" + p.String()
	if name, err := a.portalName(iqn, tag, p); err != nil {
		return errf(KindConfigfs, "apply", id, err)
	} else if name != "" {
		return nil
	}
	if err := a.fs.Mkdir(portalPath(iqn, tag, p)...); err != nil {
		return errf(classifyCreate(err, KindKernelRejected), "apply", id, err)
	}
	a.note("created " + id)
	return nil
}

// hasLUN reports whether a LUN of cfg exports b.
func (cfg Config) hasLUN(b Backstore) bool {
	for _, t := range cfg.Targets {
		for _, g := range t.TPGs {
			if slices.ContainsFunc(g.LUNs, func(l LUN) bool { return l.Backstore == b.Name }) {
				return true
			}
		}
	}
	return false
}

// ensureLUN creates lun/lun_<index> and symlinks it to its backstore. It holds the
// backstore instead if a host could write to it, through this TPG, before its
// saved reservation is back.
func (a *applyCtx) ensureLUN(iqn string, tag int, l LUN) error {
	if a.isHeld(l.Backstore) {
		return nil
	}
	id := "lun/" + iqn + "/lun_" + itoa(l.Index)
	bs, ok := a.ready[l.Backstore]
	if !ok {
		return errf(KindDependency, "apply", id,
			wrapf("references unknown backstore %q", l.Backstore))
	}
	if len(a.staged[bs.Name]) > 0 {
		if admits, err := a.admitsWriters(iqn, tag); err != nil {
			return err
		} else if admits {
			if err := a.takeDown(bs); err != nil {
				return err
			}
			a.hold(bs, false, fmt.Sprintf("generate_node_acls would let any initiator write to it through "+
				"%s tpgt_%d first", iqn, tag))
			return nil
		}
	}
	want := a.fs.Path(bs.objPath()...)

	if ok, err := a.fs.Exists(lunPath(iqn, tag, l.Index)...); err != nil {
		return errf(KindConfigfs, "apply", id, err)
	} else if ok {
		_, cur, err := a.fs.FindSymlink(lunPath(iqn, tag, l.Index)...)
		if err != nil {
			return errf(KindConfigfs, "apply", id, err)
		}
		if cur == want {
			return nil // present and correctly wired
		}
		if cur != "" {
			// The index is linked to another backstore. Relink it in place:
			// rmdir would fail with EBUSY while mapped LUNs link to it, but
			// unlinking works even while it is mapped (MEASURED). An initiator
			// that is using the LUN gets another device under it, with I/O
			// errors and a new capacity.
			if err := a.unlinkAll(lunPath(iqn, tag, l.Index)); err != nil {
				return errf(KindKernelRejected, "apply", id, err)
			}
			a.note("re-pointing " + id + " (was -> " + backstoreNameFromPath(cur) + ")")
		}
		// cur == "" : dir exists without a symlink — fall through to link it.
	} else if err := a.fs.Mkdir(lunPath(iqn, tag, l.Index)...); err != nil {
		return errf(classifyCreate(err, KindKernelRejected), "apply", id, err)
	}

	link := append(lunPath(iqn, tag, l.Index), alias())
	if err := a.fs.Symlink(want, link...); err != nil {
		return errf(KindKernelRejected, "apply", id, err)
	}
	a.note("created " + id + " -> " + l.Backstore)
	return nil
}

// ensureACL creates acls/<iqn> and its mapped LUNs.
func (a *applyCtx) ensureACL(iqn string, tag int, acl ACL) error {
	id := "acl/" + iqn + "/" + acl.InitiatorIQN
	if ok, err := a.fs.Exists(aclPath(iqn, tag, acl.InitiatorIQN)...); err != nil {
		return errf(KindConfigfs, "apply", id, err)
	} else if !ok {
		if err := a.fs.Mkdir(aclPath(iqn, tag, acl.InitiatorIQN)...); err != nil {
			return errf(classifyCreate(err, KindKernelRejected), "apply", id, err)
		}
		a.note("created " + id)
	}
	for _, m := range acl.MappedLUNs {
		if err := a.ensureMappedLUN(iqn, tag, acl.InitiatorIQN, m); err != nil {
			return err
		}
	}
	return nil
}

// ensureMappedLUN creates acls/<iqn>/lun_<index> -> the TPG LUN.
func (a *applyCtx) ensureMappedLUN(iqn string, tag int, initiator string, m MappedLUN) error {
	id := "mappedlun/" + initiator + "/lun_" + itoa(m.Index)
	want := a.fs.Path(lunPath(iqn, tag, m.TPGLUN)...)

	if ok, err := a.fs.Exists(mappedLunPath(iqn, tag, initiator, m.Index)...); err != nil {
		return errf(KindConfigfs, "apply", id, err)
	} else if ok {
		_, cur, err := a.fs.FindSymlink(mappedLunPath(iqn, tag, initiator, m.Index)...)
		if err != nil {
			return errf(KindConfigfs, "apply", id, err)
		}
		if cur == want {
			// Unlinking a TPG LUN's backstore revokes every mapping of it, and
			// linking another does not restore them. write_protect then reads
			// empty, and only a new link grants access again.
			wp, err := a.fs.ReadAttr(append(mappedLunPath(iqn, tag, initiator, m.Index), "write_protect")...)
			if err != nil {
				return errf(KindConfigfs, "apply", id+" write_protect", err)
			}
			if wp != "" {
				return a.ensureWriteProtect(iqn, tag, initiator, m, id)
			}
		}
		if cur != "" {
			// It links to another TPG LUN, or grants no access. Relink it in
			// place, like ensureLUN.
			if err := a.unlinkAll(mappedLunPath(iqn, tag, initiator, m.Index)); err != nil {
				return errf(KindKernelRejected, "apply", id, err)
			}
			a.note("re-pointing " + id)
		}
		// cur == "" : dir exists without a symlink — fall through to link it.
	} else if err := a.fs.Mkdir(mappedLunPath(iqn, tag, initiator, m.Index)...); err != nil {
		return errf(classifyCreate(err, KindKernelRejected), "apply", id, err)
	}

	if err := a.linkMappedLUN(iqn, tag, initiator, m); err != nil {
		return errf(KindKernelRejected, "apply", id, err)
	}
	a.note("created " + id + " -> lun_" + itoa(m.TPGLUN))
	return a.ensureWriteProtect(iqn, tag, initiator, m, id)
}

// linkMappedLUN links a mapped LUN to its TPG LUN, which is what grants access.
//
// The kernel takes the new grant's access mode from an existing dynamic mapping
// or else from the TPG's prod_mode_write_protect, and reads the latter only
// here (linux v6.6 drivers/target/target_core_fabric_configfs.c,
// target_fabric_mappedlun_link). A read-only mapping sets both first, so that
// it is never writable.
func (a *applyCtx) linkMappedLUN(iqn string, tag int, initiator string, m MappedLUN) error {
	dir := mappedLunPath(iqn, tag, initiator, m.Index)
	link := func() error {
		return a.fs.Symlink(a.fs.Path(lunPath(iqn, tag, m.TPGLUN)...), append(slices.Clone(dir), alias())...)
	}
	if !m.WriteProtect {
		return link()
	}
	if err := a.fs.WriteAttr("1", append(slices.Clone(dir), "write_protect")...); err != nil {
		return err
	}
	mode := append(tpgPath(iqn, tag), "attrib", "prod_mode_write_protect")
	prev, err := a.fs.ReadAttr(mode...)
	if err != nil {
		return err
	}
	if prev == "1" {
		return link()
	}
	if err := a.fs.WriteAttr("1", mode...); err != nil {
		return err
	}
	return errors.Join(link(), a.fs.WriteAttr(prev, mode...))
}

func (a *applyCtx) ensureWriteProtect(iqn string, tag int, initiator string, m MappedLUN, id string) error {
	want := "0"
	if m.WriteProtect {
		want = "1"
	}
	p := append(mappedLunPath(iqn, tag, initiator, m.Index), "write_protect")
	cur, err := a.fs.ReadAttr(p...)
	if err != nil {
		return errf(KindConfigfs, "apply", id+" write_protect", err)
	}
	if cur != want {
		if err := a.fs.WriteAttr(want, p...); err != nil {
			return errf(KindKernelRejected, "apply", id+" write_protect", err)
		}
		a.note(id + " write_protect=" + want)
	}
	return nil
}

// removeTarget removes a target and all that is in it, children first, as
// configfs requires.
func (a *applyCtx) removeTarget(iqn string) error {
	id := "target/" + iqn
	if ok, err := a.fs.Exists(targetPath(iqn)...); err != nil {
		return errf(KindConfigfs, "remove", "target/"+iqn, err)
	} else if !ok {
		return nil
	}
	tpgs, err := a.fs.ReadDir(targetPath(iqn)...)
	if err != nil {
		return errf(KindConfigfs, "remove", "target/"+iqn, err)
	}
	for _, td := range tpgs {
		tag, ok := parseTPGT(td)
		if !ok {
			continue
		}
		if err := a.removeTPG(iqn, tag); err != nil {
			return err
		}
	}
	if err := a.fs.Rmdir(targetPath(iqn)...); err != nil {
		return errf(classifyRemove(err, KindBusy), "remove", id, err)
	}
	a.note("removed " + id)
	return nil
}

// unlinkAll removes every symlink in a LUN's or mapped LUN's directory, if it
// exists.
func (a *applyCtx) unlinkAll(dirParts []string) error {
	links, err := a.fs.ListSymlinks(dirParts...)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, l := range links {
		if err := a.fs.Unlink(append(append([]string{}, dirParts...), l)...); err != nil {
			return err
		}
	}
	return nil
}

// discoverTargets reconstructs the iscsi/* hierarchy.
func discoverTargets(fs *configfs.FS) ([]Target, error) {
	iqns, err := fs.ReadDir("iscsi")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errf(KindConfigfs, "discover", "iscsi", err)
	}
	var out []Target
	for _, iqn := range iqns {
		// Skip iscsi fabric control entries that are not targets.
		if iqn == "discovery_auth" || iqn == "lio_version" {
			continue
		}
		if isDir, err := fs.IsDir("iscsi", iqn); err != nil {
			return nil, errf(KindConfigfs, "discover", "iscsi/"+iqn, err)
		} else if !isDir {
			continue // e.g. a stray file
		}
		t := Target{IQN: iqn}
		tpgDirs, err := fs.ReadDir("iscsi", iqn)
		if err != nil {
			return nil, errf(KindConfigfs, "discover", "iscsi/"+iqn, err)
		}
		for _, td := range tpgDirs {
			tag, ok := parseTPGT(td)
			if !ok {
				continue
			}
			tpg, err := discoverTPG(fs, iqn, tag)
			if err != nil {
				return nil, err
			}
			t.TPGs = append(t.TPGs, tpg)
		}
		out = append(out, t)
	}
	return out, nil
}

// discoveredTPGAttrs are the TPG attributes that Discover reads, so that a
// saved config restores them.
//
// They are all that the kernel has: MEASURED on Azure Linux 3.0, kernel
// 6.6.144.1, where each can also be written while the TPG is enabled or
// disabled. The list is explicit so that an attribute of a newer kernel doesn't
// become managed by itself, and then get written to an older one.
var discoveredTPGAttrs = []string{
	"authentication",
	"cache_dynamic_acls",
	"default_cmdsn_depth",
	"default_erl",
	"demo_mode_discovery",
	"demo_mode_write_protect",
	"fabric_prot_type",
	"generate_node_acls",
	"login_keys_workaround",
	"login_timeout",
	"prod_mode_write_protect",
	"t10_pi",
	"tpg_enabled_sendtargets",
}

func discoverTPG(fs *configfs.FS, iqn string, tag int) (TPG, error) {
	tpg := TPG{Tag: tag, Attributes: map[string]string{}}
	id := "iscsi/" + iqn + "/tpgt_" + itoa(tag)
	// enable always exists for a live TPG: an UNREADABLE value must not be
	// reported as "disabled", or a save/restore round-trip would disable a
	// live target. A genuinely absent attribute (ENOENT) is tolerated.
	en, err := fs.ReadAttr(append(tpgPath(iqn, tag), "enable")...)
	if err != nil && !os.IsNotExist(err) {
		return TPG{}, errf(KindConfigfs, "discover", id+" enable", err)
	}
	tpg.Enable = en == "1"
	for _, k := range discoveredTPGAttrs {
		v, err := fs.ReadAttr(append(tpgPath(iqn, tag), "attrib", k)...)
		if err != nil {
			if os.IsNotExist(err) {
				continue // not supported by this kernel — genuinely absent
			}
			return TPG{}, errf(KindConfigfs, "discover", id+" attrib/"+k, err)
		}
		tpg.Attributes[k] = v
	}

	// Portals.
	nps, err := fs.ReadDir(append(tpgPath(iqn, tag), "np")...)
	if err != nil {
		return TPG{}, errf(KindConfigfs, "discover", "iscsi/"+iqn+" np", err)
	}
	for _, np := range nps {
		if p, ok := ParsePortal(np); ok {
			tpg.Portals = append(tpg.Portals, p)
		}
	}

	// LUNs.
	luns, err := fs.ReadDir(append(tpgPath(iqn, tag), "lun")...)
	if err != nil {
		return TPG{}, errf(KindConfigfs, "discover", "iscsi/"+iqn+" lun", err)
	}
	for _, ld := range luns {
		idx, ok := parseLUN(ld)
		if !ok {
			continue
		}
		l := LUN{Index: idx}
		// The backstore symlink identifies what this LUN exposes; an
		// unreadable link must not silently yield an empty backstore name
		// (which Sync would treat as a mismatch and re-point in place).
		_, target, err := fs.FindSymlink(lunPath(iqn, tag, idx)...)
		if err != nil {
			return TPG{}, errf(KindConfigfs, "discover", id+" lun_"+itoa(idx), err)
		}
		if target != "" {
			l.Backstore = backstoreNameFromPath(target)
		}
		tpg.LUNs = append(tpg.LUNs, l)
	}

	// ACLs.
	acls, err := fs.ReadDir(append(tpgPath(iqn, tag), "acls")...)
	if err != nil {
		return TPG{}, errf(KindConfigfs, "discover", "iscsi/"+iqn+" acls", err)
	}
	for _, aclName := range acls {
		if isDir, err := fs.IsDir(aclPath(iqn, tag, aclName)...); err != nil {
			return TPG{}, errf(KindConfigfs, "discover", id+" acls/"+aclName, err)
		} else if !isDir {
			continue
		}
		acl := ACL{InitiatorIQN: aclName}
		children, err := fs.ReadDir(aclPath(iqn, tag, aclName)...)
		if err != nil {
			return TPG{}, errf(KindConfigfs, "discover", "acls/"+aclName, err)
		}
		for _, c := range children {
			idx, ok := parseLUN(c)
			if !ok {
				continue
			}
			m := MappedLUN{Index: idx}
			_, target, err := fs.FindSymlink(mappedLunPath(iqn, tag, aclName, idx)...)
			if err != nil {
				return TPG{}, errf(KindConfigfs, "discover", "acls/"+aclName+" lun_"+itoa(idx), err)
			}
			// An unlinked mapped LUN grants nothing. Reporting it as TPG LUN 0
			// would make a restore grant access to that disk.
			if m.TPGLUN, ok = parseLUN(lastPathSegment(target)); !ok {
				continue
			}
			wp, err := fs.ReadAttr(append(mappedLunPath(iqn, tag, aclName, idx), "write_protect")...)
			if err != nil && !os.IsNotExist(err) {
				return TPG{}, errf(KindConfigfs, "discover", "acls/"+aclName+" write_protect", err)
			}
			if err == nil && wp == "" {
				continue // linked, but the kernel holds no access entry for it
			}
			// An absent attribute does not show that writing is allowed.
			m.WriteProtect = wp != "0"
			acl.MappedLUNs = append(acl.MappedLUNs, m)
		}
		tpg.ACLs = append(tpg.ACLs, acl)
	}
	return tpg, nil
}

// portalApplyOrder returns portals with the wildcards first. The kernel takes
// 0.0.0.0:3260 beside [fd00::1]:3260 only if it is added first: see
// wildcardPrecludes.
func portalApplyOrder(portals []Portal) []Portal {
	if len(portals) < 2 {
		return portals
	}
	out := make([]Portal, len(portals))
	copy(out, portals)
	slices.SortStableFunc(out, func(a, b Portal) int {
		switch {
		case a.wildcard() && !b.wildcard():
			return -1
		case !a.wildcard() && b.wildcard():
			return 1
		}
		return 0
	})
	return out
}

// DiscoveredTPGAttrs returns a copy of the names of the TPG attributes that
// Discover reads. Any other that is set is not in a saved config.
func DiscoveredTPGAttrs() []string { return slices.Clone(discoveredTPGAttrs) }
