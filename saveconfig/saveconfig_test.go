package saveconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
)

// TestSaveLoadRoundTrip saves the (empty) discovered config and reads it
// back. It exercises the atomic write + rename and Load/Validate plumbing
// without needing a real kernel (Manager rooted at an empty tmpdir).
func TestSaveLoadRoundTrip(t *testing.T) {
	m := lio.New(configfs.New(t.TempDir()))
	path := filepath.Join(t.TempDir(), "sub", "lio-config.json") // parent must be created
	if err := Save(m, path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	// No stray temp files left in the directory.
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 || entries[0].Name() != "lio-config.json" {
		t.Fatalf("unexpected dir contents (leftover temp?): %v", names(entries))
	}
}

// TestSaveKeepsAGoodFile: a save that catches a volume half created must not
// replace a usable file with one Load refuses.
func TestSaveKeepsAGoodFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "lio-config.json")
	m := lio.New(configfs.New(root))
	if err := Save(m, path); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	vol := filepath.Join(root, "core", "fileio_0", "vol")
	if err := os.MkdirAll(filepath.Join(vol, "wwn"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{"udev_path": "", "info": "TCM FILEIO ID: 0  File:   Size: 4096  Mode: O_DSYNC", "wwn/vpd_unit_serial": "0123456789abcdef"} {
		if err := os.WriteFile(filepath.Join(vol, name), []byte(val), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Discover(); err != nil {
		t.Fatalf("the half-made volume must be discoverable for this to test Save: %v", err)
	}
	for _, dev := range []string{"", "v.img", "/v\xff"} {
		if err := os.WriteFile(filepath.Join(vol, "udev_path"), []byte(dev), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Save(m, path); err == nil {
			t.Errorf("path %q: saved a configuration Load would refuse", dev)
		}
		if now, err := os.ReadFile(path); err != nil || string(now) != string(good) {
			t.Errorf("path %q: the good file was replaced: %q, %v", dev, now, err)
		}
	}
}

// TestConcurrentSaveNoCorruption runs many Saves at once to the same path.
// Save is a read-only verb (no host lock), so a shared temp name would let
// them corrupt each other's file; the unique-temp fix must keep the result
// a single valid config.
func TestConcurrentSaveNoCorruption(t *testing.T) {
	m := lio.New(configfs.New(t.TempDir()))
	dir := t.TempDir()
	path := filepath.Join(dir, "lio-config.json")

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := Save(m, path); err != nil {
				t.Errorf("concurrent Save: %v", err)
			}
		})
	}
	wg.Wait()

	if _, err := Load(path); err != nil {
		t.Fatalf("config corrupted by concurrent saves: %v", err)
	}
	// Only the final config file should remain — no leftover temp files.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "lio-config.json" {
		t.Fatalf("leftover temp files after concurrent saves: %v", names(entries))
	}
}

// TestRestoreMissingFileIsAnError: success would claim exports that are not
// there.
func TestRestoreMissingFileIsAnError(t *testing.T) {
	m := lio.New(configfs.New(t.TempDir()))
	if _, err := Restore(m, filepath.Join(t.TempDir(), "does-not-exist.json")); !os.IsNotExist(err) {
		t.Fatalf("Restore of a missing file: %v", err)
	}
}

