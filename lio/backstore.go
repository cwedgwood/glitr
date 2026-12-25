package lio

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// applyCtx is the state of one pass: what it wants, what it changed and what it
// found it couldn't.
type applyCtx struct {
	fs      *configfs.FS
	changes []string
	drift   []AttrDrift

	// ready holds the backstores this pass has dealt with, by name. A LUN can link
	// only to one of them.
	ready map[string]Backstore

	// refs is what exported counts, once it has been asked.
	refs map[string]int

	// desired is the complete desired config, also when the pass applies only
	// a part of it. Whether a saved registration is still exported depends on
	// all of it.
	desired Config

	// saved supplies saved SCSI-3 reservations. See Manager.SetSavedReservations.
	saved func(Backstore) (SavedReservations, error)

	// staged holds the records loaded onto each backstore this pass created.
	staged map[string][]aptplRecord

	// held lists the backstores this pass left out. They are not in desired.
	held []HeldBackstore
}

func (m *Manager) newApplyCtx(desired Config) *applyCtx {
	return &applyCtx{fs: m.fs, ready: map[string]Backstore{}, desired: desired, saved: m.saved}
}

func (a *applyCtx) note(s string) { a.changes = append(a.changes, s) }

// immutableWhileExported reports whether a failed attribute write is the kernel
// refusing to change a property of an exported device (linux v6.6
// drivers/target/target_core_configfs.c, block_size_store,
// optimal_sectors_store and force_pr_aptpl_store). No pass can succeed then, so
// it is reported as drift. Any other failure is an error: skipped, it would
// leave a device in service with the wrong geometry.
//
// The kernel gives EINVAL for a bad value too. Config.Validate and validateAttr
// catch those for the attributes they know; for others a bad value on an exported
// device is reported as drift. A list of the immutable attributes here would be
// wrong as soon as a kernel added one.
//
// The kernel tests dev->export_count, which configfs doesn't show, so this
// counts what increments it.
func (a *applyCtx) immutableWhileExported(b Backstore, err error) bool {
	if !errors.Is(err, syscall.EINVAL) {
		return false
	}
	exported, cerr := a.exported(b)
	return cerr == nil && exported
}

// exported reports whether a TPG LUN linked to b when it was first asked, which is
// before the pass links any. It counts them for all backstores at once, as that
// means reading every LUN.
//
// It sees only the iSCSI fabric. The kernel's dev->export_count includes others
// (loopback, vhost). For a backstore exported only there, the kernel's refusal to
// change or remove it is an error.
func (a *applyCtx) exported(b Backstore) (bool, error) {
	if a.refs == nil {
		refs, err := a.lunRefCounts()
		if err != nil {
			return false, err
		}
		a.refs = refs
	}
	return a.refs[a.fs.Path(b.objPath()...)] > 0, nil
}

// lunRefCounts counts, for each backstore's path, the TPG LUNs that link to it.
func (a *applyCtx) lunRefCounts() (map[string]int, error) {
	iqns, err := a.fs.ReadDir("iscsi")
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]int{}, nil
		}
		return nil, err
	}
	counts := map[string]int{}
	for _, iqn := range iqns {
		tpgs, err := a.fs.ReadDir("iscsi", iqn)
		if err != nil {
			// "iscsi" also has entries that aren't targets, such as
			// discovery_auth and lio_version.
			if notADir(err) {
				continue
			}
			return nil, err
		}
		for _, tpg := range tpgs {
			if !strings.HasPrefix(tpg, "tpgt_") {
				continue
			}
			luns, err := a.fs.ReadDir("iscsi", iqn, tpg, "lun")
			if err != nil {
				if notADir(err) {
					continue
				}
				return nil, err
			}
			for _, lun := range luns {
				_, target, err := a.fs.FindSymlink("iscsi", iqn, tpg, "lun", lun)
				if err != nil {
					if notADir(err) {
						continue
					}
					return nil, err
				}
				if target != "" {
					counts[target]++
				}
			}
		}
	}
	return counts, nil
}

// notADir reports whether err means that a path is absent or isn't a directory,
// which is ordinary while walking a tree that mixes objects with attributes.
func notADir(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR)
}

