package appliance

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"time"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/storage"
)

// The block sizes the appliance will present to an initiator. The kernel also
// accepts 1024 and 2048 (linux v6.6
// drivers/target/target_core_configfs.c:1125-1129); they are not offered,
// because they are not tested here and an object can't change its block size
// once exported.
//
// MaxBlockSize only happens to equal the storage layer's size granularity: one
// is what the initiator is told, the other what the filesystem can share.
const (
	DefaultBlockSize = 512
	MaxBlockSize     = 4096
)

// ValidBlockSize reports whether n is a block size the appliance will present.
func ValidBlockSize(n int) bool { return n == DefaultBlockSize || n == MaxBlockSize }

// MinVolumeSize is the smallest object the appliance will create. It is policy:
// a smaller one costs the same records, LUN and reconcile work as a useful one.
// It is a whole number of any granularity a store is likely to report.
const MinVolumeSize = 1 << 20

// checkSize requires at least [MinVolumeSize] and a whole number of the store's
// granularity.
func (c *Coordinator) checkSize(size int64) error {
	if size < MinVolumeSize {
		return statusErrCode(http.StatusBadRequest, CodeInvalidInput,
			"size %d is below the %d-byte minimum", size, MinVolumeSize)
	}
	if err := storage.CheckGranularity(size, c.store.SizeGranularity()); err != nil {
		// The kernel serves whole blocks only, so the tail of any other size
		// would be missing without a word.
		return statusErrCode(http.StatusBadRequest, CodeInvalidInput, "%s", err)
	}
	return nil
}

// CreateRequest is a request to create a volume or a snapshot.
type CreateRequest struct {
	Name string
	// Size in bytes. Zero with a Source means the source's size.
	Size int64
	// BlockSize is fixed for the life of the object. Zero means the default.
	// Ignored with a Source: the filesystem in a copy was written for the
	// source's block size and can't be read at another.
	BlockSize int
	// Source is the object to copy, by name or uuid, within SourceKind.
	Source     string
	SourceKind Kind
}

// Create makes a volume or a snapshot, a snapshot being a copy of its source.
//
// Repeating a create is safe: a name already taken by an object that matches
// the request returns that object, with created false. Its capacity is what it
// is now, which need not be the size requested, because it may have been
// resized since. See [Coordinator.matchExisting].
func (c *Coordinator) Create(ctx context.Context, kind Kind, req CreateRequest) (o Object, created bool, err error) {
	ev := c.beginOp(ctx, objectEvent(kind, "create"), "resource_name", req.Name)
	if req.Source != "" {
		ev.set("source_name", req.Source, "source_kind", string(req.SourceKind))
	}
	defer func() { ev.set("created", created).finish(err) }()

	// The next start refuses a record of any other kind.
	if kind != KindVolume && kind != KindSnapshot {
		return Object{}, false, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
			"unknown kind %q", kind)
	}
	if err := checkName(req.Name); err != nil {
		return Object{}, false, err
	}
	switch {
	case req.Source != "":
		req.BlockSize = 0
	case req.BlockSize == 0:
		req.BlockSize = DefaultBlockSize
	case !ValidBlockSize(req.BlockSize):
		return Object{}, false, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
			"block_size must be %d or %d", DefaultBlockSize, MaxBlockSize)
	}

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return Object{}, false, err
	}
	defer c.mu.Unlock()

	// Held from the duplicate check to the commit, so two callers can't both
	// take one name.
	if existing := c.objectByName(kind, req.Name); existing != nil {
		o, err := c.matchExisting(existing, req)
		if err == nil {
			err = c.confirmRecorded(ctx)
		}
		if err == nil {
			ev.set("resource_id", o.UUID, "wwn", o.WWN, "size_bytes", o.Capacity,
				"block_size", o.BlockSize)
		}
		return o, false, err
	}
	if err := checkNewName(req.Name); err != nil {
		return Object{}, false, err
	}

	var source *Object
	if req.Source != "" {
		if source, err = c.resolveObject(req.SourceKind, req.Source); err != nil {
			return Object{}, false, err
		}
		if err := c.checkReady(ctx, source); err != nil {
			return Object{}, false, err
		}
		// A copy inherits geometry and, unless grown, size.
		req.BlockSize = source.BlockSize
		if req.Size == 0 {
			req.Size = source.Capacity
		}
		if req.Size < source.Capacity {
			return Object{}, false, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
				"size %d is smaller than %s %q (%d); a copy cannot shrink",
				req.Size, source.Kind, source.Name, source.Capacity)
		}
	}

	if err := c.checkSize(req.Size); err != nil {
		return Object{}, false, err
	}

	uuid, wwn := newIdentity()

	// Bytes first, record second. A crash between them leaves a directory that
	// startup sets aside; the other order would leave a record of an object
	// that has no bytes.
	if source != nil {
		if err := c.store.Clone(source.UUID, uuid); err != nil {
			return Object{}, false, err
		}
		if req.Size > source.Capacity {
			if err := c.store.Resize(uuid, req.Size); err != nil {
				_ = c.store.Delete(uuid)
				return Object{}, false, err
			}
		}
	} else if err := c.store.Create(uuid, req.Size); err != nil {
		return Object{}, false, err
	}

	obj := &Object{
		UUID: uuid, Name: req.Name, Kind: kind, WWN: wwn,
		Capacity: req.Size, BlockSize: req.BlockSize,
		Created: time.Now().UTC(), State: stateReady,
	}
	if source != nil {
		obj.Source = source.UUID
		ev.set("source_id", source.UUID)
	}
	ev.set("resource_id", obj.UUID, "wwn", obj.WWN, "size_bytes", obj.Capacity,
		"block_size", obj.BlockSize)
	// No reconcile: an object with no connection is not in the kernel.
	if err := c.persistOnly(ctx, ev, func() error {
		c.st.Objects = append(c.st.Objects, obj)
		return nil
	}); err != nil {
		if dropBytes(err) {
			_ = c.store.Delete(uuid)
			return Object{}, false, err
		}
		return *obj, true, err
	}
	return *obj, true, nil
}

