package lio

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// Manager is the entry point for declarative LIO management. It is
// stateless: every call reads/writes configfs directly.
type Manager struct {
	fs *configfs.FS

	// saved is what SetSavedReservations installed, or nil.
	saved func(Backstore) (SavedReservations, error)
}

// New returns a Manager backed by the given configfs FS. Pass
// configfs.Default() for the standard kernel mount point.
func New(fs *configfs.FS) *Manager { return &Manager{fs: fs} }

// SetSavedReservations installs a callback giving the SCSI-3 persistent
// reservations saved for a backstore, as ReadSavedReservations reads them.
// Without one, none are restored or checked.
//
// The kernel saves them but loads them only when told to, until the backstore is
// exported (linux v6.6 drivers/target/target_core_configfs.c,
// target_pr_res_aptpl_metadata_store), and what is loaded can't be read back.
// So they are loaded only onto a backstore that a pass creates, are not part of
// Config, and Discover can't report them. The callback is also asked about a
// backstore that is live, to check that what was saved is in force.
//
// An error keeps a backstore from being created, and is only reported for one
// that is already served.
//
// Only registrations whose mapping is in the desired config are loaded, so the
// config given to Apply must be complete: a mapping left out and added later
// does not get its registration back. The kernel puts a loaded registration in
// force when its mapping is made, which is also when that initiator can reach
// the device. So the mapping of a saved reservation's holder is made first,
// read-only, and no other until the reservation is seen to be in force. A
// backstore where it is not is held: see Report.Held.
func (m *Manager) SetSavedReservations(fn func(Backstore) (SavedReservations, error)) { m.saved = fn }

// Report describes what an Apply pass changed.
type Report struct {
	Changes []string

	// Drift lists the managed attributes whose live value isn't the desired
	// one. For a backstore, the kernel fixes some of them while it is exported.
	// For a TPG, this kernel lacks the attribute, or accepted the write without
	// applying it. The rest of the pass goes on.
	//
	// It is not in Changes because it needs a decision: the initiator sees
	// something other than what the config says, such as another block size,
	// and only unexporting the device lets it change. It lasts as long as the
	// live object does, so not across a reboot. MEASURED on Azure Linux 3.0,
	// kernel 6.6.144.1: a volume exported with optimal_sectors=16384 kept it
	// until the host was restarted, and then had the desired 0.
	Drift []AttrDrift

	// Held lists the desired backstores this pass did not serve, because a
	// saved SCSI-3 reservation could not be shown to be back in force. Unless
	// the pass failed, the rest of the config was applied. A backstore that was
	// already served when the pass started is never held, unless the pass that
	// created it did not finish.
	Held []HeldBackstore

	// APTPLUnbound is what VerifyAPTPL found after the pass. It is nil if the
	// pass failed, and always after ApplyDelta, which says nothing.
	APTPLUnbound []string

	// Timings records how long each phase took. It is zero for Apply and
	// Remove, and ApplyDelta fills only Apply and Prune.
	Timings SyncTimings
}

// SyncTimings breaks a Sync down by phase.
type SyncTimings struct {
	Apply    time.Duration // create/update every object in the desired config
	Discover time.Duration // read the entire live tree back
	Prune    time.Duration // remove live objects absent from desired
	Verify   time.Duration // check restored SCSI-3 PR registrations bound
}

// Total is the sum of the phases.
func (t SyncTimings) Total() time.Duration { return t.Apply + t.Discover + t.Prune + t.Verify }

// String renders the breakdown for logs.
func (t SyncTimings) String() string {
	return fmt.Sprintf("apply=%s discover=%s prune=%s verify=%s total=%s",
		t.Apply.Round(time.Millisecond), t.Discover.Round(time.Millisecond),
		t.Prune.Round(time.Millisecond), t.Verify.Round(time.Millisecond),
		t.Total().Round(time.Millisecond))
}

// Changed reports whether Apply made any modification.
func (r Report) Changed() bool { return len(r.Changes) > 0 }

// Apply reconciles the live configfs state with the desired Config.
// Objects are created/updated in dependency order:
//
//	backstore → target → TPG → portal → LUN → ACL(+mapped LUN)
//
// The operation is idempotent: reapplying an already-satisfied Config
// makes no changes.
func (m *Manager) Apply(cfg Config) (Report, error) {
	if err := cfg.Validate(); err != nil {
		return Report{}, err
	}
	a := m.newApplyCtx(cfg)
	if err := a.removeUnfinished(); err != nil {
		return Report{Changes: a.changes}, err
	}
	if err := m.checkSerials(cfg); err != nil {
		return Report{Changes: a.changes}, err
	}
	if err := a.ensureBackstores(cfg.Backstores); err != nil {
		return Report{Changes: a.changes, Drift: a.drift, Held: a.held}, err
	}
	if err := a.ensureTargets(cfg.Targets); err != nil {
		return Report{Changes: a.changes, Drift: a.drift, Held: a.held}, err
	}
	// Restored PR registrations activate when their ACL mapped LUN is
	// created, so this can only be checked once the targets exist.
	return Report{Changes: a.changes, Drift: a.drift, Held: a.held, APTPLUnbound: m.VerifyAPTPL(a.desired)}, nil
}

