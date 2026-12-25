// Package livetest tests package lio on a real kernel. It is a package of its own so
// that its binary doesn't have configfstest, which changes how configfs is used.
package livetest

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
)

const backingDir = "/var/lib/glitr"

func needLive(t *testing.T) {
	t.Helper()
	if os.Getenv("GLITR_LIO_LIVE") != "1" {
		t.Skip("set GLITR_LIO_LIVE=1 to run live LIO integration test (needs root)")
	}
}

// makeBacking creates a backing file for the test, which lio doesn't do itself.
func makeBacking(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(128 << 20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestLive creates, discovers, applies again, changes and removes a target on a
// real kernel. It needs root, a mounted configfs and GLITR_LIO_LIVE=1.
//
// It has its own names and port, and doesn't call Sync, which would remove
// every other target on the host.
func TestLive(t *testing.T) {
	needLive(t)
	const (
		backing    = backingDir + "/livetest0.img"
		bsName     = "livetest0"
		targetIQN  = "iqn.2026-01.dev.glitr:livetest"
		initIQN    = "iqn.2026-01.dev.glitr:liveinit"
		portalIP   = "10.10.0.1"
		portalPort = 3299
	)

	makeBacking(t, backing)
	m := lio.New(configfs.Default())

	cfg := lio.Config{
		Backstores: []lio.Backstore{{Type: lio.FileIO, HBA: 9, Name: bsName, Dev: backing, WWN: "0123456789abcdef"}},
		Targets: []lio.Target{{IQN: targetIQN, TPGs: []lio.TPG{{
			Tag:    1,
			Enable: true,
			Attributes: map[string]string{
				"authentication":          "0",
				"generate_node_acls":      "0",
				"demo_mode_write_protect": "0",
			},
			Portals: []lio.Portal{{IP: netip.MustParseAddr(portalIP), Port: portalPort}},
			LUNs:    []lio.LUN{{Index: 0, Backstore: bsName}},
			ACLs: []lio.ACL{{InitiatorIQN: initIQN,
				MappedLUNs: []lio.MappedLUN{{Index: 0, TPGLUN: 0}}}},
		}}}},
	}

	// Clean up on failure too.
	t.Cleanup(func() { _, _ = m.Remove(cfg) })
	// What an interrupted run left.
	_, _ = m.Remove(cfg)

	// Apply creates everything.
	rep, err := m.Apply(cfg)
	if err != nil {
		t.Fatalf("apply: %v (kind=%s)", err, lio.KindOf(err))
	}
	if !rep.Changed() {
		t.Fatalf("first apply reported no changes")
	}
	t.Logf("apply created: %v", rep.Changes)

	// Discover finds it.
	got, err := m.Discover()
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	assertPresent(t, got, bsName, targetIQN, initIQN)

	// Applying it again changes nothing.
	rep, err = m.Apply(cfg)
	if err != nil {
		t.Fatalf("reapply: %v", err)
	}
	if rep.Changed() {
		t.Fatalf("reapply was not idempotent, changed: %v", rep.Changes)
	}

	// A changed attribute is applied.
	cfg.Targets[0].TPGs[0].Attributes["cache_dynamic_acls"] = "1"
	rep, err = m.Apply(cfg)
	if err != nil {
		t.Fatalf("attr-update apply: %v", err)
	}
	if !rep.Changed() {
		t.Fatalf("attribute change not detected")
	}
	cur, err := configfs.Default().ReadAttr("iscsi", targetIQN, "tpgt_1", "attrib", "cache_dynamic_acls")
	if err != nil || cur != "1" {
		t.Fatalf("cache_dynamic_acls = %q, %v; want 1", cur, err)
	}

	// A mapped LUN gets another backstore. The kernel doesn't remove a LUN that
	// a mapped LUN links to.
	const bs2 = "livetest1"
	const backing2 = backingDir + "/livetest1.img"
	makeBacking(t, backing2)

	cfg.Backstores = append(cfg.Backstores, lio.Backstore{Type: lio.FileIO, HBA: 10, Name: bs2, Dev: backing2, WWN: "fedcba9876543210"})
	cfg.Targets[0].TPGs[0].LUNs[0].Backstore = bs2 // retarget the mapped LUN
	if _, err := m.Apply(cfg); err != nil {
		t.Fatalf("mapped-LUN rewire (H1 regression) did not converge: %v (kind=%s)", err, lio.KindOf(err))
	}
	got, err = m.Discover()
	if err != nil {
		t.Fatalf("discover after rewire: %v", err)
	}
	i := slices.IndexFunc(got.Targets, func(tgt lio.Target) bool { return tgt.IQN == targetIQN })
	if i < 0 {
		t.Fatalf("target %q not discovered after rewire", targetIQN)
	}
	rtpg := got.Targets[i].TPGs[0]
	if len(rtpg.LUNs) != 1 || rtpg.LUNs[0].Backstore != bs2 {
		t.Fatalf("LUN not re-pointed to %q: %+v", bs2, rtpg.LUNs)
	}
	if len(rtpg.ACLs) != 1 || len(rtpg.ACLs[0].MappedLUNs) != 1 {
		t.Fatalf("mapped LUN lost during rewire: %+v", rtpg.ACLs)
	}

	// Remove removes everything.
	if _, err := m.Remove(cfg); err != nil {
		t.Fatalf("remove: %v", err)
	}
	got, err = m.Discover()
	if err != nil {
		t.Fatalf("discover after remove: %v", err)
	}
	for _, ts := range got.Targets {
		if ts.IQN == targetIQN {
			t.Fatalf("target still present after remove")
		}
	}
}

// TestLiveSavedReservation: the kernel takes saved registrations and the reservation
// from lio, and has them in force again each time the backstore is made again. It
// binds them to the mapped LUNs, so no initiator is needed. The TPG stays disabled.
func TestLiveSavedReservation(t *testing.T) {
	needLive(t)
	const (
		backing   = backingDir + "/livetest2.img"
		targetIQN = "iqn.2026-01.dev.glitr:livetest-pr"
		holder    = "iqn.2026-01.dev.glitr:liveinit-holder"
		other     = "iqn.2026-01.dev.glitr:liveinit-other"
		serial    = "0011223344556677"
	)
	makeBacking(t, backing)
	b := lio.Backstore{Type: lio.FileIO, HBA: 11, Name: "livetest2", Dev: backing, WWN: serial}
	cfg := lio.Config{
		Backstores: []lio.Backstore{b},
		Targets: []lio.Target{{IQN: targetIQN, TPGs: []lio.TPG{{
			Tag:  1,
			LUNs: []lio.LUN{{Index: 3, Backstore: b.Name}},
			ACLs: []lio.ACL{
				{InitiatorIQN: other, MappedLUNs: []lio.MappedLUN{{Index: 5, TPGLUN: 3}}},
				{InitiatorIQN: holder, MappedLUNs: []lio.MappedLUN{{Index: 4, TPGLUN: 3}}},
			},
		}}}},
	}

	// As core_scsi3_update_aptpl_buf writes them (linux v6.6
	// drivers/target/target_core_pr.c).
	dbRoot := t.TempDir()
	saved := strings.NewReplacer("OTHER", other, "HOLDER", holder, "TARGET", targetIQN).Replace(`PR_REG_START: 0
initiator_fabric=iSCSI
initiator_node=OTHER
initiator_sid=00023d000001
sa_res_key=48059
res_holder=0
res_all_tg_pt=0
mapped_lun=5
target_fabric=iSCSI
target_node=TARGET
tpgt=1
port_rtpi=1
target_lun=3
PR_REG_END: 0
PR_REG_START: 1
initiator_fabric=iSCSI
initiator_node=HOLDER
initiator_sid=00023d000002
sa_res_key=43690
res_holder=1
res_type=05
res_scope=00
res_all_tg_pt=0
mapped_lun=4
target_fabric=iSCSI
target_node=TARGET
tpgt=1
port_rtpi=1
target_lun=3
PR_REG_END: 1
`) + "\x00"
	path := lio.APTPLPath(dbRoot, serial)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}

	m := lio.New(configfs.Default())
	t.Cleanup(func() { _, _ = m.Remove(cfg) })
	// makeAgain returns the reservation state of a backstore that was just created.
	makeAgain := func() lio.PRState {
		t.Helper()
		if _, err := m.Remove(cfg); err != nil {
			t.Fatalf("remove: %v", err)
		}
		rep, err := m.Apply(cfg)
		if err != nil || len(rep.Held) != 0 || len(rep.APTPLUnbound) != 0 {
			t.Fatalf("apply: %v, held %v, unbound %q; changes %q", err, rep.Held, rep.APTPLUnbound, rep.Changes)
		}
		st, err := m.PRState(b)
		if err != nil || st.Truncated {
			t.Fatalf("reservation state %+v, %v", st, err)
		}
		return st
	}

	if st := makeAgain(); st.Reservation != (lio.Reservation{}) || len(st.Registrations) != 0 {
		t.Fatalf("with nothing saved the state is %+v", st)
	}
	m.SetSavedReservations(func(b lio.Backstore) (lio.SavedReservations, error) {
		return lio.ReadSavedReservations(dbRoot, b.WWN)
	})
	for range 2 {
		st := makeAgain()
		if want := (lio.Reservation{Holder: holder, ISID: "00023d000002", Type: "Write Exclusive Access, Registrants Only",
			Target: targetIQN, TPGT: 1}); st.Reservation != want {
			t.Errorf("reservation is %+v, want %+v", st.Reservation, want)
		}
		for _, r := range []lio.PRRegistration{
			{Initiator: other, ISID: "00023d000001", Key: 48059},
			{Initiator: holder, ISID: "00023d000002", Key: 43690},
		} {
			if len(st.Registrations) != 2 || !slices.Contains(st.Registrations, r) {
				t.Errorf("registrations %+v, want two with %+v", st.Registrations, r)
			}
		}
	}

	// It is finished: nothing left to do, and the hosts can write.
	if rep, err := m.Apply(cfg); err != nil || rep.Changed() {
		t.Errorf("reapply: %v, changed %q", err, rep.Changes)
	}
	for initiator, lun := range map[string]string{other: "lun_5", holder: "lun_4"} {
		wp, err := configfs.Default().ReadAttr("iscsi", targetIQN, "tpgt_1", "acls", initiator, lun, "write_protect")
		if err != nil || wp != "0" {
			t.Errorf("%s has write_protect %q, %v", initiator, wp, err)
		}
	}
}

func assertPresent(t *testing.T, cfg lio.Config, bsName, targetIQN, initIQN string) {
	t.Helper()
	found := false
	for _, b := range cfg.Backstores {
		if b.Name == bsName {
			found = true
		}
	}
	if !found {
		t.Fatalf("backstore %q not discovered", bsName)
	}
	for _, ts := range cfg.Targets {
		if ts.IQN != targetIQN {
			continue
		}
		tpg := ts.TPGs[0]
		if len(tpg.LUNs) == 0 || tpg.LUNs[0].Backstore != bsName {
			t.Fatalf("LUN not wired to backstore: %+v", tpg.LUNs)
		}
		if len(tpg.ACLs) == 0 || tpg.ACLs[0].InitiatorIQN != initIQN {
			t.Fatalf("ACL not discovered: %+v", tpg.ACLs)
		}
		return
	}
	t.Fatalf("target %q not discovered", targetIQN)
}
