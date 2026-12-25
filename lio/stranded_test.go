package lio

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

const (
	strandedTargetIQN = "iqn.2026-01.example:t"
	strandedInitiator = "iqn.1993-08.org.debian:01:a"
	strandedHolder    = "SPC-3 Reservation: iSCSI Initiator: " + strandedInitiator
)

// stageStranded builds a tree in which strandedInitiator holds a reservation, that
// it registered for in session 00023d000004 through tpgt_1, and is logged in there
// as 00023d000007, its only session. It is certain to be stranded, and each case
// changes one thing.
func stageStranded(t *testing.T) (Config, *Manager) {
	t.Helper()
	root := t.TempDir()
	b := testBackstore()
	stageBackstoreDir(t, root, b)
	m := New(configfs.New(root))
	stagePR(t, m.fs, b, map[string]string{
		"res_pr_registered_i_pts": liveRegs(strandedInitiator, uint64(1), iqnB, uint64(2)),
		"res_holder":              strandedHolder + ",i,0x00023d000004",
		"res_pr_type":             "SPC-3 Reservation Type: Write Exclusive Access, Registrants Only",
	})
	stageHolderPort(t, m.fs, b, strandedTargetIQN, 1)
	stageACL(t, root, strandedTargetIQN, 1, strandedInitiator, "00023d000007")
	stageSessionCount(t, root, strandedTargetIQN, 1)
	return Config{
		Backstores: []Backstore{b},
		Targets:    []Target{{IQN: strandedTargetIQN, TPGs: []TPG{{Tag: 1, Enable: true}}}},
	}, m
}

// stageHolderPort writes the port a reservation's holder registered through.
func stageHolderPort(t *testing.T, fs *configfs.FS, b Backstore, iqn string, tag int) {
	t.Helper()
	if err := stageAttr(fs, fmt.Sprintf("SPC-3 Reservation: iSCSI Target Node Endpoint: %s\n"+
		"SPC-3 Reservation: Relative Port Identifier Tag: 7 iSCSI Portal Group Tag: %d "+
		"iSCSI Logical Unit: 0\n", iqn, tag),
		append(b.objPath(), "pr", "res_pr_holder_tg_port")...); err != nil {
		t.Fatal(err)
	}
}

// stageACL writes an ACL info attribute, either logged out or carrying a
// byte-spaced ISID exactly as the kernel prints it.
func stageACL(t *testing.T, root, iqn string, tag int, initiator, sessionISID string) {
	t.Helper()
	acl := filepath.Join(append([]string{root}, aclPath(iqn, tag, initiator)...)...)
	if err := os.MkdirAll(acl, 0o755); err != nil {
		t.Fatal(err)
	}
	info := "InitiatorName: " + initiator + "\nNo active iSCSI Session\n"
	if sessionISID != "" {
		var spaced strings.Builder
		for i := 0; i < len(sessionISID); i += 2 {
			if i > 0 {
				spaced.WriteString(" ")
			}
			spaced.WriteString(sessionISID[i : i+2])
		}
		info = "InitiatorName: " + initiator + "\n" +
			"LIO Session ID: 1   ISID: 0x" + spaced.String() + "  TSIH: 1  SessionType: Normal\n"
	}
	if err := os.WriteFile(filepath.Join(acl, "info"), []byte(info), 0o644); err != nil {
		t.Fatal(err)
	}
}