// AttrDrift is one managed attribute that does not have its desired value: a
// backstore's, which the kernel will not change while it is exported, or a
// TPG's, which the kernel lacks or did not apply.
type AttrDrift struct {
	// Backstore is the object name, matching Backstore.Name. It is empty for a
	// TPG's attribute, which Target and TPG name instead.
	Backstore string
	Type      BackstoreType
	Target    string
	TPG       int
	// Attr is the attrib/ key, e.g. "block_size".
	Attr string
	// Live is the value as read, or as written by a pass that made an
	// emulate_write_cache agree with the backing mode. It equals Desired for one
	// that is as wanted but untrue, because the backing mode isn't.
	Live, Desired string
	// Err is set if the live value could not be read. Live is then empty and
	// says nothing. Attr is empty too if the failure was about the whole
	// object.
	Err error
}

// String describes the drift. A block size or write cache that differs is
// spelled out, because the initiator is then using a device with another
// geometry, or another durability, than the configured one.
func (d AttrDrift) String() string {
	id := "backstore/" + string(d.Type) + "/" + d.Backstore
	if d.Target != "" {
		id = tpgID(d.Target, d.TPG)
		if os.IsNotExist(d.Err) {
			return fmt.Sprintf("%s: attrib/%s is not supported by this kernel, wanted %s", id, d.Attr, d.Desired)
		}
		if d.Err == nil {
			return fmt.Sprintf("%s: attrib/%s is %s, wanted %s -- the kernel did not apply it",
				id, d.Attr, d.Live, d.Desired)
		}
	}
	if d.Err != nil {
		what := "the backstore"
		if d.Attr != "" {
			what = "attrib/" + d.Attr
		}
		return fmt.Sprintf(
			"%s: %s could not be read (%v) -- whether the live device matches the "+
				"desired configuration is UNKNOWN", id, what, d.Err)
	}
	if d.Attr == "block_size" {
		return fmt.Sprintf(
			"%s: GEOMETRY MISMATCH -- the live device has block_size %s but %s is the desired "+
				"value; initiators see %s while the desired configuration says %s. It cannot be changed "+
				"while the volume is exported; unexport it (an operator decision about a device "+
				"an initiator may have mounted) to converge",
			id, d.Live, d.Desired, d.Live, d.Desired)
	}
	if d.Attr == "emulate_write_cache" {
		claim, why := "no cache", "but "+d.Desired+" is the desired value"
		if d.Live == "1" {
			claim = "a volatile cache"
		}
		if d.Live == d.Desired {
			why = "as desired, but that is untrue of the live backing mode"
		}
		return fmt.Sprintf(
			"%s: WRITE CACHE MODE MISMATCH -- the initiator is told that there is %s "+
				"(emulate_write_cache is %s), %s. The backing mode is fixed when the object is created. "+
				"A pass makes the attribute agree with it, so that the device doesn't lie about its "+
				"durability; if the mode isn't the desired one, it converges on the next boot, when "+
				"the backstore is rebuilt from the desired config",
			id, claim, d.Live, why)
	}
	return fmt.Sprintf(
		"%s: attrib/%s is %s, wanted %s -- immutable while the volume is exported, left alone",
		id, d.Attr, d.Live, d.Desired)
}

// driftUnknown records that a live value could not be read, which must not pass
// for agreement.
func (a *applyCtx) driftUnknown(b Backstore, key string, err error) {
	a.drift = append(a.drift, AttrDrift{
		Backstore: b.Name, Type: b.Type, Attr: key, Err: err,
	})
}

func (a *applyCtx) driftNote(b Backstore, key, cur, want string) {
	a.drift = append(a.drift, AttrDrift{
		Backstore: b.Name, Type: b.Type, Attr: key, Live: cur, Desired: want,
	})
}

func (a *applyCtx) ensureBackstores(backstores []Backstore) error {
	for _, b := range backstores {
		if err := a.ensureBackstore(b); err != nil {
			return err
		}
	}
	return nil
}

// checkSerials refuses a desired config that could put a second device with some
// serial in service, or have one take over from another: initiators take equal
// serials for paths to one device, and it wouldn't have the other's reservations.
// Swapping the serials of two devices is refused too. Case makes no difference, as
// the kernel derives the same NAA identifier (linux v6.6
// drivers/target/target_core_spc.c, spc_gen_naa_6h_vendor_specific).
func (m *Manager) checkSerials(desired Config) error {
	wanted, owner := map[string]bool{}, map[string]string{}
	for _, b := range desired.Backstores {
		p := m.fs.Path(b.objPath()...)
		wanted[p], owner[b.WWN] = true, p
	}
	backstores, err := liveBackstores(m.fs)
	if err != nil {
		return err
	}
	live := map[string]string{}
	for _, b := range backstores {
		raw, err := m.fs.ReadAttr(append(b.objPath(), "wwn", "vpd_unit_serial")...)
		serial, p := strings.ToLower(lastField(raw, ':')), m.fs.Path(b.objPath()...)
		if os.IsNotExist(err) || (err == nil && serial == "") {
			continue
		} else if err != nil {
			return errf(KindConfigfs, "apply", "backstore/"+backstoreKey(b), err)
		}
		other := cmp.Or(owner[serial], live[serial])
		if other != "" && other != p && (owner[serial] != "" || wanted[p] || wanted[other]) {
			return errf(KindIncompatible, "apply", "backstore/"+backstoreKey(b),
				wrapf("it has serial %s, which is also that of %s; remove one of them first", serial, other))
		}
		live[serial] = p
	}
	return nil
}

