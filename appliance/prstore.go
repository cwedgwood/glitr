package appliance

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// prStoreMarker is the file in db_root/pr that identifies the directory.
const prStoreMarker = "glitr_store_id"

const (
	eventPRStoreUnmarked       = "pr.store_unmarked"
	eventPRStoreNotSynchronous = "pr.store_not_synchronous"
)

// readPRStore returns the identifier in the saved reservation directory, or ""
// if it has none.
func (c *Coordinator) readPRStore() (string, error) {
	b, err := os.ReadFile(filepath.Join(c.cfg.DBRoot, "pr", prStoreMarker))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// checkPRStore confirms that the saved reservation directory is there, and is
// the recorded one if one is recorded.
func (c *Coordinator) checkPRStore() error {
	if c.cfg.DBRoot == "" {
		return nil
	}
	if c.st.PRStore == "" {
		_, err := os.Stat(filepath.Join(c.cfg.DBRoot, "pr"))
		return err
	}
	found, err := c.readPRStore()
	if err != nil {
		return err
	}
	if found != c.st.PRStore {
		return fmt.Errorf("%s is not the directory this appliance's SCSI-3 reservations are "+
			"saved in: its %s holds %q, not %q", filepath.Join(c.cfg.DBRoot, "pr"),
			prStoreMarker, found, c.st.PRStore)
	}
	return nil
}

// adoptPRStore makes sure the saved reservation directory is the one this
// appliance has been using, or starts using the one that is there, and prepares
// it. It makes the directory only for a database that has no objects and records
// none: an empty one in place of a lost one would read as "nothing was reserved".
func (c *Coordinator) adoptPRStore() error {
	ctx, recorded := context.Background(), c.st.PRStore != ""
	if c.cfg.DBRoot == "" {
		if recorded {
			return fmt.Errorf("appliance: %s records where SCSI-3 reservations are saved, but no "+
				"target db_root is configured. Refusing to start: volumes would be served without "+
				"the reservations that fence them", c.dbPath)
		}
		return nil
	}
	switch {
	case recorded:
		if err := c.checkPRStore(); err != nil {
			return fmt.Errorf("appliance: %w. Refusing to start: volumes would be served without "+
				"the reservations that fence them. Mount or restore that directory. If it is "+
				"gone for good and nothing relies on those reservations, make it and clear the "+
				"pr_store field in %s", err, c.dbPath)
		}
	case len(c.st.Objects) > 0:
		if err := c.checkPRStore(); err != nil {
			return fmt.Errorf("appliance: the directory SCSI-3 reservations are saved in can't be "+
				"found: %w. Refusing to start: volumes would be served without the reservations "+
				"that fence them. Mount what holds it, or make it if nothing relies on those "+
				"reservations", err)
		}
	}
	switch err := lio.PrepareSavedDir(c.cfg.DBRoot); {
	case errors.Is(err, lio.ErrNotSynchronous):
		applog.Warn(ctx, c.logger(), eventPRStoreNotSynchronous,
			"a crash can undo a change to a SCSI-3 reservation that an initiator was told is done",
			"db_root", c.cfg.DBRoot, "error", err.Error())
	case err != nil:
		return fmt.Errorf("appliance: the kernel cannot save SCSI-3 reservations: %w", err)
	}
	if recorded {
		return nil
	}
	// Nothing is known to be missing, so failing to record this must not stop
	// an appliance that started before it was recorded.
	id, err := c.markPRStore()
	if err == nil {
		c.st.PRStore = id
		err = c.persist(ctx, nil)
	}
	if err != nil {
		applog.Warn(ctx, c.logger(), eventPRStoreUnmarked,
			"cannot record which directory SCSI-3 reservations are saved in, so losing it "+
				"would not be noticed", "db_root", c.cfg.DBRoot, "error", err.Error())
	}
	return nil
}

// markPRStore returns the directory's identifier, giving it one if it has
// none. It is durable on return: a record of one that a power cut then lost
// would refuse every later start.
func (c *Coordinator) markPRStore() (string, error) {
	dir := filepath.Join(c.cfg.DBRoot, "pr")
	id, err := c.readPRStore()
	if err != nil {
		return "", err
	}
	if id == "" {
		id = newUUID()
		path := filepath.Join(dir, prStoreMarker)
		tmp, err := writeTemp(path, []byte(id+"\n"))
		if err != nil {
			return "", err
		}
		if err := os.Rename(tmp, path); err != nil {
			return "", err
		}
	}
	return id, errors.Join(syncDir(dir), syncDir(c.cfg.DBRoot))
}

// logOrphanPRState reports saved reservations that belong to no volume. Caller
// must hold c.mu.
func (c *Coordinator) logOrphanPRState() {
	if c.cfg.DBRoot == "" {
		return
	}
	var live []string
	for _, o := range c.st.Objects {
		live = append(live, o.WWN)
	}
	orphans, err := OrphanPRState(c.cfg.DBRoot, live)
	if err != nil {
		applog.Warn(context.Background(), c.logger(), eventPROrphanCheckFailed,
			"cannot check for orphaned SCSI-3 PR state", "error", err.Error())
		return
	}
	if len(orphans) == 0 {
		return
	}
	applog.Notice(context.Background(), c.logger(), eventPROrphans,
		"saved SCSI-3 PR reservation files belong to no existing volume. "+
			"They are inert (only read back for a backstore with the same WWN) and are NOT "+
			"removed automatically, because a volume can be absent temporarily (a partially "+
			"restored db, a backstore not yet replayed) and reaping would destroy live "+
			"fencing state. Run `applianced inspect` for the list, and remove them if the "+
			"volumes are really gone.",
		"orphan_count", len(orphans), "db_root", c.cfg.DBRoot)
}

// OrphanPRState returns the saved reservation files under dbRoot that belong to
// none of liveWWNs, sorted by name.
//
// Deleting a volume removes its file, but one can be left by a removal that
// failed, or by a database that was replaced. They are reported and never
// removed. Such a file does nothing unless its WWN is used again, and its
// volume may only be absent for now, for example while a backup is being
// restored. Then the file is what fences it.
func OrphanPRState(dbRoot string, liveWWNs []string) ([]string, error) {
	if dbRoot == "" {
		return nil, nil
	}
	dir := filepath.Join(dbRoot, "pr")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	live := make(map[string]bool, len(liveWWNs))
	for _, w := range liveWWNs {
		live[w] = true
	}
	var orphans []string
	for _, e := range entries {
		wwn, ok := strings.CutPrefix(e.Name(), "aptpl_")
		if !ok || live[wwn] {
			continue
		}
		orphans = append(orphans, filepath.Join(dir, e.Name()))
	}
	return orphans, nil
}
