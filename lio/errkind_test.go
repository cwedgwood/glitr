package lio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// The Kind of a configfs failure follows from its errno, not from the operation
// that failed.

func pathErr(errno syscall.Errno) error {
	return &os.PathError{Op: "mkdir", Path: "/sys/kernel/config/target/x", Err: errno}
}

func TestClassifyCreateFollowsErrno(t *testing.T) {
	// No case returns this fallback, so none can pass by it.
	const fallback = KindUnknown
	cases := []struct {
		errno syscall.Errno
		want  Kind
		why   string
	}{
		{syscall.EINVAL, KindKernelRejected,
			"the kernel parsed the request and refused it: a malformed IQN, an unbindable address"},
		{syscall.ENOENT, KindDependency,
			"the PARENT is missing -- a LUN created before its TPG. Not a missing request object"},
		{syscall.EEXIST, KindConfigfs,
			"configfs.Mkdir already succeeds when a DIRECTORY exists, so EEXIST here means a file " +
				"or symlink occupies the name: filesystem state, not a kernel refusal"},
		{syscall.EACCES, KindConfigfs, "not root, or configfs is not mounted"},
		{syscall.EROFS, KindConfigfs, "configfs mounted read-only"},
		{syscall.ENOSPC, KindConfigfs, "no space to instantiate the object"},
	}
	for _, c := range cases {
		if got := classifyCreate(pathErr(c.errno), fallback); got != c.want {
			t.Errorf("create failing %v: Kind=%v, want %v -- %s", c.errno, got, c.want, c.why)
		}
	}
}

func TestClassifyRemoveFollowsErrno(t *testing.T) {
	const fallback = KindUnknown
	cases := []struct {
		errno syscall.Errno
		want  Kind
		why   string
	}{
		{syscall.EBUSY, KindBusy,
			"an exported backstore or a TPG with a live session: the only case KindBusy was ever right about"},
		{syscall.ENOTEMPTY, KindDependency,
			"children still present, so the caller tore down in the wrong order"},
		{syscall.EACCES, KindConfigfs,
			"THE POINT OF THE CHANGE: a permission failure reported as KindBusy sends an operator " +
				"hunting for the initiator holding an object that nothing is holding"},
		{syscall.EROFS, KindConfigfs, "configfs mounted read-only"},
	}
	for _, c := range cases {
		if got := classifyRemove(pathErr(c.errno), fallback); got != c.want {
			t.Errorf("removal failing %v: Kind=%v, want %v -- %s", c.errno, got, c.want, c.why)
		}
	}
}

// TestClassifyFallsBackOnUnrecognisedErrno: for an errno it doesn't know, the
// caller's own Kind stays.
func TestClassifyFallsBackOnUnrecognisedErrno(t *testing.T) {
	if got := classifyCreate(pathErr(syscall.EIO), KindKernelRejected); got != KindKernelRejected {
		t.Errorf("unrecognised create errno must keep the call site's fallback, got %v", got)
	}
	if got := classifyRemove(pathErr(syscall.EIO), KindBusy); got != KindBusy {
		t.Errorf("unrecognised removal errno must keep the call site's fallback, got %v", got)
	}
}

// TestClassifyIgnoresNonErrnoErrors: an error that only reads like an errno is
// not one.
func TestClassifyIgnoresNonErrnoErrors(t *testing.T) {
	plain := os.ErrClosed
	if got := classifyCreate(plain, KindConfigfs); got != KindConfigfs {
		t.Errorf("a non-errno error must fall back, got %v", got)
	}
}

// TestCreateKindIsClassifiedEndToEnd: the errno must survive the wrapping by
// configfs. A parent that can't be written makes mkdir fail with EACCES.
func TestCreateKindIsClassifiedEndToEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions, so no EACCES can be induced")
	}
	root := t.TempDir()
	// The root is the target directory, so the fabric is root/iscsi. It is
	// there but can't be written.
	fabric := filepath.Join(root, "iscsi")
	if err := os.MkdirAll(fabric, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fabric, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(fabric, 0o755) })

	_, err := New(configfs.New(root)).Apply(Config{
		Targets: []Target{{IQN: "iqn.2026-01.example:t", TPGs: []TPG{{Tag: 1, Enable: true}}}},
	})
	if err == nil {
		t.Fatal("creating a target under an unwritable parent must fail")
	}
	if got := KindOf(err); got != KindConfigfs {
		t.Errorf("EACCES on target mkdir: Kind=%v, want %v. The kernel never saw this "+
			"request, so reporting it as kernel-rejected misdirects the reader", got, KindConfigfs)
	}
}

// TestRemoveKindIsClassifiedEndToEnd: rmdir failing with EACCES must not read
// as busy, as nothing holds the object.
func TestRemoveKindIsClassifiedEndToEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions, so no EACCES can be induced")
	}
	root := t.TempDir()
	iqn := "iqn.2026-01.example:t"
	// The target is complete, so that Discover succeeds.
	stageTargets(t, root, Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{Tag: 1}}}}})
	tgt := filepath.Join(root, "iscsi", iqn)
	if err := os.Chmod(tgt, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(tgt, 0o755) })

	// Sync with no targets prunes the staged one.
	_, err := New(configfs.New(root)).Sync(Config{})
	if err == nil {
		t.Fatal("pruning a TPG under an unwritable parent must fail")
	}
	if got := KindOf(err); got != KindConfigfs {
		t.Errorf("EACCES on rmdir: Kind=%v, want %v. Nothing is holding this object; "+
			"reporting it busy sends the operator hunting for a session that does not exist",
			got, KindConfigfs)
	}
}