// ensureBackstore reconciles a single core backstore.
//
// One that is about to be exported for the first time, and has anything saved for
// it, is created again, whatever left it there: only onto a new object can saved
// records be loaded and proven. So is one that isn't exported and has another
// serial: the saved reservation goes by the serial, so an existing object never gets
// a new one.
//
// fileio create sequence, in the order the kernel requires:
//
//	mkdir core/<plugin>_<hba>            # HBA
//	mkdir core/<plugin>_<hba>/<name>     # storage object
//	control  <- fd_dev_name=<dev>,fd_dev_size=<bytes>
//	udev_path<- <dev>
//	enable   <- 1
func (a *applyCtx) ensureBackstore(b Backstore) error {
	id := "backstore/" + string(b.Type) + "/" + b.Name

	exists, err := a.fs.Exists(b.objPath()...)
	if err != nil {
		return errf(KindConfigfs, "apply", id, err)
	}
	enabled, exported, sameSerial := false, false, false
	if exists {
		// Not knowing is not the same as not enabled: creating it again would
		// write to a device that a host may be using.
		v, err := a.fs.ReadAttr(append(b.objPath(), "enable")...)
		if err != nil && !os.IsNotExist(err) {
			return errf(KindConfigfs, "apply", id,
				wrapf("the object exists but its enable state could not be read: %v", err))
		}
		enabled = v == "1"
	}
	if enabled {
		cur, err := a.fs.ReadAttr(append(b.objPath(), "udev_path")...)
		if err != nil {
			return errf(KindConfigfs, "apply", id, err)
		}
		if cur != b.Dev {
			return errf(KindIncompatible, "apply", id,
				wrapf("backing path is %q, want %q", cur, b.Dev))
		}
		raw, err := a.fs.ReadAttr(append(b.objPath(), "wwn", "vpd_unit_serial")...)
		if err != nil {
			return errf(KindConfigfs, "apply", id, err)
		}
		if exported, err = a.exported(b); err != nil {
			return errf(KindConfigfs, "apply", id, err)
		}
		serial := lastField(raw, ':')
		sameSerial = serial == b.WWN
		if exported && !sameSerial {
			return errf(KindIncompatible, "apply", id,
				wrapf("it is exported with serial %q, want %q", serial, b.WWN))
		}
	}
	var saved SavedReservations
	keep := exported || sameSerial && !a.desired.hasLUN(b)
	if !keep {
		if saved, err = a.savedFor(b, id); err != nil {
			return err
		}
		keep = sameSerial && len(saved.recs) == 0
	}
	if keep {
		a.ready[b.Name] = b
		return a.reconcileBackstoreMutable(b, id)
	}

	if exists && b.Type == IBlock {
		info, err := a.fs.ReadAttr(append(b.objPath(), "info")...)
		if err == nil {
			err = checkWritable(info)
		}
		if err != nil {
			return errf(KindConfigfs, "apply", id+" info", err)
		}
	}
	control, err := b.controlString()
	if err != nil {
		return errf(KindInvalidSpec, "apply", id, err)
	}
	staged, reason := planAPTPL(a.desired, b, saved)
	if exists {
		// Records that an earlier create had already loaded cannot be read or
		// withdrawn, and the kernel keeps duplicates: once the reservation has
		// moved on, a second copy of the old holder would take it back. Only
		// removing the object drops them.
		if err := a.removeBackstore(b); err != nil {
			return err
		}
	}
	if reason != "" {
		a.hold(b, false, reason)
		return nil
	}
	if err := a.fs.Mkdir(b.hbaPath()...); err != nil {
		return errf(classifyCreate(err, KindConfigfs), "apply", id, err)
	}
	if err := a.fs.Mkdir(b.objPath()...); err != nil {
		return errf(classifyCreate(err, KindConfigfs), "apply", id, err)
	}
	if err := a.fs.WriteAttr(control, append(b.objPath(), "control")...); err != nil {
		return errf(KindKernelRejected, "apply", id, err)
	}
	if err := a.fs.WriteAttr(b.Dev, append(b.objPath(), "udev_path")...); err != nil {
		return errf(KindKernelRejected, "apply", id, err)
	}
	// Saved records are loaded before enable, which the kernel would take until the
	// device is exported. A pass that fails here then leaves an object that was
	// never enabled, and the next one creates it again.
	if err := a.loadAPTPL(b, id, staged); err != nil {
		return err
	}
	if err := a.fs.WriteAttr("1", append(b.objPath(), "enable")...); err != nil {
		return errf(KindKernelRejected, "apply", id, err)
	}
	// After enable, which resets block_size to the device's default, and before
	// the backstore is mapped, which makes most of these immutable.
	for _, k := range sortedKeys(b.Attributes) {
		if err := a.fs.WriteAttr(b.Attributes[k], append(b.objPath(), "attrib", k)...); err != nil {
			return errf(KindKernelRejected, "apply", id+" attrib/"+k, err)
		}
	}
	for _, f := range b.wwnDirFields() {
		if f.val == "" {
			continue
		}
		if err := a.fs.WriteAttr(f.val, append(b.objPath(), "wwn", f.key)...); err != nil {
			return errf(KindKernelRejected, "apply", id+" wwn/"+f.key, err)
		}
	}
	if err := a.fs.WriteAttr(b.WWN, append(b.objPath(), "wwn", "vpd_unit_serial")...); err != nil {
		return errf(KindKernelRejected, "apply", id, err)
	}
	a.note("created " + id)
	a.ready[b.Name] = b
	return nil
}

