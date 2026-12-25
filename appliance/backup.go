package appliance

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// dbBackupsKept is how many backups of the database are kept.
const dbBackupsKept = 10

const backupStamp = "20060102T150405.000000000Z"

// linkBackup hard-links path to a timestamped sibling, for the caller to then
// replace path by a rename: the link keeps the old bytes. It does nothing if
// there is no file yet. Backups are not synced, as they are a convenience and
// the database itself is.
func linkBackup(path string, now time.Time) error {
	name := path + ".bak." + now.UTC().Format(backupStamp)
	// Renames that keep failing leave one generation in place. More links to it
	// would push out the older ones.
	if have, err := backupsOf(path); err == nil && len(have) > 0 {
		newest, berr := os.Stat(have[len(have)-1])
		cur, cerr := os.Stat(path)
		if berr == nil && cerr == nil && os.SameFile(newest, cur) {
			return nil
		}
	}
	err := os.Link(path, name)
	if os.IsNotExist(err) || os.IsExist(err) {
		return nil // the first write, or one from the same instant
	}
	return err
}

// backupsOf lists the backups of path, oldest first.
//
// Only names carrying a timestamp linkBackup could have written. A copy an
// operator made as path.bak.before-upgrade is not ours to remove, and would
// sort after every timestamp and pass for the newest.
func backupsOf(path string) ([]string, error) {
	dir, base := filepath.Split(path)
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var backups []string
	for _, e := range entries { // sorted by name, so by time: it is fixed-width
		stamp, ok := strings.CutPrefix(e.Name(), base+".bak.")
		if !ok || e.IsDir() {
			continue
		}
		// Parse alone also takes a comma for the point.
		if at, err := time.Parse(backupStamp, stamp); err == nil && at.Format(backupStamp) == stamp {
			backups = append(backups, dir+e.Name())
		}
	}
	return backups, nil
}

// pruneBackups keeps the newest keep backups of path and removes the rest.
func pruneBackups(path string, keep int) error {
	backups, err := backupsOf(path)
	if err != nil {
		return err
	}
	for _, b := range backups[:max(0, len(backups)-keep)] {
		if err := os.Remove(b); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
