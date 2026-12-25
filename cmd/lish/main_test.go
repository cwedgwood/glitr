package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/hostlock"
	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
	_ "github.com/cwedgwood/glitr/lio/configfs/configfstest"
)

// runLish runs one command against the fake configfs tree at root, with stdin
// as its standard input.
func runLish(t *testing.T, root, stdin string, args ...string) error {
	t.Helper()
	t.Setenv("GLITR_LOCK", filepath.Join(t.TempDir(), "lock"))
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(stdin), 0o644); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer func(old *os.File) { os.Stdin = old }(os.Stdin)
	os.Stdin = in
	return run(lio.New(configfs.New(root)), args)
}

// TestMisreadInputRemovesNothing: apply removes every export its input does not
// name and clear removes them all, so neither may guess at what it was given.
func TestMisreadInputRemovesNothing(t *testing.T) {
	root := t.TempDir()
	tpg := filepath.Join(root, "iscsi", "iqn.2026-01.dev.glitr:t", "tpgt_1")
	portal := filepath.Join(tpg, "np", "10.0.0.1:3260")
	for _, dir := range []string{portal, filepath.Join(tpg, "lun"), filepath.Join(tpg, "acls")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tpg, "enable"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"validate", "apply"} {
		for _, in := range []string{`null`, `{"backstore": []}`, `{} {}`} {
			if err := runLish(t, root, in, verb); err == nil || !strings.HasPrefix(err.Error(), "stdin: ") {
				t.Errorf("%s did not refuse %s as input: %v", verb, in, err)
			}
		}
	}
	for _, args := range [][]string{{"clear", "/iscsi"}, {"/iscsi", "clear"}} {
		if err := runLish(t, root, "", args...); err == nil || !strings.HasPrefix(err.Error(), "clear removes") {
			t.Errorf("%v did not refuse: %v", args, err)
		}
	}
	for _, verb := range []string{"validate", "apply", "discover"} {
		if err := runLish(t, root, "{}", verb, "file"); err == nil || !strings.Contains(err.Error(), "doesn't take") {
			t.Errorf("%s ignored a file name: %v", verb, err)
		}
	}
	if _, err := os.Stat(portal); err != nil {
		t.Errorf("a refused command changed the live tree: %v", err)
	}
	if err := runLish(t, root, `{}`, "validate"); err != nil {
		t.Errorf("validate refused {}: %v", err)
	}
}