// savedFor returns what the provider installed by Manager.SetSavedReservations has
// for a backstore.
func (a *applyCtx) savedFor(b Backstore, id string) (SavedReservations, error) {
	if a.saved == nil {
		return SavedReservations{}, nil
	}
	saved, err := a.saved(b)
	if err != nil {
		return SavedReservations{}, errf(KindInvalidSpec, "apply", id+" pr/res_aptpl_metadata", err)
	}
	return saved, nil
}

// planAPTPL returns the saved SCSI-3 Persistent Reservation registrations to load
// onto a backstore of cfg about to be created (see recordsToStage), and why it has to
// be held, or "".
func planAPTPL(cfg Config, b Backstore, saved SavedReservations) (staged []aptplRecord, held string) {
	staged = recordsToStage(exportsOf(cfg, b), saved.recs)
	return staged, unexplained(saved.recs, staged)
}

// loadAPTPL loads the staged records onto a just-created backstore, and marks it
// until restoreReservations has bound them.
//
// The kernel parses one registration per write, and refuses the framing and the
// base of res_type that it saves them with (see aptplRecord.metadata).
func (a *applyCtx) loadAPTPL(b Backstore, id string, staged []aptplRecord) error {
	if len(staged) > 0 {
		if err := a.mark(b, unprovenMark); err != nil {
			return err
		}
	}
	for _, rec := range staged {
		if err := a.fs.WriteAttr(rec.metadata(), append(b.objPath(), "pr", "res_aptpl_metadata")...); err != nil {
			return errf(KindKernelRejected, "apply", id+" pr/res_aptpl_metadata", err)
		}
		a.note("staged PR registration on " + id)
	}
	if a.staged == nil {
		a.staged = map[string][]aptplRecord{}
	}
	a.staged[b.Name] = staged
	return nil
}

// wwnDirFields are the identity strings under wwn/ that read back as they were
// written. MEASURED on Azure Linux 3.0, kernel 6.6.144.1: they are not padded,
// at any length; the padding is in the INQUIRY response only. vpd_unit_serial
// reads back with a prefix and is handled apart.
func (b Backstore) wwnDirFields() []struct{ key, val string } {
	return []struct{ key, val string }{
		{"vendor_id", b.VendorID},
		{"product_id", b.ProductID},
		{"revision", b.Revision},
	}
}