// dropBytes reports whether a failed save left the new bytes without a record.
// After errPersistedNotDurable the record is on disk and in memory, and
// deleting the bytes would leave it naming an object that does not exist.
func dropBytes(err error) bool { return !errors.Is(err, errPersistedNotDurable) }

// matchExisting returns the existing object if the request describes it, and a
// conflict if it describes something else.
//
// Capacity is not compared: a caller that grew an object and then repeated its
// create would be refused. The source is compared, since it never changes, and
// may be given as the recorded UUID, so that a source since deleted does not
// break the repeat. Caller must hold c.mu.
func (c *Coordinator) matchExisting(existing *Object, req CreateRequest) (Object, error) {
	if req.BlockSize != 0 && existing.BlockSize != req.BlockSize {
		return Object{}, statusErrCode(http.StatusConflict, CodeConfigurationMismatch,
			"%s %q already exists with block_size %d, not %d",
			existing.Kind, existing.Name, existing.BlockSize, req.BlockSize)
	}
	if req.Source == "" && existing.Source != "" {
		return Object{}, statusErrCode(http.StatusConflict, CodeConfigurationMismatch,
			"%s %q already exists and was made from %s, but the request names no source",
			existing.Kind, existing.Name, existing.Source)
	}
	if req.Source != "" {
		src, err := c.resolveObject(req.SourceKind, req.Source)
		switch {
		case isNotFound(err) && req.Source == existing.Source && c.object(req.Source) == nil:
			// The recorded UUID, of a source since deleted. A source that does
			// exist is not of the requested kind.
		case isNotFound(err):
			// A name can be reused, so one that resolves to nothing now does
			// not say what the source was.
			return Object{}, statusErrCode(http.StatusConflict, CodeConfigurationMismatch,
				"%s %q already exists and was made from %s; no %s answers to %q now, "+
					"so it cannot be matched -- repeat the create with that uuid and its "+
					"kind as the source, or use a different name",
				existing.Kind, existing.Name, existing.Source, req.SourceKind, req.Source)
		case err != nil:
			return Object{}, err
		case existing.Source != src.UUID:
			return Object{}, statusErrCode(http.StatusConflict, CodeConfigurationMismatch,
				"%s %q already exists and was not made from %q",
				existing.Kind, existing.Name, req.Source)
		}
	}
	return *existing, nil
}

// Object states. The last two are what was found wrong with the backing file:
// it is gone, or shorter than the record says.
const (
	stateReady     = "ready"
	stateMissing   = "missing"
	stateTruncated = "truncated"
)

// List returns every object of a kind.
func (c *Coordinator) List(kind Kind) []Object {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []Object{}
	for _, o := range c.st.Objects {
		if o.Kind == kind {
			out = append(out, *o)
		}
	}
	return out
}

// Get returns one object by name, or by uuid.
func (c *Coordinator) Get(kind Kind, ref string) (Object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.resolveObject(kind, ref)
	if err != nil {
		return Object{}, err
	}
	return *o, nil
}

