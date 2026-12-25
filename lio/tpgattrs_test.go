package lio

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// kernelTPGAttrs is what the kernel has in tpgt_N/attrib/ of a new TPG, listed
// on Azure Linux 3.0, kernel 6.6.144.1-1.azl3. All thirteen are mode 0644, and
// accepted another value with the TPG disabled and enabled. It is kept apart
// from the list in the code so that the two can be compared.
var kernelTPGAttrs = []string{
	"authentication", "cache_dynamic_acls", "default_cmdsn_depth", "default_erl",
	"demo_mode_discovery", "demo_mode_write_protect", "fabric_prot_type",
	"generate_node_acls", "login_keys_workaround", "login_timeout",
	"prod_mode_write_protect", "t10_pi", "tpg_enabled_sendtargets",
}

// TestTPGAttributesSurviveARoundTrip: what Discover returns, applied to an
// empty tree, must give the same attributes. One that Discover left out would
// be lost when the config is restored.
func TestTPGAttributesSurviveARoundTrip(t *testing.T) {
	const iqn = "iqn.2026-01.example:t"
	root := t.TempDir()
	fs := configfs.New(root)

	// Every attribute the kernel has gets a value.
	base := filepath.Join(root, "iscsi", iqn, "tpgt_1")
	for _, d := range []string{"attrib", "np", "lun", "acls", "param"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "enable"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// From the measured list, as the code's own list can't show what it lacks.
	want := map[string]string{}
	for i, k := range kernelTPGAttrs {
		v := itoa(i + 1) // distinct per key, so a mix-up is visible
		want[k] = v
		if err := os.WriteFile(filepath.Join(base, "attrib", k), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := New(fs).Discover()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Targets) != 1 || len(cfg.Targets[0].TPGs) != 1 {
		t.Fatalf("expected one target with one TPG, got %+v", cfg.Targets)
	}
	got := cfg.Targets[0].TPGs[0].Attributes
	for k, v := range want {
		if got[k] != v {
			t.Errorf("attribute %q was not discovered (got %q, want %q) -- it would be "+
				"written to the kernel and then lost at the next reboot, with nothing "+
				"reporting it", k, got[k], v)
		}
	}

	// Applied to a second, empty tree, so that a value never written can't be
	// taken for one that was kept.
	dstRoot := t.TempDir()
	dstBase := filepath.Join(dstRoot, "iscsi", iqn, "tpgt_1")
	for _, d := range []string{"attrib", "np", "lun", "acls", "param"} {
		if err := os.MkdirAll(filepath.Join(dstBase, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dstBase, "enable"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Each starts at a value the config doesn't ask for, so one that Apply
	// skips shows.
	for _, k := range kernelTPGAttrs {
		if err := os.WriteFile(filepath.Join(dstBase, "attrib", k), []byte("999\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := New(configfs.New(dstRoot)).Apply(cfg); err != nil {
		t.Fatalf("applying the discovered config must succeed: %v", err)
	}

	back, err := New(configfs.New(dstRoot)).Discover()
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Targets) != 1 || len(back.Targets[0].TPGs) != 1 {
		t.Fatalf("expected one target with one TPG after apply, got %+v", back.Targets)
	}
	applied := back.Targets[0].TPGs[0].Attributes
	for k, v := range want {
		if applied[k] != v {
			t.Errorf("attribute %q did not survive the round trip (got %q, want %q) -- "+
				"discovery reads it but restore does not put it back, so a saved "+
				"configuration is silently incomplete", k, applied[k], v)
		}
	}
}

// TestApplySkipsATPGAttributeThisKernelLacks: a config discovered on one kernel
// can name an attribute that another doesn't have.
func TestApplySkipsATPGAttributeThisKernelLacks(t *testing.T) {
	const iqn = "iqn.2026-01.example:t"
	root := t.TempDir()
	base := filepath.Join(root, "iscsi", iqn, "tpgt_1")
	for _, d := range []string{"attrib", "np", "lun", "acls", "param"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "enable"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// This kernel exposes one attribute; the config names two.
	if err := os.WriteFile(filepath.Join(base, "attrib", "authentication"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{
		Tag:    1,
		Enable: false,
		Attributes: map[string]string{
			"authentication":        "1",
			"login_keys_workaround": "1", // absent from this kernel
		},
	}}}}}

	rep, err := New(configfs.New(root)).Apply(cfg)
	if err != nil {
		t.Fatalf("an attribute this kernel does not expose must be skipped, not fatal: %v", err)
	}
	// The one it has is still applied.
	got, err := os.ReadFile(filepath.Join(base, "attrib", "authentication"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "1" {
		t.Errorf("the supported attribute must still be applied, got %q", got)
	}
	// The other is reported.
	var noted bool
	for _, d := range rep.Drift {
		if d.Attr == "login_keys_workaround" && strings.Contains(d.String(), "not supported") {
			noted = true
		}
	}
	if !noted || len(rep.Drift) != 1 {
		t.Errorf("skipping an attribute must be recorded, or a configuration silently "+
			"does not take effect: %v", rep.Drift)
	}
}

// TestCacheDynamicACLsIsDiscovered: together with generate_node_acls it decides
// whether any initiator is admitted.
func TestCacheDynamicACLsIsDiscovered(t *testing.T) {
	if !slices.Contains(discoveredTPGAttrs, "cache_dynamic_acls") {
		t.Error("cache_dynamic_acls is set by lio/livetest and must round-trip; " +
			"without it the live test configures something that vanishes on reboot")
	}
}

// TestDiscoveredTPGAttrsMatchesTheKernel compares the code's list with the
// measured one.
func TestDiscoveredTPGAttrsMatchesTheKernel(t *testing.T) {
	if !slices.Equal(slices.Sorted(slices.Values(discoveredTPGAttrs)), slices.Sorted(slices.Values(kernelTPGAttrs))) {
		t.Errorf("the managed set no longer matches what was measured on the kernel:\n"+
			"  managed:  %v\n  measured: %v", discoveredTPGAttrs, kernelTPGAttrs)
	}
}

// TestATPGAttributeThatDoesNotStickIsNotReportedAsApplied: some TPG attributes
// accept a write and don't apply it. The kernel ignores cache_dynamic_acls=0
// while generate_node_acls is 1 (iscsit_ta_cache_dynamic_acls in linux v6.6
// drivers/target/iscsi/iscsi_target_tpg.c), and setting generate_node_acls to 1
// also sets cache_dynamic_acls (iscsit_ta_generate_node_acls).
//
// A link to /dev/null stands for such an attribute: it accepts the write and
// reads back empty.
func TestATPGAttributeThatDoesNotStickIsNotReportedAsApplied(t *testing.T) {
	const iqn = "iqn.2026-01.example:t"
	root := t.TempDir()
	base := filepath.Join(root, "iscsi", iqn, "tpgt_1")
	for _, d := range []string{"attrib", "np", "lun", "acls", "param"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "enable"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", filepath.Join(base, "attrib", "cache_dynamic_acls")); err != nil {
		t.Skipf("cannot model a non-sticking attribute here: %v", err)
	}

	cfg := Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{
		Tag:        1,
		Attributes: map[string]string{"cache_dynamic_acls": "0"},
	}}}}}

	rep, err := New(configfs.New(root)).Apply(cfg)
	if err != nil {
		t.Fatalf("a silently-declined write must not be fatal: %v", err)
	}
	for _, n := range rep.Changes {
		if strings.Contains(n, "cache_dynamic_acls") {
			t.Errorf("the change note claims a value the kernel did not keep: %v", rep.Changes)
		}
	}
	// VerifyDrift must report it too.
	for what, drift := range map[string][]AttrDrift{
		"Apply": rep.Drift, "VerifyDrift": New(configfs.New(root)).VerifyDrift(cfg),
	} {
		if len(drift) != 1 || drift[0].Target != iqn || drift[0].Attr != "cache_dynamic_acls" {
			t.Errorf("%s: a write that did not take effect must be reported, not passed over "+
				"in silence: %v", what, drift)
		}
	}
	cfg.Targets[0].IQN += "2"
	if drift := New(configfs.New(root)).VerifyDrift(cfg); len(drift) != 0 {
		t.Errorf("a target that does not exist yet is not drift: %v", drift)
	}
}

// The kernel ignores cache_dynamic_acls=0 while generate_node_acls is 1.
func TestCacheDynamicACLsIsSetAfterGenerateNodeACLs(t *testing.T) {
	const iqn = "iqn.2026-01.example:t"
	root := t.TempDir()
	stageTPG(t, root, iqn, 1)
	fs := configfs.New(root)
	for _, k := range []string{"cache_dynamic_acls", "generate_node_acls"} {
		if err := os.MkdirAll(fs.Path(append(tpgPath(iqn, 1), "attrib")...), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := stageAttr(fs, "1", append(tpgPath(iqn, 1), "attrib", k)...); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := New(fs).Apply(Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{
		Tag:        1,
		Attributes: map[string]string{"cache_dynamic_acls": "0", "generate_node_acls": "0"},
	}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Changes) < 2 || !strings.Contains(rep.Changes[0], "generate_node_acls=0") {
		t.Errorf("changes = %q, want generate_node_acls set first", rep.Changes)
	}
}