// constrainWriteCache returns the attributes to apply, with emulate_write_cache
// made to agree with the live backing mode, or left out and reported as unknown
// drift if the mode is.
//
// BufferedIO is fixed when the object is created, but the kernel accepts
// emulate_write_cache at any time (linux v6.6
// drivers/target/target_core_configfs.c, emulate_write_cache_store, refuses it
// only if the backend has get_write_cache, which fileio hasn't; MEASURED on
// kernel 6.6.144.1). A device open without O_DSYNC that says it has no cache
// loses writes that the initiator believes are stable. One open with O_DSYNC
// that says it has a cache is flushed for nothing.
func (a *applyCtx) constrainWriteCache(b Backstore, info string) map[string]string {
	const key = "emulate_write_cache"
	if _, managed := b.Attributes[key]; !managed || b.Type != FileIO {
		return b.Attributes
	}
	_, mode := parseInfo(info)
	if mode == "" {
		// Neither value can be shown to be true, so leave the live one alone.
		a.driftUnknown(b, key, wrapf("cannot read the backing mode out of %q", info))
		out := maps.Clone(b.Attributes)
		delete(out, key)
		return out
	}
	out := maps.Clone(b.Attributes)
	out[key] = "0"
	if mode == "Buffered-WCE" {
		out[key] = "1"
	}
	return out
}

// reconcileBackstoreMutable updates the identity strings, attributes and size of
// an enabled backstore. Once it is exported, the kernel refuses a change of the
// strings, which is an error, and of some attributes, which is drift. The size can
// grow at any time.
func (a *applyCtx) reconcileBackstoreMutable(b Backstore, id string) error {
	for _, f := range b.wwnDirFields() {
		if f.val == "" {
			continue
		}
		cur, err := a.fs.ReadAttr(append(b.objPath(), "wwn", f.key)...)
		if err != nil {
			return errf(KindConfigfs, "apply", id+" wwn/"+f.key, err)
		}
		if cur != f.val {
			if err := a.fs.WriteAttr(f.val, append(b.objPath(), "wwn", f.key)...); err != nil {
				return errf(KindKernelRejected, "apply", id+" wwn/"+f.key, err)
			}
			a.note(id + " wwn/" + f.key + "=" + f.val)
		}
	}
	// The fileio info line carries two things this function needs -- the
	// backing mode and the served size -- and is read once for both.
	var info string
	if b.Type == FileIO {
		raw, err := a.fs.ReadAttr(append(b.objPath(), "info")...)
		if err != nil {
			return errf(KindConfigfs, "apply", id+" info", err)
		}
		info = raw
	}
	attrs := a.constrainWriteCache(b, info)
	for _, k := range sortedKeys(attrs) {
		want := attrs[k]
		p := append(b.objPath(), "attrib", k)
		cur, err := a.fs.ReadAttr(p...)
		if err != nil {
			return errf(KindConfigfs, "apply", id+" attrib/"+k, err)
		}
		constrained := want != b.Attributes[k]
		if constrained {
			a.driftNote(b, k, cur, b.Attributes[k])
		}
		if cur == want {
			continue
		}
		// Before the write, so that EINVAL from it means that the attribute is
		// immutable.
		if verr := a.validateAttr(b, k, want); verr != nil {
			return errf(KindKernelRejected, "apply", id+" attrib/"+k, verr)
		}
		if err := a.fs.WriteAttr(want, p...); err != nil {
			if !a.immutableWhileExported(b, err) {
				return errf(KindKernelRejected, "apply", id+" attrib/"+k, err)
			}
			a.driftNote(b, k, cur, want)
			continue
		}
		a.note(id + " attrib/" + k + "=" + want)
		if constrained {
			a.drift[len(a.drift)-1].Live = want
		}
	}
	// Size: grow-only, live (fd_dev_size is writable even when exported).
	if b.Size > 0 && b.Type == FileIO {
		cur, _ := parseInfo(info)
		if cur < 0 {
			return errf(KindConfigfs, "apply", id+" size",
				wrapf("cannot parse size from fileio info %q", info))
		}
		// The live geometry decides what the kernel serves. The configured one
		// may be unstated, or refused because the device is exported.
		bs := int64(1)
		if b.Size != cur {
			raw, err := a.fs.ReadAttr(append(b.objPath(), "attrib", "block_size")...)
			if err == nil {
				bs, err = strconv.ParseInt(raw, 10, 64)
			}
			if err == nil && bs <= 0 {
				err = wrapf("invalid block_size %q", raw)
			}
			if err != nil {
				return errf(KindConfigfs, "apply", id+" attrib/block_size", err)
			}
		}
		switch {
		case b.Size-b.Size%bs == cur-cur%bs:
			// The kernel serves whole blocks only (linux v6.6
			// drivers/target/target_core_file.c, fd_get_blocks) but reports
			// fd_dev_size as it was given: MEASURED on kernel 6.6.144.1,
			// 1000000 bytes are reported and 999936 served. So sizes with the
			// same number of blocks are the same device.
		case b.Size < cur:
			return errf(KindIncompatible, "apply", id,
				wrapf("size %d < current %d (shrink unsupported)", b.Size, cur))
		default:
			if b.Size%bs != 0 {
				return errf(KindInvalidSpec, "apply", id,
					wrapf("size %d is not a multiple of block_size %d; the kernel "+
						"would truncate the trailing partial block", b.Size, bs))
			}
			if _, err := b.statBacking(); err != nil {
				return errf(KindInvalidSpec, "apply", id+" resize", err)
			}
			ctl := "fd_dev_name=" + b.Dev + ",fd_dev_size=" + itoa64(b.Size)
			if err := a.fs.WriteAttr(ctl, append(b.objPath(), "control")...); err != nil {
				return errf(KindKernelRejected, "apply", id+" resize", err)
			}
			a.note(id + " size=" + itoa64(b.Size))
		}
	}
	return nil
}