// Rename changes an object's name. It is safe while the object is in use: an
// initiator identifies the device by its WWN, which does not change.
func (c *Coordinator) Rename(ctx context.Context, kind Kind, ref, newName string) (obj Object, err error) {
	ev := c.beginOp(ctx, objectEvent(kind, "rename"), "new_name", newName, "ref", ref)
	defer func() { ev.finish(err) }()

	if err := checkName(newName); err != nil {
		return Object{}, err
	}
	ctx, err = c.lockFor(ctx)
	if err != nil {
		return Object{}, err
	}
	defer c.mu.Unlock()

	o, err := c.resolveObject(kind, ref)
	if err != nil {
		return Object{}, err
	}
	ev.set("resource_id", o.UUID, "old_name", o.Name)
	if o.Name == newName {
		if err := c.confirmRecorded(ctx); err != nil {
			return Object{}, err
		}
		return *o, nil
	}
	if c.objectByName(kind, newName) != nil {
		return Object{}, nameTaken(string(kind), newName)
	}
	if err := checkNewName(newName); err != nil {
		return Object{}, err
	}
	if err := c.persistOnly(ctx, ev, func() error {
		o.Name = newName
		return nil
	}); err != nil {
		return Object{}, err
	}
	return *o, nil
}

// Delete removes an object and its bytes. Refused while it is connected.
func (c *Coordinator) Delete(ctx context.Context, kind Kind, ref string) (err error) {
	ev := c.beginOp(ctx, objectEvent(kind, "delete"), "ref", ref)
	defer func() { ev.finish(err) }()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return err
	}
	defer c.mu.Unlock()

	o, err := c.resolveObject(kind, ref)
	if err != nil {
		return err
	}
	ev.set("resource_name", o.Name, "resource_id", o.UUID, "wwn", o.WWN)
	if len(c.connectionsOf(o.UUID)) > 0 {
		return statusErrCode(http.StatusConflict, CodeResourceConnected,
			"%s %q is connected; disconnect it first", o.Kind, o.Name)
	}
	// After a failed reconcile the kernel may still serve an object that is
	// recorded as unconnected. Never unlink storage it has open.
	if err := c.healIfDegraded(ctx, ev); err != nil {
		return err
	}
	uuid, wwn := o.UUID, o.WWN

	// Record first, bytes second. A crash between them leaves bytes without a
	// record, which startup sets aside; the other order would leave a record of
	// an object that has no bytes.
	if err := c.persistOnly(ctx, ev, func() error {
		c.st.Objects = slices.DeleteFunc(c.st.Objects, func(o *Object) bool { return o.UUID == uuid })
		delete(c.st.Exports, uuid)
		delete(c.st.Detached, uuid)
		return nil
	}); err != nil {
		return err
	}
	// The object is gone, so a record left behind is never loaded: its WWN does
	// not come back. OrphanPRState lists it.
	if _, err := c.discardSavedPR(wwn); err != nil {
		applog.Warn(ctx, c.logger(), eventPRDiscardFailed,
			"could not remove saved SCSI-3 PR state (harmless leftover; `applianced inspect` will list it)",
			"path", lio.APTPLPath(c.cfg.DBRoot, wwn), "error", err.Error())
	}
	c.endHold(ctx, uuid, "deleted")
	delete(c.holds, uuid)
	c.publish(ctx, nil)
	return c.store.Delete(uuid)
}

// Resize grows an object. Reports whether initiators must rescan to see it.
func (c *Coordinator) Resize(ctx context.Context, kind Kind, ref string, newSize int64) (rescanRequired bool, err error) {
	ev := c.beginOp(ctx, objectEvent(kind, "resize"), "ref", ref, "size_bytes", newSize)
	defer func() { ev.set("rescan_required", rescanRequired).finish(err) }()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return false, err
	}
	defer c.mu.Unlock()

	o, err := c.resolveObject(kind, ref)
	if err != nil {
		return false, err
	}
	ev.set("resource_name", o.Name, "resource_id", o.UUID, "wwn", o.WWN,
		"previous_size_bytes", o.Capacity)
	// Growing a truncated file would hide that it had lost data.
	if err := c.checkReady(ctx, o); err != nil {
		return false, err
	}
	if newSize == o.Capacity {
		if err := c.settle(ctx, ev); err != nil {
			return false, err
		}
		return len(c.connectionsOf(o.UUID)) > 0, nil
	}
	if newSize < o.Capacity {
		return false, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
			"shrink unsupported (%d < %d)", newSize, o.Capacity)
	}
	// A grow obeys the same rules as a create; the kernel floors the block
	// count either way.
	if err := c.checkSize(newSize); err != nil {
		return false, err
	}
	if err := c.healIfDegraded(ctx, ev); err != nil {
		return false, err
	}
	uuid := o.UUID
	was, err := c.store.Size(uuid)
	if err != nil {
		return false, err
	}
	err = c.store.Resize(uuid, newSize)
	// The file can be longer even if this or the save then fails.
	now, serr := c.store.Size(uuid)
	ev.changed = serr != nil || now != was
	if err != nil {
		return false, err
	}
	exported := len(c.connectionsOf(uuid)) > 0
	err = c.commit(ctx, ev, func() error {
		c.object(uuid).Capacity = newSize
		return nil
	})
	if err != nil && c.object(uuid).Capacity != newSize {
		return false, err
	}
	if err != nil && exported {
		err = fmt.Errorf("%w; the new size is recorded, so once this is resolved every "+
			"connected initiator must rescan to see it", err)
	}
	return exported, err
}