// Remove deletes the objects described by cfg in reverse dependency
// order. It is best-effort per object but stops on the first hard error.
func (m *Manager) Remove(cfg Config) (Report, error) {
	a := &applyCtx{fs: m.fs}
	var tpgs []tpgRef
	for _, t := range cfg.Targets {
		names, err := m.fs.ReadDir(targetPath(t.IQN)...)
		if err != nil && !os.IsNotExist(err) {
			return Report{}, errf(KindConfigfs, "remove", "target/"+t.IQN, err)
		}
		for _, name := range names {
			if tag, ok := parseTPGT(name); ok {
				tpgs = append(tpgs, tpgRef{t.IQN, tag})
			}
		}
	}
	if err := a.closeWrites(RemoveSet{}, tpgs); err != nil {
		return Report{Changes: a.changes}, err
	}
	for _, t := range cfg.Targets {
		if err := a.removeTarget(t.IQN); err != nil {
			return Report{Changes: a.changes, Drift: a.drift}, err
		}
	}
	for _, b := range cfg.Backstores {
		if err := a.removeBackstore(b); err != nil {
			return Report{Changes: a.changes, Drift: a.drift}, err
		}
	}
	return Report{Changes: a.changes, Drift: a.drift}, nil
}

// Discover reads the live configuration back from configfs.
//
// It fails with ErrNoLIOTree if the LIO tree itself is missing, because
// configfs isn't mounted or target_core_mod isn't loaded. Everything below it
// would then look absent, and an empty Config, saved over a real one, would
// lose it. A tree that is there and empty gives an empty Config.
func (m *Manager) Discover() (Config, error) {
	if ok, err := m.fs.IsDir(); err != nil {
		return Config{}, errf(KindConfigfs, "discover", m.fs.Root, err)
	} else if !ok {
		return Config{}, errf(KindConfigfs, "discover", m.fs.Root, ErrNoLIOTree)
	}
	bs, err := discoverBackstores(m.fs)
	if err != nil {
		return Config{}, err
	}
	ts, err := discoverTargets(m.fs)
	if err != nil {
		return Config{}, err
	}
	return Config{Backstores: bs, Targets: ts}, nil
}

// --- discovery path parsing helpers ----------------------------------

// parseTPGT and parseLUN parse a directory name. A negative index, which the
// kernel never makes, is not taken for one: Validate would refuse the
// discovered config.
func parseTPGT(name string) (int, bool) {
	if !strings.HasPrefix(name, "tpgt_") {
		return 0, false
	}
	n, ok := atoi(strings.TrimPrefix(name, "tpgt_"))
	return n, ok && n >= 0
}

func parseLUN(name string) (int, bool) {
	if !strings.HasPrefix(name, "lun_") {
		return 0, false
	}
	n, ok := atoi(strings.TrimPrefix(name, "lun_"))
	return n, ok && n >= 0
}

// backstoreNameFromPath extracts the object name from a resolved
// symlink target like ".../core/fileio_0/test0".
func backstoreNameFromPath(p string) string {
	return lastPathSegment(p)
}

func lastPathSegment(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// DBRoot returns the kernel's target database directory, from configfs dbroot.
// The kernel saves SCSI-3 persistent reservations there as pr/aptpl_<serial>,
// and never reads them back: see ReadSavedReservations.
//
// The kernel doesn't create pr; see PrepareSavedDir. Without it a change is
// still made in memory, but only REGISTER fails, with NOT READY: RESERVE,
// RELEASE, CLEAR and PREEMPT answer GOOD (linux v6.6
// drivers/target/target_core_pr.c, callers of
// core_scsi3_update_and_write_aptpl). Nor does the kernel sync the file or
// notice a short write, so GOOD alone doesn't mean that a reservation is on
// disk.
func (m *Manager) DBRoot() (string, error) {
	v, err := m.fs.ReadAttr("dbroot")
	if err != nil {
		return "", errf(KindConfigfs, "read", "dbroot", err)
	}
	// A relative path would be taken from the working directory, where nothing
	// would be found to restore.
	if !strings.HasPrefix(v, "/") {
		return "", errf(KindKernelRejected, "read", "dbroot",
			wrapf("kernel reported a non-absolute db_root %q", v))
	}
	return v, nil
}
