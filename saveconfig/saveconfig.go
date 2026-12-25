// Package saveconfig persists and restores the full LIO configuration as
// JSON.
//
// The LIO tree lives in kernel memory and is gone after a reboot, so anything
// that should survive one has to be written down and replayed. This is
// deliberately separate from glitr/lio, which owns no persistence and no
// opinion about where state belongs.
package saveconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/cwedgwood/glitr/lio"
)

// DefaultPath is the canonical saved-configuration location.
const DefaultPath = "/etc/glitr/lio-config.json"

// Save discovers the live LIO state and writes it to path as indented
// JSON. The write is atomic (unique temp file + rename) and creates the
// parent directory if needed. A unique temp name (not a fixed "<path>.tmp")
// is used because Save is a read-only verb that takes no host lock, so two
// concurrent Saves must not race on a shared temp file.
//
// Taking no lock also means a Save during a reconcile, or after one that was
// interrupted, can see a tree that is only half built. One that Load would
// refuse is an error and leaves the previous file alone. One that is merely
// incomplete, or whose mappings are still read-only because lio has not finished
// restoring a reservation, cannot be told apart.
func Save(m *lio.Manager, path string) error {
	cfg, err := m.Discover()
	if err != nil {
		return err
	}
	if err := check(cfg); err != nil {
		return fmt.Errorf("saveconfig: the live configuration could not be restored, so it was not saved: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := mkdirSynced(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".lio-config-*.tmp") // mode 0600, unique name
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename below has moved it
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil { // durable: flush file contents before rename
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir) // durable: flush the rename
}

// mkdirSynced is os.MkdirAll that also makes the way to dir survive a crash,
// without which a synced file in it can still be lost. It syncs what was there
// already too: whoever made it may not have got that far.
func mkdirSynced(dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	for d := dir; d != filepath.Dir(d); d = filepath.Dir(d) {
		if err := syncDir(filepath.Dir(d)); err != nil {
			return err
		}
	}
	return nil
}

// syncDir fsyncs a directory so a preceding rename is durable across a crash.
func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Load reads and validates a saved Config from path, as Read does.
func Load(path string) (lio.Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return lio.Config{}, err
	}
	defer f.Close()
	cfg, err := Read(f)
	if err != nil {
		return lio.Config{}, fmt.Errorf("saveconfig: %s: %w", path, err)
	}
	return cfg, nil
}

// Read decodes and validates one Config from r.
//
// It is strict because the result feeds lio.Manager.Sync, which prunes every
// live object the config does not name, and an empty config is valid. So
// input that only decodes to an empty config by being ignored -- null, a
// misspelled or foreign key, content after the object -- is an error. An
// explicit {} is not.
func Read(r io.Reader) (lio.Config, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return lio.Config{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg *lio.Config // a pointer, so that null is distinguishable from {}
	if err := dec.Decode(&cfg); err != nil {
		return lio.Config{}, err
	}
	if cfg == nil {
		return lio.Config{}, errors.New("null is not a configuration; {} is the empty one")
	}
	if _, err := dec.Token(); err != io.EOF {
		return lio.Config{}, errors.New("trailing content after the configuration object")
	}
	if _, err := checkAmbiguous(json.NewDecoder(bytes.NewReader(data)), ""); err != nil {
		return lio.Config{}, err
	}
	if err := check(*cfg); err != nil {
		return lio.Config{}, err
	}
	return *cfg, nil
}

// check refuses a config that lio wouldn't take, or that a file can't hold.
func check(cfg lio.Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("%w%s", err, advice(cfg))
	}
	for _, b := range cfg.Backstores {
		// A relative path is another file in another working directory.
		if !filepath.IsAbs(b.Dev) {
			return fmt.Errorf("backstore %q: %q is not an absolute path", b.Name, b.Dev)
		}
	}
	// encoding/json puts U+FFFD in place of what isn't valid Unicode, both ways, and
	// a path with that in it is another file. One that really has it is refused too.
	data, err := json.Marshal(cfg)
	if err == nil && (bytes.Contains(data, []byte(`\ufffd`)) || bytes.ContainsRune(data, utf8.RuneError)) {
		err = errors.New("a name in it has U+FFFD, which stands for what a JSON file can't hold: use names in valid UTF-8 without it")
	}
	return err
}

// advice says how to correct what files saved by older versions may contain and
// Validate refuses, or is "".
func advice(cfg lio.Config) string {
	for _, b := range cfg.Backstores {
		if b.WWN == "" {
			return fmt.Sprintf(". Backstore %q was saved without a serial. Add the one it had as \"wwn\": "+
				"saved reservations and initiators go by it, and with another one a reservation is not "+
				"found. If the backstore is live, wwn/vpd_unit_serial in configfs shows it. Only if it never had "+
				"one, and no reservation on it is still wanted (the kernel saves those of all such backstores in "+
				"pr/aptpl_), add 16 lowercase hex digits that no other device has; if it is live, it has to be "+
				"unexported before it can take them", b.Name)
		}
		for _, k := range []string{"emulate_write_cache", "force_pr_aptpl"} {
			if v, ok := b.Attributes[k]; ok && v != "0" && v != "1" {
				return fmt.Sprintf(". In backstore %q, write 1 for y, yes, on or true, and 0 for n, no, off or false", b.Name)
			}
		}
	}
	return ""
}

// collections are the lio.Config fields that hold a list or a map.
var collections = []string{"backstores", "targets", "tpgs", "portals", "luns", "acls", "mapped_luns", "attributes"}

// checkAmbiguous reads one JSON value, found under key, and refuses what
// encoding/json accepts but the writer cannot have meant. A null reads as zero
// unless it stands for an empty list or map. A mapping without its two numbers is a
// writable mapping of LUN 0. Of a repeated key the last value wins. null reports
// whether the value itself was null.
func checkAmbiguous(dec *json.Decoder, key string) (null bool, err error) {
	t, err := dec.Token()
	if err != nil {
		return false, err
	}
	switch t {
	case json.Delim('['):
		for dec.More() {
			null, err := checkAmbiguous(dec, key)
			if err != nil {
				return false, err
			}
			if null {
				return false, errors.New("null in a list")
			}
		}
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return false, err
			}
			// Field names match without regard to case, by Unicode folding.
			field := strings.ToLower(strings.ToUpper(t.(string)))
			if seen[field] {
				return false, fmt.Errorf("key %q appears twice in one object", t)
			}
			seen[field] = true
			null, err := checkAmbiguous(dec, field)
			if err != nil {
				return false, err
			}
			if null && (key == "attributes" || !slices.Contains(collections, field)) {
				return false, fmt.Errorf("null for %q", t)
			}
		}
		if key == "mapped_luns" && !(seen["index"] && seen["tpg_lun"]) {
			return false, errors.New("a mapped LUN needs both index and tpg_lun")
		}
	default:
		return t == nil, nil
	}
	_, err = dec.Token() // the closing bracket
	return false, err
}

// Restore reconciles the kernel to the saved configuration at path — it
// applies everything in the file and prunes any live LIO object not in
// the file. A missing file is an error: nothing was restored.
func Restore(m *lio.Manager, path string) (lio.Report, error) {
	cfg, err := Load(path)
	if err != nil {
		return lio.Report{}, err
	}
	return m.Sync(cfg)
}