// adoptStorage compares the records with the directories on disk. A directory
// with no record is set aside, never deleted: a restored database is older than
// the disk, so it may be somebody's data. A record with no directory is kept
// and marked, because it is the only evidence that the object existed.
//
// Directories without any database are refused: the records have been lost, and
// setting every object aside would make that harder to put right. Caller must
// hold c.mu.
func (c *Coordinator) adoptStorage(dbExisted bool) error {
	dirs, err := c.store.ObjectDirs()
	if err != nil {
		return err
	}
	if !dbExisted && len(dirs) > 0 {
		return c.lostRecords(len(dirs))
	}
	known := map[string]bool{}
	for _, o := range c.st.Objects {
		known[o.UUID] = true
	}
	for _, d := range dirs {
		if known[d] {
			continue
		}
		q, err := c.store.Quarantine(d)
		if err != nil {
			return err
		}
		applog.Warn(context.Background(), c.logger(), eventStorageQuarantined,
			"object directory has no record; set aside with its data intact",
			"directory", d, "quarantined_as", q)
	}
	for _, o := range c.st.Objects {
		// The recorded state is the last start's finding, and the file may
		// have been put back since.
		o.State, err = c.examineBacking(o)
		if err != nil {
			return err
		}
	}
	return nil
}

// examineBacking reports the state of an object's backing file, and logs one
// that is missing or has lost data.
func (c *Coordinator) examineBacking(o *Object) (state string, err error) {
	size, err := c.store.Size(o.UUID)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		applog.Warn(context.Background(), c.logger(), eventStorageMissing,
			"object has a record but no backing file",
			"resource_kind", string(o.Kind), "resource_name", o.Name,
			"resource_id", o.UUID, "state", stateMissing)
		return stateMissing, nil
	case err != nil:
		// Unreadable is not missing, and exporting without it would
		// withdraw a device its initiators may be using.
		return "", fmt.Errorf("appliance: cannot examine %s %q: %w", o.Kind, o.Name, err)
	case size < o.servedSize():
		// The kernel would present the recorded size and answer reads
		// past the end of the file with zeros and a good status (linux
		// v6.6 drivers/target/target_core_file.c:348). Growing the file
		// back would do the same. A longer file is an interrupted grow.
		applog.Warn(context.Background(), c.logger(), eventStorageTruncated,
			"backing file is shorter than the recorded size, so data is missing from it. "+
				"Restore the file and restart",
			"resource_kind", string(o.Kind), "resource_name", o.Name,
			"resource_id", o.UUID, "state", stateTruncated,
			"size_bytes", o.Capacity, "file_bytes", size)
		return stateTruncated, nil
	}
	return stateReady, nil
}

// checkReady refuses to build on an object whose backing file has lost data.
// It looks again, because the file may have been damaged since startup.
// Caller must hold c.mu.
func (c *Coordinator) checkReady(ctx context.Context, o *Object) error {
	state := o.State
	if state == stateReady {
		var err error
		if state, err = c.examineBacking(o); err != nil {
			return err
		}
	}
	if state == stateReady {
		return nil
	}
	// An exported object keeps its state: changing it would withdraw a live
	// device at the next reconcile, and startup decides that.
	if len(c.connectionsOf(o.UUID)) == 0 {
		o.State = state
		c.publish(ctx, nil)
	}
	return statusErrCode(http.StatusConflict, CodeUnsupportedState,
		"%s %q is %s", o.Kind, o.Name, state)
}
