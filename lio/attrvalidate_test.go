package lio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// The kernel answers EINVAL both for a value out of range and for an attribute
// that can't change while the device is exported. Only the second is drift, so
// values are checked before they are written. See validateAttr for the measured
// ranges.

func TestValidateAttrMatchesTheKernelsAllowedValues(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	// hw_max_sectors bounds optimal_sectors, and depends on the device.
	hw := filepath.Join(root, "core", "fileio_0", b.Name, "attrib", "hw_max_sectors")
	if err := os.MkdirAll(filepath.Dir(hw), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hw, []byte("16384\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &applyCtx{fs: configfs.New(root)}

	cases := []struct {
		key, val string
		ok       bool
		why      string
	}{

		{"optimal_sectors", "0", true, "0 means no preference"},
		{"optimal_sectors", "16384", true, "exactly hw_max_sectors is allowed"},
		{"optimal_sectors", "16385", false, "one past hw_max_sectors"},
		{"optimal_sectors", "-1", false, "negative"},
		{"optimal_sectors", "banana", false, "not a number"},
		// An attribute that validateAttr doesn't know is left to the kernel.
		{"emulate_tpu", "1", true, "unmodelled attribute is not second-guessed"},
	}
	for _, c := range cases {
		err := a.validateAttr(b, c.key, c.val)
		if c.ok && err != nil {
			t.Errorf("%s=%s must be accepted (%s), got %v", c.key, c.val, c.why, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s=%s must be rejected (%s), but passed -- the kernel would return "+
				"EINVAL and, on an exported device, it would be misreported as drift",
				c.key, c.val, c.why)
		}
	}
}

// TestValidateChecksAttributeValues: these don't depend on the device, so the
// config is refused before anything is done.
func TestValidateChecksAttributeValues(t *testing.T) {
	for _, c := range []struct {
		key, val string
		ok       bool
	}{
		{"block_size", "512", true},
		{"block_size", "4096", true},
		{"block_size", "256", false},
		{"block_size", "8192", false},
		{"block_size", "1000", false},
		{"emulate_write_cache", "0", true},
		{"emulate_write_cache", "1", true},
		{"emulate_write_cache", "2", false},
		{"force_pr_aptpl", "0", true},
		{"force_pr_aptpl", "1", true},
		{"force_pr_aptpl", "y", false}, // the kernel reads it back as 1
		{"force_pr_aptpl", "", false},
	} {
		b := testBackstore()
		b.Attributes = map[string]string{c.key: c.val}
		if err := (Config{Backstores: []Backstore{b}}).Validate(); (err == nil) != c.ok {
			t.Errorf("%s=%q: %v, want accepted %v", c.key, c.val, err, c.ok)
		}
	}
}

// TestOptimalSectorsBoundIsReadFromTheDevice: the bound depends on the device.
// For fileio it is FD_MAX_BYTES/512, 16384.
func TestOptimalSectorsBoundIsReadFromTheDevice(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	hw := filepath.Join(root, "core", "fileio_0", b.Name, "attrib", "hw_max_sectors")
	if err := os.MkdirAll(filepath.Dir(hw), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hw, []byte("2048\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &applyCtx{fs: configfs.New(root)}

	if err := a.validateAttr(b, "optimal_sectors", "2048"); err != nil {
		t.Errorf("a value at this device's limit must be accepted: %v", err)
	}
	err := a.validateAttr(b, "optimal_sectors", "4096")
	if err == nil {
		t.Fatal("4096 exceeds this device's hw_max_sectors of 2048 and must be refused; " +
			"a constant limit would have let it through")
	}
	if !strings.Contains(err.Error(), "2048") {
		t.Errorf("the error must name the device's actual limit, got %v", err)
	}
}

// TestUnreadableBoundDoesNotInventARejection: a bound that can't be read
// doesn't show that the value is wrong.
func TestUnreadableBoundDoesNotInventARejection(t *testing.T) {
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	a := &applyCtx{fs: configfs.New(root)}
	if err := a.validateAttr(b, "optimal_sectors", "999999"); err != nil {
		t.Errorf("with no hw_max_sectors to read, the value must pass through and let "+
			"the kernel decide: %v", err)
	}
}

// TestBadValueOnAnExportedDeviceIsNotReportedAsDrift: the kernel would refuse
// the value on an idle device too, so the error must name the value.
func TestBadValueOnAnExportedDeviceIsNotReportedAsDrift(t *testing.T) {
	fs, b := stageDriftBackstore(t, true) // exported
	// The bound is read from the tree.
	if err := stageAttr(fs, "16384", append(b.objPath(), "attrib", "hw_max_sectors")...); err != nil {
		t.Fatal(err)
	}
	b.Attributes = map[string]string{"optimal_sectors": "99999999"}

	rep, err := New(fs).Apply(Config{Backstores: []Backstore{b}})
	if err == nil {
		t.Fatal("an out-of-range value must be an error, not tolerated as drift: " +
			"tolerating it declares the config applied when it was not")
	}
	if len(rep.Drift) > 0 {
		t.Errorf("a bad value must not be reported as immutability drift; got %v", rep.Drift)
	}
	if !strings.Contains(err.Error(), "optimal_sectors") {
		t.Errorf("the error must name the attribute at fault, got %v", err)
	}
	if !strings.Contains(err.Error(), "hw_max_sectors") {
		t.Errorf("the error must explain WHY the value is bad rather than blaming the "+
			"export, got %v", err)
	}
}

// TestValidationDoesNotBlockTheToleratedImmutableCase: a valid value must reach
// the write, where a refusal by an exported device is tolerated. Only a kernel
// gives that refusal, so this checks the validation alone.
func TestValidationDoesNotBlockTheToleratedImmutableCase(t *testing.T) {
	fs, b := stageDriftBackstore(t, true)
	if err := stageAttr(fs, "16384", append(b.objPath(), "attrib", "hw_max_sectors")...); err != nil {
		t.Fatal(err)
	}
	a := &applyCtx{fs: fs}
	// The kernel's default and the desired value are both valid.
	for _, v := range []string{"0", "8192", "16384"} {
		if err := a.validateAttr(b, "optimal_sectors", v); err != nil {
			t.Errorf("optimal_sectors=%s is a legal value and must reach the write, "+
				"where immutability can be tolerated; validation rejected it: %v", v, err)
		}
	}
}

// TestUnmodelledAttributeStillReachesTheImmutabilityFallback shows a limit of
// validateAttr: for an attribute it doesn't know, a bad value on an exported
// device is reported as drift. A fixed list of the attributes that can't change
// would be worse, as a pass would fail on any kernel where the list differs. If
// this fails because validateAttr learned the attribute, use another one here.
func TestUnmodelledAttributeStillReachesTheImmutabilityFallback(t *testing.T) {
	a := &applyCtx{}
	// validateAttr knows this one, so a bad value is refused before the write.
	if err := a.validateAttr(Backstore{}, "optimal_sectors", "-1"); err == nil {
		t.Error("optimal_sectors is modelled, so a bad value must be rejected up front")
	}
	// It doesn't know this one, so a bad value looks like an attribute that
	// can't change.
	if err := a.validateAttr(Backstore{}, "emulate_tpu", "2"); err != nil {
		t.Errorf("emulate_tpu is not modelled, so it must pass through unvalidated "+
			"rather than inventing a rejection the kernel would not make: %v", err)
	}
}