// TestRemoveTPGReportsUnreadableChildGroup: the kernel makes acls/, lun/ and
// np/ with the TPG, so one that can't be listed is an error. The children it
// hides keep the TPG from being removed, which alone would not say why.
//
// It calls removeTPG, as Sync fails on the same directory in Discover.
func TestRemoveTPGReportsUnreadableChildGroup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	iqn := "iqn.2026-01.example:t"
	stageTargets(t, root, Config{Targets: []Target{{IQN: iqn, TPGs: []TPG{{Tag: 1}}}}})
	acls := filepath.Join(root, "iscsi", iqn, "tpgt_1", "acls")
	if err := os.MkdirAll(acls, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(acls, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(acls, 0o755) })

	a := &applyCtx{fs: configfs.New(root)}
	err := a.removeTPG(iqn, 1)
	if err == nil {
		t.Fatal("removing a TPG whose acls/ cannot be listed must report the failure, " +
			"not skip the group and proceed to rmdir the TPG")
	}
	if !strings.Contains(err.Error(), "acls") {
		t.Errorf("the error must name the group that could not be listed, got %v", err)
	}
}

// TestRemoveTPGTreatsAbsentChildGroupAsEmpty: a group that is not there has
// nothing to remove.
func TestRemoveTPGTreatsAbsentChildGroupAsEmpty(t *testing.T) {
	root := t.TempDir()
	iqn := "iqn.2026-01.example:t"
	if err := os.MkdirAll(filepath.Join(root, "iscsi", iqn, "tpgt_1"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &applyCtx{fs: configfs.New(root)}
	if err := a.removeTPG(iqn, 1); err != nil {
		t.Errorf("a TPG with no acls/, lun/ or np/ has no children to remove; "+
			"absent must not be confused with unreadable, got %v", err)
	}
}

// TestDiscoverReportsUnreadableIdentityAttrs: an attribute that can't be read
// is not absent. A config without it, applied again, would give initiators a
// device with another identity or cache mode.
func TestDiscoverReportsUnreadableIdentityAttrs(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	for _, attr := range []string{"wwn/vendor_id", "wwn/product_id", "wwn/revision", "info", "attrib/block_size"} {
		t.Run(attr, func(t *testing.T) {
			root := t.TempDir()
			b := testBackstore()
			stageBackstoreDir(t, root, b)
			p := filepath.Join(append([]string{root, "core",
				string(b.Type) + "_" + strconv.Itoa(b.HBA), b.Name}, strings.Split(attr, "/")...)...)
			// Made here, so that no case depends on what the fixture has.
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(p, 0o644) })

			_, err := New(configfs.New(root)).Discover()
			if err == nil {
				t.Fatalf("an unreadable %s must be reported, not discovered as absent: "+
					"an empty value is written back to the kernel on restore", attr)
			}
			if !strings.Contains(err.Error(), filepath.Base(attr)) {
				t.Errorf("the error must name the attribute that could not be read, got %v", err)
			}
		})
	}
}

// TestReportRetainsChangesMadeBeforeAFailure: Apply doesn't undo what it did
// before it failed, so the report must say it.
func TestReportRetainsChangesMadeBeforeAFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	// The backstore is created, then the target's mkdir fails as its parent
	// can't be written. Mkdir makes one level only, so core/ must exist.
	if err := os.MkdirAll(filepath.Join(root, "core"), 0o755); err != nil {
		t.Fatal(err)
	}
	fabric := filepath.Join(root, "iscsi")
	if err := os.MkdirAll(fabric, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fabric, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(fabric, 0o755) })

	b := testBackstore()
	stageBackstoreDir(t, root, b)
	rep, err := New(configfs.New(root)).Apply(Config{
		Backstores: []Backstore{b},
		Targets:    []Target{{IQN: "iqn.2026-01.example:t", TPGs: []TPG{{Tag: 1}}}},
	})
	if err == nil {
		t.Fatal("the target mkdir must fail under an unwritable parent")
	}
	if len(rep.Changes) == 0 {
		t.Error("the backstore was created before the failure; a Report with no Changes " +
			"tells the caller nothing happened when the kernel has already been mutated")
	}
}

// TestKindOfFindsAnErrorInsideAJoin: KindOf finds an *Error wherever errors.As
// does.
func TestKindOfFindsAnErrorInsideAJoin(t *testing.T) {
	inner := errf(KindBusy, "rmdir", "backstore/vol0", errors.New("device or resource busy"))

	if got := KindOf(errors.Join(errors.New("unrelated"), inner)); got != KindBusy {
		t.Errorf("KindOf(errors.Join(..., *Error)) = %v, want %v", got, KindBusy)
	}
	// Two %w wrap in the same way.
	if got := KindOf(fmt.Errorf("volume a: %w; volume b: %w", errors.New("x"), inner)); got != KindBusy {
		t.Errorf("KindOf(multi-%%w) = %v, want %v", got, KindBusy)
	}
	// A single %w.
	if got := KindOf(fmt.Errorf("wrapped: %w", inner)); got != KindBusy {
		t.Errorf("KindOf(single %%w) = %v, want %v", got, KindBusy)
	}
	// Any other error has no Kind.
	if got := KindOf(errors.New("plain")); got != KindUnknown {
		t.Errorf("KindOf(plain) = %v, want %v", got, KindUnknown)
	}
}