// blockSize is the configured logical block size, or the kernel's default if
// none is configured.
func (b Backstore) blockSize() int64 {
	if v, ok := b.Attributes["block_size"]; ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return defaultBlockSize
}

// defaultBlockSize is the kernel's default for a regular file (linux v6.6
// drivers/target/target_core_file.c, fd_configure_device).
const defaultBlockSize = 512

// statBacking checks that Dev exists and is something this backstore type can
// serve. The kernel opens a fileio path with O_CREAT, so without this a missing
// file (an unmounted data directory, say) is exported as an empty device. It
// also serves zeros past the end of a short file, so that is refused too. A
// sparse file is as long as its last byte, whatever is allocated.
func (b Backstore) statBacking() (os.FileInfo, error) {
	fi, err := os.Stat(b.Dev)
	if err != nil {
		return nil, wrapf("cannot stat backing path: %w", err)
	}
	block := fi.Mode().Type() == os.ModeDevice
	if !block && (b.Type == IBlock || !fi.Mode().IsRegular()) {
		return nil, wrapf("backing path %q cannot back a %s backstore: it is %s", b.Dev, b.Type, fi.Mode().Type())
	}
	if !block && b.Size > fi.Size() {
		return nil, wrapf("size %d is past the end of %q, which holds %d bytes", b.Size, b.Dev, fi.Size())
	}
	return fi, nil
}

// controlString builds the fileio/iblock control-attribute payload.
func (b Backstore) controlString() (string, error) {
	fi, err := b.statBacking()
	if err != nil {
		return "", err
	}
	switch b.Type {
	case FileIO:
		size := b.Size
		if size == 0 && fi.Mode().IsRegular() {
			size = fi.Size()
		}
		// The kernel would drop a partial last block (linux v6.6
		// drivers/target/target_core_file.c, fd_get_blocks). The size may be
		// that of the file, so this can't be left to Validate.
		if size > 0 {
			if bs := b.blockSize(); size%bs != 0 {
				return "", wrapf("size %d is not a multiple of block_size %d; the kernel "+
					"would truncate the trailing partial block", size, bs)
			}
			return "fd_dev_name=" + b.Dev + ",fd_dev_size=" + itoa64(size) + b.bufferedOpt(), nil
		}
		return "fd_dev_name=" + b.Dev + b.bufferedOpt(), nil
	case IBlock:
		return "udev_path=" + b.Dev, nil
	default:
		return "", wrapf("unsupported backstore type %q", b.Type)
	}
}

// bufferedOpt is the control-string fragment selecting the fileio backend's
// buffered mode. Empty means the default, which opens the backing file
// O_DSYNC so an acknowledged write is on stable storage.
func (b Backstore) bufferedOpt() string {
	if b.BufferedIO {
		return ",fd_buffered_io=1"
	}
	return ""
}

// removeBackstore deletes a backstore (object dir then its HBA dir).
func (a *applyCtx) removeBackstore(b Backstore) error {
	id := "backstore/" + string(b.Type) + "/" + b.Name
	if err := a.fs.Rmdir(b.objPath()...); err != nil {
		return errf(classifyRemove(err, KindBusy), "remove", id, err)
	}
	// Best-effort HBA removal; it may be shared or already gone.
	_ = a.fs.Rmdir(b.hbaPath()...)
	a.note("removed " + id)
	return nil
}