func names(es []os.DirEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// TestLoadRefusesAForeignOrDamagedFile pins strict decoding.
//
// Restore feeds Load straight into Sync, which prunes every live object the
// config does not name. json.Unmarshal ignores unknown fields, so a file whose
// "backstores" key was misspelled -- or one from a different schema entirely --
// decoded to an EMPTY config, an empty config is deliberately valid, and the
// restore then tore down the whole live tree instead of refusing a file it did
// not understand.
func TestLoadRefusesAForeignOrDamagedFile(t *testing.T) {
	const oneMapping = `{"backstores": [{"type": "fileio", "hba": 0, "name": "v", "dev": "/v", "size": 4096, "wwn": "0123456789abcdef"}],
			"targets": [{"iqn": "iqn.2026-01.example:t", "tpgs": [{"tag": 1, "enable": true,
			"luns": [{"index": 0, "backstore": "v"}],
			"acls": [{"initiator_iqn": "iqn.2026-01.example:i", "mapped_luns": [%s]}]}]}]}`
	const oneVolume = `{"backstores": [{"type": "fileio", "hba": 0, "name": "v", "dev": "%s", "size": 4096, "wwn": "0123456789abcdef"%s}]}`
	for name, body := range map[string]string{
		"misspelled key":                    `{"backstore": [], "targets": []}`,
		"foreign schema":                    `{"apiVersion": "v1", "kind": "ConfigMap"}`,
		"trailing content":                  `{"backstores": [], "targets": []} {"backstores": []}`,
		"truncated object":                  `{"backstores": [`,
		"not an object":                     `[]`,
		"null":                              `null`,
		"repeated key":                      `{"targets": [{"iqn": "iqn.2026-01.example:t"}], "targets": []}`,
		"repeated, folded":                  `{"targets": [{"iqn": "iqn.2026-01.example:t"}], "targetſ": []}`,
		"null mapping":                      fmt.Sprintf(oneMapping, `null`),
		"null mapping fields":               fmt.Sprintf(oneMapping, `{"index": null, "tpg_lun": null}`),
		"mapping of nothing":                fmt.Sprintf(oneMapping, `{}`),
		"mapping, no index":                 fmt.Sprintf(oneMapping, `{"tpg_lun": 0}`),
		"mapping, no tpg_lun":               fmt.Sprintf(oneMapping, `{"index": 0}`),
		"relative path":                     fmt.Sprintf(oneVolume, `v.img`, ``),
		"not UTF-8":                         fmt.Sprintf(oneVolume, "/v\xff", ``),
		"half a surrogate":                  fmt.Sprintf(oneVolume, `/v\ud800`, ``),
		"null attribute, named like a list": fmt.Sprintf(oneVolume, `/v`, `, "attributes": {"targets": null}`),
		"null attribute":                    `{"backstores": [{"type": "fileio", "hba": 0, "name": "v", "dev": "/v", "size": 4096, "wwn": "0123456789abcdef", "attributes": {"emulate_tpu": null}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Read(strings.NewReader(body)); err == nil {
				t.Errorf("accepted %s: a restore would then prune the live tree", name)
			}
		})
	}

	// "Export nothing" is a legitimate thing to save, and null is how some
	// writers spell an empty list or map.
	for name, body := range map[string]string{
		"a real empty config is accepted": `{"backstores":[],"targets":null}`,
		"null collections are accepted": `{"backstores": [{"type": "fileio", "hba": 0, "name": "v", "dev": "/v", "size": 4096, "wwn": "0123456789abcdef", "attributes": null}],
			"targets": [{"iqn": "iqn.2026-01.example:t", "tpgs": null}, {"iqn": "iqn.2026-01.example:u", "tpgs": [{"tag": 1,
			"portals": null, "luns": null, "acls": null}, {"tag": 2, "acls": [{"initiator_iqn": "iqn.2026-01.example:i", "mapped_luns": null}]}]}]}`,
		"the mapping the null ones spoil": fmt.Sprintf(oneMapping, `{"index": 0, "tpg_lun": 0}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Read(strings.NewReader(body)); err != nil {
				t.Errorf("a valid config was refused: %v", err)
			}
		})
	}
}

// TestLoadSaysHowToCorrectAnOldFile: older versions saved what lio now refuses,
// and the file has to be edited by hand.
func TestLoadSaysHowToCorrectAnOldFile(t *testing.T) {
	const vol = `{"backstores": [{"type": "fileio", "hba": 0, "name": "v", "dev": "/v", "size": 4096%s}]}`
	for name, tc := range map[string]struct{ fields, want string }{
		"no serial":   {``, "Add the one it had as \"wwn\""},
		"not a digit": {`, "wwn": "0123456789abcdef", "attributes": {"emulate_write_cache": "y"}`, "write 1 for y"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Read(strings.NewReader(fmt.Sprintf(vol, tc.fields)))
			if err == nil || !strings.Contains(err.Error(), tc.want) || lio.KindOf(err) != lio.KindInvalidSpec {
				t.Errorf("got %v, want it to say %q", err, tc.want)
			}
		})
	}
}
