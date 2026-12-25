package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRun: output that setup reads must not be translated, and a failure must
// show all that the tool said.
func TestRun(t *testing.T) {
	t.Setenv("LC_ALL", "fr_FR.UTF-8")
	t.Setenv("LANGUAGE", "fr")
	t.Setenv("GLITR_SETUP_PROBE", "kept")
	out, err := run("sh", "-c", `echo "$LC_ALL|$LANGUAGE|$GLITR_SETUP_PROBE"; echo noise >&2`)
	if err != nil || out != "C||kept\n" {
		t.Errorf("got %q, %v", out, err)
	}
	_, err = run("sh", "-c", "echo one; echo two >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "exit status 3: one\ntwo") {
		t.Errorf("got %v", err)
	}
}

// fakeSystemctl puts a systemctl on PATH that runs script.
func fakeSystemctl(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// TestSetupRefusesAConflict: starting applianced stops a running unit, which
// clears its exports. One that starts at boot competes with applianced then;
// targetcli's are masked for that.
func TestSetupRefusesAConflict(t *testing.T) {
	const lish, target = "lish.service", "target.service"
	for _, tc := range []struct {
		unit, script string
		refuse       string
	}{
		{lish, "echo ActiveState=inactive; echo UnitFileState=", ""}, // not installed
		{lish, "echo ActiveState=failed; echo UnitFileState=disabled", ""},
		{lish, "echo ActiveState=inactive; echo UnitFileState=enabled", "disable lish.service"},
		{lish, "echo ActiveState=inactive; echo UnitFileState=enabled-runtime", "disable lish.service"},
		{lish, "echo ActiveState=active; echo UnitFileState=disabled", "disable --now lish.service"},
		{target, "echo ActiveState=inactive; echo UnitFileState=enabled", ""},
		{target, "echo ActiveState=active; echo UnitFileState=enabled", "disable --now target.service"},
		{target, "echo ActiveState=activating; echo UnitFileState=enabled", "disable --now target.service"},
		{target, "echo ActiveState=deactivating; echo UnitFileState=enabled", "disable --now target.service"},
		{"rtslib-fb-targetctl.service", "echo ActiveState=active", "disable --now rtslib-fb-targetctl.service"},
		{target, "exit 1", "cannot tell"},
		{target, "echo ActiveState=inactive; exit 1", "cannot tell"},
		{target, "true", "cannot tell"},
	} {
		fakeSystemctl(t, "case \"$3\" in\n"+tc.unit+") "+tc.script+";;\n*) echo ActiveState=inactive;;\nesac\n")
		err := refuseConflicts()
		if (err != nil) != (tc.refuse != "") || err != nil && !strings.Contains(err.Error(), tc.refuse) {
			t.Errorf("%s, %s: %v, want %q", tc.unit, tc.script, err, tc.refuse)
		}
	}
}

// TestSetupLooksAgainAfterMasking: masking doesn't stop a unit that started since
// the first look.
func TestSetupLooksAgainAfterMasking(t *testing.T) {
	log := filepath.Join(t.TempDir(), "masked")
	fakeSystemctl(t, "case \"$1\" in\nmask) echo \"$*\" >'"+log+"';;\n"+
		"*) if [ -e '"+log+"' ]; then echo ActiveState=active; else echo ActiveState=inactive; fi;;\nesac\n")
	if err := refuseConflicts(); err != nil {
		t.Errorf("nothing active yet: %v", err)
	}
	if err := maskTargetcli(); err == nil {
		t.Error("went on with a unit that started before it was masked")
	}
	if masked, err := os.ReadFile(log); err != nil || string(masked) != "mask target.service rtslib-fb-targetctl.service\n" {
		t.Errorf("ran %q, %v; lish.service is the operator's", masked, err)
	}
}