// discoveredBackstoreAttrs are the attributes that Discover reads back, so that
// a config made from a live tree restores the same device. One that this kernel
// or backend doesn't have is left out. Most others are read-only.
//
// emulate_tpu and emulate_tpws, which advertise UNMAP and WRITE SAME with
// unmap, can be changed while the device is exported (MEASURED on kernel
// 6.6.144.1).
var discoveredBackstoreAttrs = []string{
	"block_size", "emulate_write_cache", "emulate_tpu", "emulate_tpws",
	"force_pr_aptpl", "max_unmap_lba_count", "optimal_sectors",
}

// liveBackstores lists the core/<plugin>_<hba>/<name> objects, with only what
// their paths say. The kernel takes any spelling of the HBA's number, such as
// fileio_01 or fileio_0x1 (linux v6.6 drivers/target/target_core_configfs.c,
// target_core_call_addhbatotarget). One other than ours is an error, as the paths
// made from it here would miss the object.
func liveBackstores(fs *configfs.FS) (out []Backstore, err error) {
	hbas, err := fs.ReadDir("core")
	if err != nil && !os.IsNotExist(err) {
		return nil, errf(KindConfigfs, "discover", "core", err)
	}
	for _, hba := range hbas {
		plugin, idx, ok := splitLast(hba, '_')
		if !ok {
			continue // the default group, alua
		}
		hbaIdx, _ := atoi(idx)
		if want := (Backstore{Type: BackstoreType(plugin), HBA: hbaIdx}).dirName(); hba != want {
			return nil, errf(KindConfigfs, "discover", "core/"+hba,
				wrapf("the name of this HBA directory is not supported, want %q", want))
		}
		objs, err := fs.ReadDir("core", hba)
		if err != nil {
			return nil, errf(KindConfigfs, "discover", "core/"+hba, err)
		}
		for _, name := range objs {
			if isDir, err := fs.IsDir("core", hba, name); err != nil {
				return nil, errf(KindConfigfs, "discover", "core/"+hba+"/"+name, err)
			} else if !isDir {
				continue // hba_info, hba_mode files
			}
			out = append(out, Backstore{Type: BackstoreType(plugin), HBA: hbaIdx, Name: name})
		}
	}
	return out, nil
}

// discoverBackstores reads every storage object back.
func discoverBackstores(fs *configfs.FS) ([]Backstore, error) {
	out, err := liveBackstores(fs)
	if err != nil {
		return nil, err
	}
	for i, b := range out {
		obj := b.objPath()
		id := strings.Join(obj, "/")
		// An attribute that this kernel or backend doesn't have is left
		// out. One that can't be read is an error, because a config without
		// it would restore another device.
		dev, err := fs.ReadAttr(append(obj, "udev_path")...)
		if err != nil && !os.IsNotExist(err) {
			return nil, errf(KindConfigfs, "discover", id+" udev_path", err)
		}
		b.Dev = dev
		serial, err := fs.ReadAttr(append(obj, "wwn", "vpd_unit_serial")...)
		if err != nil && !os.IsNotExist(err) {
			return nil, errf(KindConfigfs, "discover", id+" vpd_unit_serial", err)
		}
		if err == nil {
			b.WWN = lastField(serial, ':')
		}
		optIdent := func(attr string, dst *string) error {
			v, err := fs.ReadAttr(append(obj, "wwn", attr)...)
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return errf(KindConfigfs, "discover", id+" "+attr, err)
			}
			*dst = v
			return nil
		}
		if err := optIdent("vendor_id", &b.VendorID); err != nil {
			return nil, err
		}
		if err := optIdent("product_id", &b.ProductID); err != nil {
			return nil, err
		}
		if err := optIdent("revision", &b.Revision); err != nil {
			return nil, err
		}
		info, err := fs.ReadAttr(append(obj, "info")...)
		if err != nil && !os.IsNotExist(err) {
			return nil, errf(KindConfigfs, "discover", id+" info", err)
		}
		if err == nil && b.Type == IBlock {
			if err := checkWritable(info); err != nil {
				return nil, errf(KindConfigfs, "discover", id+" info", err)
			}
		}
		if err == nil && b.Type != IBlock {
			// The kernel promises no format for this line (linux v6.6
			// drivers/target/target_core_file.c,
			// fd_show_configfs_dev_params), and it is the only place that
			// has the backing mode, which is fixed when the object is
			// created.
			sz, mode := parseInfo(info)
			if sz < 0 {
				return nil, errf(KindConfigfs, "discover", id+" info", fmt.Errorf(
					"cannot read the size out of %q", strings.TrimSpace(info)))
			}
			if sz > 0 {
				b.Size = sz
			}
			switch mode {
			case "Buffered-WCE":
				b.BufferedIO = true
			case "O_DSYNC":
				b.BufferedIO = false
			default:
				return nil, errf(KindConfigfs, "discover", id+" info", fmt.Errorf(
					"cannot read the backing mode out of %q", strings.TrimSpace(info)))
			}
		}
		for _, k := range discoveredBackstoreAttrs {
			v, err := fs.ReadAttr(append(obj, "attrib", k)...)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, errf(KindConfigfs, "discover", id+" attrib/"+k, err)
			}
			if b.Attributes == nil {
				b.Attributes = map[string]string{}
			}
			b.Attributes[k] = v
		}
		out[i] = b
	}
	return out, nil
}

