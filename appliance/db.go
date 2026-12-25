package appliance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// load reads the database into c.st, and refuses one it can't run on.
func (c *Coordinator) load() (existed bool, err error) {
	data, err := os.ReadFile(c.dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	// Not into c.st, which has a version already: a file without one must be
	// refused.
	var loaded db
	if err := json.Unmarshal(data, &loaded); err != nil {
		return true, err
	}
	c.st = loaded
	if err := c.checkVersion(); err != nil {
		return true, err
	}
	if c.st.Exports == nil {
		c.st.Exports = map[string]int{}
	}
	return true, c.validateLoaded()
}

// checkVersion refuses a database of another version. An older one has a layout
// whose conversion is gone. A newer one may have fields this build doesn't
// know, which the next write would drop.
func (c *Coordinator) checkVersion() error {
	switch {
	case c.st.Version == dbVersion:
		return nil
	case c.st.Version < dbVersion:
		return fmt.Errorf("appliance: %s is a version %d database and this build reads "+
			"version %d. Conversion from the pre-name layout was removed; restore a "+
			"newer backup, or start from an empty data root",
			c.dbPath, c.st.Version, dbVersion)
	default:
		return fmt.Errorf("appliance: %s is a version %d database and this build reads "+
			"version %d. It was written by a NEWER build: running this one would rewrite "+
			"it without the fields that build added. Run the newer build, or restore a "+
			"version %d backup",
			c.dbPath, c.st.Version, dbVersion, dbVersion)
	}
}

// lostRecords is the error for a missing database beside object directories.
// Startup must not go on: it would set all of them aside.
func (c *Coordinator) lostRecords(dirs int) error {
	hint := "no backups were found beside " + c.dbPath + ", so the records must be rebuilt by hand"
	if baks, err := backupsOf(c.dbPath); err != nil {
		hint = "whether there is a backup beside it could not be determined: " + err.Error()
	} else if len(baks) > 0 {
		hint = "the most recent backup is " + baks[len(baks)-1] + " -- copy it to " + c.dbPath +
			" to recover. Objects created after that backup was taken have no record " +
			"in it; they will be set aside with their data intact, not deleted"
	}
	return fmt.Errorf("appliance: %s is missing but %d object director(ies) are present "+
		"in %s; refusing to continue rather than set aside live data. %s",
		c.dbPath, dirs, c.store.Root(), hint)
}

// validateLoaded refuses a database that breaks a rule the API enforces. A
// restored backup, an edit by hand or an older build can bring one, and it
// would fail every reconcile, or serve the wrong device.
func (c *Coordinator) validateLoaded() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("appliance: %s "+format, append([]any{c.dbPath}, a...)...)
	}
	owners := map[string]string{}
	// claim records that key belongs to by, and returns who had it already.
	claim := func(by, format string, a ...any) (prev string, taken bool) {
		key := fmt.Sprintf(format, a...)
		if prev, taken = owners[key]; !taken {
			owners[key] = by
		}
		return prev, taken
	}

	for _, o := range c.st.Objects {
		if o == nil {
			return bad("contains a null object record")
		}
		if !validUUID(o.UUID) {
			return bad("contains ill-formed object uuid %q", o.UUID)
		}
		if _, dup := claim("", "object %s", o.UUID); dup {
			return bad("contains duplicate object uuid %q", o.UUID)
		}
		if o.Kind != KindVolume && o.Kind != KindSnapshot {
			return bad("object %s has unknown kind %q", o.UUID, o.Kind)
		}
		if err := validName(o.Name); err != nil {
			return bad("object %s: %w", o.UUID, err)
		}
		if _, dup := claim("", "%s name %s", o.Kind, o.Name); dup {
			return bad("has two %ss named %q", o.Kind, o.Name)
		}
		// The WWN names the device to initiators and names its saved
		// reservation. Without one the reservation is never looked for.
		if !lowerHex(o.WWN, 16) {
			return bad("object %s has invalid wwn %q (want 16 lowercase hex digits)", o.UUID, o.WWN)
		}
		if prev, dup := claim(o.UUID, "wwn %s", o.WWN); dup {
			return bad("wwn %s is claimed by both object %s and %s", o.WWN, prev, o.UUID)
		}
		if !ValidBlockSize(o.BlockSize) {
			return bad("object %s has block_size %d (must be %d or %d)",
				o.UUID, o.BlockSize, DefaultBlockSize, MaxBlockSize)
		}
		// One that is not a whole number of blocks is served rounded down.
		if o.Capacity < int64(o.BlockSize) {
			return bad("object %s has capacity %d, less than one %d-byte block",
				o.UUID, o.Capacity, o.BlockSize)
		}
		// Source may name an object that is gone: deleting what a copy came
		// from is allowed.
	}

	for _, h := range c.st.Hosts {
		if h == nil {
			return bad("contains a null host record")
		}
		if !validUUID(h.UUID) {
			return bad("contains ill-formed host uuid %q", h.UUID)
		}
		if _, dup := claim("", "host %s", h.UUID); dup {
			return bad("contains duplicate host uuid %q", h.UUID)
		}
		if err := validName(h.Name); err != nil {
			return bad("host %s: %w", h.UUID, err)
		}
		if _, dup := claim("", "host name %s", h.Name); dup {
			return bad("has two hosts named %q", h.Name)
		}
		// A host may have no bindings: its initiator may not be known yet.
		for _, q := range h.Bindings.IQNs {
			if !lio.ValidInitiatorIQN(q) {
				return bad("host %s has invalid initiator IQN %q", h.UUID, q)
			}
			if prev, dup := claim(h.UUID, "iqn %s", q); dup {
				return bad("initiator IQN %q is claimed by both host %s and %s", q, prev, h.UUID)
			}
		}
	}

	for objUUID, idx := range c.st.Exports {
		if !validUUID(objUUID) {
			return bad("export map has ill-formed object uuid %q", objUUID)
		}
		if idx < 0 || idx > maxLUN {
			return bad("export map has out-of-range index %d for object %s", idx, objUUID)
		}
		if prev, dup := claim(objUUID, "index %d", idx); dup {
			return bad("export index %d is claimed by both object %s and %s", idx, prev, objUUID)
		}
	}

	for _, cn := range c.st.Connections {
		if cn == nil {
			return bad("contains a null connection record")
		}
		if cn.LUN < 0 || cn.LUN > maxLUN {
			return bad("connection (object %s) has out-of-range lun %d", cn.ObjectUUID, cn.LUN)
		}
		if c.object(cn.ObjectUUID) == nil {
			return bad("connection references unknown object %q", cn.ObjectUUID)
		}
		if c.host(cn.HostUUID) == nil {
			return bad("connection (object %s) references unknown host %q", cn.ObjectUUID, cn.HostUUID)
		}
		if _, dup := claim("", "connection %s %s", cn.HostUUID, cn.ObjectUUID); dup {
			return bad("has duplicate connection (host %s, object %s)", cn.HostUUID, cn.ObjectUUID)
		}
		if _, dup := claim("", "lun %s %d", cn.HostUUID, cn.LUN); dup {
			return bad("has two connections at lun %d on host %s", cn.LUN, cn.HostUUID)
		}
		// An index chosen now could differ from the one initiators have
		// already discovered, so a missing one can't be filled in.
		if _, ok := c.st.Exports[cn.ObjectUUID]; !ok {
			return bad("object %s is attached but has no export index", cn.ObjectUUID)
		}
	}
	return nil
}