// TestRestoreBringsBackReservations: the kernel saves reservations but never
// reloads them, so a restore that skipped them would let a fenced initiator
// write again.
func TestRestoreBringsBackReservations(t *testing.T) {
	const wwn = "0123456789abcdef"
	const target, host = "iqn.2026-01.example:t", "iqn.2026-01.example:i"
	// stage lays out what the kernel gives an export when it is made.
	stage := func(t *testing.T, dbRoot string) (root, saved string) {
		root = t.TempDir()
		for name, val := range map[string]string{
			"dbroot": dbRoot,
			"core/fileio_0/vol/pr/res_pr_registered_i_pts":                      "SPC-3 PR Registrations:\niSCSI Node: " + host + " Key: 0x000000000000aaaa PRgen: 0x00000000\n",
			"core/fileio_0/vol/pr/res_holder":                                   "No SPC-3 Reservation holder\n",
			"core/fileio_0/vol/pr/res_pr_generation":                            "0x00000001\n",
			"core/fileio_0/vol/wwn/vpd_unit_serial":                             "",
			"iscsi/" + target + "/tpgt_1/enable":                                "0",
			"iscsi/" + target + "/tpgt_1/acls/" + host + "/lun_0/write_protect": "0",
			"iscsi/" + target + "/tpgt_1/lun/lun_0/alua_tg_pt_gp":               "",
			"iscsi/" + target + "/tpgt_1/np/keep":                               "",
			"iscsi/" + target + "/tpgt_1/attrib/authentication":                 "0",
			"iscsi/" + target + "/tpgt_1/attrib/prod_mode_write_protect":        "0",
		} {
			p := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(val), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		dir := t.TempDir()
		dev := filepath.Join(dir, "x.img")
		if err := os.WriteFile(dev, make([]byte, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
		saved = filepath.Join(dir, "lio-config.json")
		body := `{"backstores":[{"type":"fileio","hba":0,"name":"vol","dev":"` + dev + `","size":4096,"wwn":"` + wwn + `"}],
			"targets":[{"iqn":"` + target + `","tpgs":[{"tag":1,"luns":[{"index":0,"backstore":"vol"}],
			"acls":[{"initiator_iqn":"` + host + `","mapped_luns":[{"index":0,"tpg_lun":0}]}]}]}]}`
		if err := os.WriteFile(saved, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return root, saved
	}
	mapped := filepath.Join("iscsi", target, "tpgt_1/acls", host, "lun_0")
	for name, holder := range map[string]bool{"restored": false, "reservation is not in force": true} {
		t.Run(name, func(t *testing.T) {
			state := "res_holder=0\n"
			if holder { // the tree doesn't show it
				state = "res_holder=1\nres_type=05\nres_scope=00\n"
			}
			rec := "PR_REG_START: 0\ninitiator_fabric=iSCSI\ninitiator_node=" + host + "\nsa_res_key=43690\n" + state +
				"res_all_tg_pt=0\nmapped_lun=0\ntarget_fabric=iSCSI\ntarget_node=" + target +
				"\ntpgt=1\nport_rtpi=1\ntarget_lun=0\nPR_REG_END: 0\n\x00"
			dbRoot := t.TempDir()
			if err := os.Mkdir(filepath.Join(dbRoot, "pr"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lio.APTPLPath(dbRoot, wwn), []byte(rec), 0o600); err != nil {
				t.Fatal(err)
			}
			root, saved := stage(t, dbRoot)
			if err := runLish(t, root, "", "restore", saved); (err != nil) != holder ||
				(holder && !strings.Contains(err.Error(), "held back")) {
				t.Errorf("restore: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(root, "core/fileio_0/vol/pr/res_aptpl_metadata"))
			if !holder && (err != nil || !strings.Contains(string(got), "sa_res_key=43690")) {
				t.Errorf("the saved registration was not loaded: %q, %v", got, err)
			}
			links, err := filepath.Glob(filepath.Join(root, mapped, "*", "alua_tg_pt_gp"))
			if err != nil || (len(links) == 0) != holder {
				t.Errorf("mapped to %q, %v", links, err)
			}
		})
	}

	// The second is what an unmounted disk leaves behind.
	for name, dbRoot := range map[string]string{"dbroot is unusable": "not-absolute", "directory is missing": t.TempDir()} {
		t.Run(name, func(t *testing.T) {
			root, saved := stage(t, dbRoot)
			body, err := os.ReadFile(saved)
			if err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"restore", saved}, {"/", "restore", saved}, {"apply"}} {
				if err := runLish(t, root, string(body), args...); err == nil || !strings.Contains(err.Error(), dbRoot) {
					t.Errorf("%v without knowing what was reserved: %v", args, err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "core/fileio_0/vol/enable")); !os.IsNotExist(err) {
				t.Errorf("the backstore was enabled anyway: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dbRoot, "pr")); !os.IsNotExist(err) {
				t.Errorf("the directory was created, so the next restore would not notice: %v", err)
			}
		})
	}
}

// TestUnappliedSettingFailsTheCommand: scripts and the boot unit see only the
// exit status.
func TestUnappliedSettingFailsTheCommand(t *testing.T) {
	root := t.TempDir()
	vol := filepath.Join(root, "core", "fileio_0", "vol")
	if err := os.MkdirAll(filepath.Join(vol, "attrib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(vol, "wwn"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{
		"enable":                     "1",
		"udev_path":                  "/x.img",
		"info":                       "TCM FILEIO ID: 0  File: /x.img  Size: 4096  Mode: O_DSYNC",
		"attrib/emulate_write_cache": "0",
		"wwn/vpd_unit_serial":        "T10 VPD Unit Serial Number: 0123456789abcdef",
	} {
		if err := os.WriteFile(filepath.Join(vol, name), []byte(val), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dbRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(dbRoot, "pr"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dbroot"), []byte(dbRoot), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `{"backstores":[{"type":"fileio","hba":0,"name":"vol","dev":"/x.img","size":4096,"wwn":"0123456789abcdef",` +
		`"attributes":{"emulate_write_cache":"1"}}]}`
	saved := filepath.Join(t.TempDir(), "lio-config.json")
	if err := os.WriteFile(saved, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"apply"}, {"restore", saved}, {"/", "restore", saved}} {
		if err := runLish(t, root, body, args...); err == nil || !strings.Contains(err.Error(), "not as requested") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// TestCreateStoresAnAbsolutePath: a relative one would name another file, or
// none, once the saved configuration is restored at boot.
func TestCreateStoresAnAbsolutePath(t *testing.T) {
	root, dbRoot := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "dbroot"), []byte(dbRoot), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(root, "core"), filepath.Join(dbRoot, "pr")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(t.TempDir())
	if err := os.WriteFile("my vol.img", make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	dev, err := filepath.Abs("my vol.img")
	if err != nil {
		t.Fatal(err)
	}
	// The create fails later on, since a plain directory lacks the attributes
	// configfs would provide, but by then it has said which file to open.
	err = runLish(t, root, "", "/backstores/fileio", "create", "vol", "my vol.img", "4096")
	control, rerr := os.ReadFile(filepath.Join(root, "core", "fileio_0", "vol", "control"))
	if rerr != nil || !strings.Contains(string(control), "fd_dev_name="+dev+",") {
		t.Errorf("control = %q, %v (create: %v); want %s", control, rerr, err, dev)
	}
}

// TestArgumentsAreNotSplit: a path with a space in it must not reach another file.
func TestArgumentsAreNotSplit(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"core", "iscsi"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"save"}, {"/", "save"}} {
		dir := t.TempDir()
		if err := runLish(t, root, "", append(args, filepath.Join(dir, "my config"))...); err != nil {
			t.Errorf("%v: %v", args, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "my config")); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// TestMutatingVerbsTakeTheLock: applianced holds the lock for as long as it
// runs, and nothing else keeps lish from changing the tree under it.
func TestMutatingVerbsTakeTheLock(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"core", "iscsi"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "lock")
	t.Setenv("GLITR_LOCK", path)
	lock := hostlock.New(path)
	if ok, err := lock.TryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	defer lock.Unlock()
	m := lio.New(configfs.New(root))
	for _, args := range [][]string{
		{"clear"}, {"apply"}, {"restore"}, {"/", "clear"}, {"/", "restore"},
		{"/iscsi", "create", "iqn.2026-01.example:t"},
	} {
		if err := run(m, args); err == nil || !strings.Contains(err.Error(), "another LIO writer holds") {
			t.Errorf("%v ran without the lock: %v", args, err)
		}
	}
	if err := run(m, []string{"tree"}); err != nil {
		t.Errorf("a read needs no lock: %v", err)
	}
}