// stageSessionCount writes the target's live session count exactly where the
// kernel publishes it.
func stageSessionCount(t *testing.T, root, iqn string, n int) {
	t.Helper()
	dir := filepath.Join(append([]string{root}, append(targetPath(iqn), "fabric_statistics", "iscsi_instance")...)...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions"), fmt.Appendf(nil, "%d\n", n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestStrandedReservations: a strand is claimed only if it is certain. A false one
// leads someone to break a fence that is in use.
func TestStrandedReservations(t *testing.T) {
	pr := func(attr, v string) func(*testing.T, *Config, *Manager) {
		return func(t *testing.T, cfg *Config, m *Manager) {
			stagePR(t, m.fs, cfg.Backstores[0], map[string]string{attr: v})
		}
	}
	info := func(session string) func(*testing.T, *Config, *Manager) {
		return func(t *testing.T, _ *Config, m *Manager) {
			stageACL(t, m.fs.Root, strandedTargetIQN, 1, strandedInitiator, session)
		}
	}
	sessions := func(n int) func(*testing.T, *Config, *Manager) {
		return func(t *testing.T, _ *Config, m *Manager) { stageSessionCount(t, m.fs.Root, strandedTargetIQN, n) }
	}
	// twoGroups gives the holder a session on tpgt_2 too, with the identifier that
	// it registered with.
	twoGroups := func(port int) func(*testing.T, *Config, *Manager) {
		return func(t *testing.T, cfg *Config, m *Manager) {
			stageACL(t, m.fs.Root, strandedTargetIQN, 2, strandedInitiator, "00023d000004")
			stageSessionCount(t, m.fs.Root, strandedTargetIQN, 2)
			stageHolderPort(t, m.fs, cfg.Backstores[0], strandedTargetIQN, port)
			cfg.Targets[0].TPGs = append(cfg.Targets[0].TPGs, TPG{Tag: 2, Enable: true})
		}
	}
	for name, tc := range map[string]struct {
		change   func(*testing.T, *Config, *Manager)
		stranded bool
	}{
		"another session":            {info("00023d000008"), true},
		"another session, one group": {twoGroups(1), true},
		// The restart of a target preserves the identifier.
		"the same session": {info("00023d000004"), false},
		// The kernel looks the registration up by its ACL and identifier, so only a
		// session on the target port that it was made through counts.
		"the same session, its group": {twoGroups(2), false},
		"logged out":                  {info(""), false},
		"no reservation":              {pr("res_holder", noHolder), false},
		"any session will do":         {pr("res_holder", strandedHolder), false},
		"SPC-2":                       {pr("res_holder", "SPC-2 Reservation: iSCSI Initiator: "+strandedInitiator), false},
		"holder unreadable":           {pr("res_holder", strandedHolder+",i,0x0002"), false},
		"write, all registrants":      {pr("res_pr_type", "SPC-3 Reservation Type: "+prTypes[prTypeWriteExclusiveAllReg]), false},
		"access, all registrants":     {pr("res_pr_type", "SPC-3 Reservation Type: "+prTypes[prTypeExclusiveAccessAllReg]), false},
		"type unreadable":             {pr("res_pr_type", ""), false},
		"port unreadable":             {pr("res_pr_holder_tg_port", ""), false},
		// The kernel shows the last active session of an ACL, so the one that
		// registered may be another path.
		"multipath":             {sessions(4), false},
		"fewer than are shown":  {sessions(0), false},
		"session count missing": {func(t *testing.T, _ *Config, m *Manager) { removeSessionCount(t, m) }, false},
		"session malformed": {func(t *testing.T, _ *Config, m *Manager) {
			err := stageAttr(m.fs, "LIO Session ID: 1   ISID: 0x00 02  TSIH: 1  SessionType: Normal",
				append(aclPath(strandedTargetIQN, 1, strandedInitiator), "info")...)
			if err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, m := stageStranded(t)
			tc.change(t, &cfg, m)
			got := m.StrandedReservations(cfg)
			if (len(got) == 1) != tc.stranded || len(got) > 1 {
				t.Fatalf("got %v, want stranded %v", got, tc.stranded)
			}
			for _, s := range got {
				for _, want := range []string{cfg.Backstores[0].Name, s.Holder, "00023d000004", s.SessionISID, s.Type} {
					if want == "" || !strings.Contains(s.String(), want) {
						t.Errorf("%q does not mention %q", s, want)
					}
				}
			}
		})
	}
}

func removeSessionCount(t *testing.T, m *Manager) string {
	t.Helper()
	count := m.fs.Path(append(targetPath(strandedTargetIQN), "fabric_statistics", "iscsi_instance", "sessions")...)
	if err := os.Remove(count); err != nil {
		t.Fatal(err)
	}
	return count
}

// TestChangeDuringStrandCheck: the holder can log in again, or the reservation can
// change hands, while the sessions are counted.
func TestChangeDuringStrandCheck(t *testing.T) {
	const active = "active, but nothing changed"
	for name, change := range map[string]func(t *testing.T, b Backstore, fs *configfs.FS){
		active: func(t *testing.T, _ Backstore, fs *configfs.FS) {
			info := append(aclPath(strandedTargetIQN, 1, strandedInitiator), "info")
			old, err := fs.ReadAttr(info...)
			if err == nil {
				err = stageAttr(fs, old+" 0x00000001   0x00000002", info...) // sequence numbers
			}
			if err != nil {
				t.Error(err)
			}
		},
		"session": func(t *testing.T, _ Backstore, fs *configfs.FS) {
			stageACL(t, fs.Root, strandedTargetIQN, 1, strandedInitiator, "00023d000004")
		},
		"holder": func(t *testing.T, b Backstore, fs *configfs.FS) {
			if err := stageAttr(fs, liveHolder(iqnB), append(b.objPath(), "pr", "res_holder")...); err != nil {
				t.Error(err)
			}
		},
		"holder's port": func(t *testing.T, b Backstore, fs *configfs.FS) {
			stageHolderPort(t, fs, b, strandedTargetIQN, 2)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, m := stageStranded(t)
			// A FIFO holds the reader at the session count until it is written.
			count := removeSessionCount(t, m)
			if err := syscall.Mkfifo(count, 0o644); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				f, err := os.OpenFile(count, os.O_WRONLY, 0)
				if err != nil {
					t.Error(err)
					return
				}
				defer f.Close()
				change(t, cfg.Backstores[0], m.fs)
				if _, err := f.WriteString("1\n"); err != nil {
					t.Error(err)
				}
			}()
			got := m.StrandedReservations(cfg)
			<-done
			if (len(got) == 1) != (name == active) {
				t.Errorf("reported %v", got)
			}
		})
	}
}