// persist saves the database, keeping a backup of the one it replaces. On
// errPersistedNotDurable the new one is in place.
func (c *Coordinator) persist(ctx context.Context, op *opLog) error {
	if c.dbPath == "" {
		return errors.New("appliance: no database path configured")
	}
	data, err := json.MarshalIndent(c.st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := writeTemp(c.dbPath, append(data, '\n'))
	if err != nil {
		return err
	}
	// A backup is a convenience, so failing to make one is reported by /health
	// and doesn't refuse the change.
	backupErr := linkBackup(c.dbPath, time.Now())
	if err := os.Rename(tmp, c.dbPath); err != nil {
		return err
	}
	// Only now: renames that keep failing would push every older backup out.
	if backupErr == nil {
		backupErr = pruneBackups(c.dbPath, dbBackupsKept)
	}
	// Also for the names in it: the change may have renamed or deleted an object.
	c.publish(ctx, func(h *Health) { h.BackupErr = errText(backupErr) })
	op.noteCommit(true, false)
	c.dbSynced = false
	if err := c.confirmRecorded(ctx); err != nil {
		return err
	}
	op.noteCommit(true, true)
	return nil
}

// writeTemp writes a file beside path, for the caller to rename over it, so
// that path is never seen part written.
func writeTemp(path string, data []byte) (tmp string, err error) {
	tmp = path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	return tmp, errors.Join(err, f.Sync(), f.Close())
}

// confirmRecorded makes the last db write durable if it is not known to be. A
// repeat that finds its work already recorded calls it before reporting
// success, because the attempt that recorded it may have failed here.
// Caller must hold c.mu.
func (c *Coordinator) confirmRecorded(ctx context.Context) error {
	if c.dbSynced {
		return nil
	}
	if err := syncDir(filepath.Dir(c.dbPath)); err != nil {
		c.logNotDurable(ctx, err)
		return fmt.Errorf("%w: %v", errPersistedNotDurable, err)
	}
	c.dbSynced = true
	return nil
}

// errPersistedNotDurable says that the database was replaced but the directory
// was not synced. The new one is what a restart reads, and only a power failure
// can lose it, so the change must not be rolled back.
var errPersistedNotDurable = errors.New("appliance: db written but not proven durable")

// syncDir fsyncs a directory so a preceding rename is durable.
func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// snapshotState returns a copy of the database that no change to c.st reaches,
// records included.
func (c *Coordinator) snapshotState() db {
	out := c.st
	out.Exports = make(map[string]int, len(c.st.Exports))
	maps.Copy(out.Exports, c.st.Exports)
	out.Objects = make([]*Object, len(c.st.Objects))
	for i, o := range c.st.Objects {
		cp := *o
		out.Objects[i] = &cp
	}
	out.Hosts = make([]*Host, len(c.st.Hosts))
	for i, h := range c.st.Hosts {
		cp := copyHost(*h)
		out.Hosts[i] = &cp
	}
	out.Connections = make([]*Connection, len(c.st.Connections))
	for i, cn := range c.st.Connections {
		cp := *cn
		out.Connections[i] = &cp
	}
	out.Portals = slices.Clone(c.st.Portals)
	out.Detached = maps.Clone(c.st.Detached)
	return out
}

// healIfDegraded reconciles again when the last reconcile failed, so that
// whoever is about to do something irreversible, such as deleting a backing
// file, knows that the kernel matches the database. A detach may have been
// recorded and not applied, which leaves a live LUN on that file. Every change
// that depends on kernel state calls it. Caller must hold c.mu.
func (c *Coordinator) healIfDegraded(ctx context.Context, op *opLog) error {
	if c.lastReconcileErr == nil {
		return nil
	}
	if _, err := c.reconcile(ctx, op); err != nil {
		return statusErr(http.StatusServiceUnavailable, "appliance degraded: previous reconcile failed (%v); "+
			"retry once the kernel LIO state is reachable", err)
	}
	return nil
}

// settle is what a repeat with nothing left to record must do before it
// reports success: the first attempt may have failed after recording the
// change. Caller must hold c.mu.
func (c *Coordinator) settle(ctx context.Context, op *opLog) error {
	if err := c.healIfDegraded(ctx, op); err != nil {
		return err
	}
	return c.confirmRecorded(ctx)
}

// persistOnly changes the database and saves it, or leaves both as they were.
// On errPersistedNotDurable the change is on disk, so it stays in memory too.
//
// By itself it is for a change that can't affect the kernel, such as creating
// or naming an object nothing is connected to. That must not wait for a
// reconcile, or be refused because something unrelated is degraded.
// Caller must hold c.mu.
func (c *Coordinator) persistOnly(ctx context.Context, op *opLog, mutate func() error) error {
	backup := c.snapshotState()
	err := mutate()
	if err == nil {
		err = c.persist(ctx, op)
	}
	if err != nil && !errors.Is(err, errPersistedNotDurable) {
		c.st = backup
	}
	return err
}

// commit changes the database, saves it and reconciles the kernel with it. A
// change that would make an invalid configuration is not saved: the next start
// would refuse to run on it. A change that was saved stays, whatever the
// reconcile does: the database is what the kernel is brought to.
// Caller must hold c.mu.
func (c *Coordinator) commit(ctx context.Context, op *opLog, mutate func() error) error {
	start := time.Now()
	// First, because a change worked out against a kernel that doesn't match
	// could, for example, reuse an export index that is still in use.
	if err := c.healIfDegraded(ctx, op); err != nil {
		return err
	}
	was := c.st.attached()
	var changed time.Time
	saveErr := c.persistOnly(ctx, op, func() error {
		if err := mutate(); err != nil {
			return err
		}
		if err := c.desiredLIO().Validate(); err != nil {
			return err
		}
		c.noteDetached(ctx, was)
		changed = time.Now()
		return nil
	})
	if saveErr != nil && !errors.Is(saveErr, errPersistedNotDurable) {
		return saveErr
	}
	saved := time.Now()
	_, err := c.reconcile(ctx, op)

	// The lock is held for all of this, so it is what other changes wait for.
	if total := time.Since(start); total > slowCommit {
		applog.Notice(ctx, c.logger(), eventCommitSlow, "slow commit",
			"persist_ms", saved.Sub(changed).Milliseconds(),
			"reconcile_ms", time.Since(saved).Milliseconds(),
			"other_ms", changed.Sub(start).Milliseconds(),
			"total_ms", total.Milliseconds())
	}
	return cmp.Or(saveErr, err)
}