// checkWritable refuses an iblock device that is read-only, going by its info line,
// the only place that says so (linux v6.6 drivers/target/target_core_iblock.c,
// iblock_show_configfs_dev_params). A Backstore can't express that, so making the
// object again, from a saved config or in a pass, would make it writable.
func checkWritable(info string) error {
	if !strings.Contains(info, "  readonly: 0\n") {
		return wrapf("a read-only iblock device is not supported: %q", strings.TrimSpace(info))
	}
	return nil
}

// VerifyDrift reports the managed attributes of cfg that differ from the live
// ones, on TPGs and on exported backstores, and changes nothing. It covers all
// of cfg, where the Drift of ApplyDelta's Report covers only what the delta
// touched.
//
// An object that doesn't exist, or a backstore that isn't exported, is not
// reported: a pass can still make it right. One that can't be read is reported
// with Err.
func (m *Manager) VerifyDrift(cfg Config) []AttrDrift {
	a := &applyCtx{fs: m.fs}
	for _, b := range cfg.Backstores {
		if exported, err := a.exported(b); err != nil {
			a.driftUnknown(b, "", fmt.Errorf("cannot determine whether the backstore is exported: %w", err))
			continue
		} else if !exported {
			continue
		}
		// The write cache is judged against the backing mode, as a reconcile
		// does: an attribute that matches the config can still be untrue.
		attrs := b.Attributes
		if _, managed := attrs["emulate_write_cache"]; managed && b.Type == FileIO {
			info, err := m.fs.ReadAttr(append(b.objPath(), "info")...)
			if err != nil {
				a.driftUnknown(b, "", err)
				continue
			}
			attrs = a.constrainWriteCache(b, info)
		}
		for _, k := range sortedKeys(attrs) {
			cur, err := m.fs.ReadAttr(append(b.objPath(), "attrib", k)...)
			if err != nil {
				a.driftUnknown(b, k, err)
			} else if want := b.Attributes[k]; cur != want || attrs[k] != want {
				a.driftNote(b, k, cur, want)
			}
		}
	}
	for _, t := range cfg.Targets {
		for _, tpg := range t.TPGs {
			// If it cannot be told whether the TPG exists, neither can its
			// attributes be read, and tpgDrift reports that.
			if ok, err := m.fs.Exists(tpgPath(t.IQN, tpg.Tag)...); ok || err != nil {
				a.tpgDrift(t.IQN, tpg, nil)
			}
		}
	}
	return a.drift
}

// validateAttr refuses a value that the kernel would refuse on this device
// whether or not it is exported. The kernel gives EINVAL both for that and for an
// attribute that is immutable while the device is exported (see
// immutableWhileExported). An attribute that it doesn't know passes. What doesn't
// depend on the device is for Config.Validate.
//
// MEASURED on Azure Linux 3.0, kernel 6.6.144.1, and as in linux v6.6
// drivers/target/target_core_configfs.c, optimal_sectors_store: optimal_sectors
// is 0 to the device's hw_max_sectors, which is 0 until it is enabled.
func (a *applyCtx) validateAttr(b Backstore, key, val string) error {
	if key != "optimal_sectors" {
		return nil
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 {
		return fmt.Errorf("optimal_sectors %q is not a non-negative integer", val)
	}
	// A bound that can't be read doesn't show the value to be wrong.
	raw, err := a.fs.ReadAttr(append(b.objPath(), "attrib", "hw_max_sectors")...)
	if err != nil {
		return nil
	}
	if limit, err := strconv.Atoi(raw); err == nil && limit > 0 && n > limit {
		return fmt.Errorf("optimal_sectors %d exceeds this device's hw_max_sectors (%d)", n, limit)
	}
	return nil
}
