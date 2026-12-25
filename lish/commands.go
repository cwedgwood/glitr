package lish

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/saveconfig"
)

// --- create ---------------------------------------------------------------

func (s *Shell) cmdCreate(args []string) error {
	switch s.cwd.kind {
	case kBSType:
		// create <name> <dev> [size-bytes] [wwn=<serial>]
		serial, given := "", false
		if n := len(args); n > 0 {
			if serial, given = strings.CutPrefix(args[n-1], "wwn="); given {
				args = args[:n-1]
			}
		}
		if len(args) < 2 || len(args) > 3 {
			return fmt.Errorf("usage: create <name> <dev> [size-bytes] [wwn=<serial>]")
		}
		b := lio.Backstore{Type: s.cwd.btype, Name: args[0], WWN: serial,
			// Without it, one host that registers without APTPL erases what was
			// saved for all of them, and a restart lets a fenced one write.
			Attributes: map[string]string{"force_pr_aptpl": "1"}}
		var err error
		// It is saved and applied again from other working directories.
		if b.Dev, err = filepath.Abs(args[1]); err != nil {
			return err
		}
		if len(args) == 3 {
			if b.Size, err = strconv.ParseInt(args[2], 10, 64); err != nil {
				return fmt.Errorf("bad size %q: %w", args[2], err)
			}
		}
		if !given {
			b.WWN = newSerial()
		}
		return s.mutate(func(cfg *lio.Config) error {
			b.HBA = freeHBA(cfg)
			live := cfg.Backstores
			cfg.Backstores = append(cfg.Backstores, b)
			if cfg.Validate() != nil {
				return nil // Sync refuses it
			}
			if err := refuseServed(b, live); err != nil {
				return err
			}
			return s.prepareSavedDir(b)
		})
	case kISCSI:
		// create <iqn>  → target with an enabled tpg1
		if len(args) != 1 {
			return fmt.Errorf("usage: create <iqn>")
		}
		iqn := args[0]
		return s.mutate(func(cfg *lio.Config) error {
			cfg.Targets = append(cfg.Targets, lio.Target{
				IQN:  iqn,
				TPGs: []lio.TPG{{Tag: 1, Enable: true}},
			})
			return nil
		})
	case kLUNs:
		// create <index> <backstore>
		if len(args) != 2 {
			return fmt.Errorf("usage: create <index> <backstore>")
		}
		idx, err := strconv.Atoi(args[0])
		if err != nil {
			return fmt.Errorf("bad LUN index %q: %w", args[0], err)
		}
		bs := args[1]
		return s.editTPG(func(g *lio.TPG) error {
			g.LUNs = append(g.LUNs, lio.LUN{Index: idx, Backstore: bs})
			return nil
		})
	case kACLs:
		// create <initiator-iqn>
		if len(args) != 1 {
			return fmt.Errorf("usage: create <initiator-iqn>")
		}
		iqn := args[0]
		return s.editTPG(func(g *lio.TPG) error {
			g.ACLs = append(g.ACLs, lio.ACL{InitiatorIQN: iqn})
			return nil
		})
	case kPortals:
		// create <ip>[:port] | <ip> [port]
		np, err := parsePortal(args)
		if err != nil {
			return err
		}
		return s.editTPG(func(g *lio.TPG) error {
			g.Portals = append(g.Portals, np)
			return nil
		})
	}
	return fmt.Errorf("cannot create under %s", s.pathOf(s.cwd))
}

// refuseServed refuses a file or device that a live backstore serves, by whatever name:
// a reservation on one of them would not stop writes through the other.
func refuseServed(b lio.Backstore, live []lio.Backstore) error {
	fi, err := os.Stat(b.Dev)
	if err != nil {
		return err
	}
	for _, l := range live {
		served, err := os.Stat(l.Dev)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("backstore %s: %w", l.Name, err)
		}
		if os.SameFile(fi, served) {
			return fmt.Errorf("backstore %s/%s already serves %q, as %q: initiators would see a "+
				"second disk, whose reservations don't protect the first", l.Type, l.Name, b.Dev, l.Dev)
		}
	}
	return nil
}

// prepareSavedDir has what the kernel saves of b's reservations survive a crash. It
// refuses a missing directory, whatever b is: what holds it may not be mounted, and
// an empty one would tell the next restore that nothing was reserved on any volume.
func (s *Shell) prepareSavedDir(b lio.Backstore) error {
	dbRoot, err := s.m.DBRoot()
	if err != nil {
		return err
	}
	// First, as PrepareSavedDir would make it.
	if _, err := lio.ReadSavedReservations(dbRoot, b.WWN); err != nil {
		return err
	}
	err = lio.PrepareSavedDir(dbRoot)
	if errors.Is(err, lio.ErrNotSynchronous) {
		s.printf("WARNING: %v. A crash of this host can undo a reservation change that an "+
			"initiator was told had succeeded\n", err)
		return nil
	}
	return err
}

// --- delete ---------------------------------------------------------------

func (s *Shell) cmdDelete(args []string) error {
	switch s.cwd.kind {
	case kBackstore, kTarget, kLUN, kACL, kMappedLUN, kPortal:
		if len(args) > 0 {
			return fmt.Errorf("delete doesn't take %q here: it deletes %s", args, s.pathOf(s.cwd))
		}
	}
	switch s.cwd.kind {
	case kBSType:
		if len(args) != 1 {
			return fmt.Errorf("usage: delete <name>")
		}
		return s.deleteBackstore(s.cwd.btype, args[0])
	case kBackstore:
		if err := s.deleteBackstore(s.cwd.btype, s.cwd.name); err != nil {
			return err
		}
		s.cwd, _ = s.parentOf(s.cwd)
		return nil
	case kTarget:
		iqn := s.cwd.iqn
		if err := s.mutate(func(cfg *lio.Config) error {
			i := targetIdx(cfg, iqn)
			if i < 0 {
				return fmt.Errorf("no such target %q", iqn)
			}
			cfg.Targets = append(cfg.Targets[:i], cfg.Targets[i+1:]...)
			return nil
		}); err != nil {
			return err
		}
		s.cwd, _ = s.parentOf(s.cwd)
		return nil
	case kLUNs:
		if len(args) != 1 {
			return fmt.Errorf("usage: delete <index>")
		}
		idx, err := strconv.Atoi(args[0])
		if err != nil {
			return fmt.Errorf("bad index %q: %w", args[0], err)
		}
		return s.editTPG(func(g *lio.TPG) error {
			for i, l := range g.LUNs {
				if l.Index == idx {
					g.LUNs = append(g.LUNs[:i], g.LUNs[i+1:]...)
					return nil
				}
			}
			return fmt.Errorf("no such lun%d", idx)
		})
	case kLUN:
		idx := s.cwd.index
		if err := s.editTPG(func(g *lio.TPG) error {
			for i, l := range g.LUNs {
				if l.Index == idx {
					g.LUNs = append(g.LUNs[:i], g.LUNs[i+1:]...)
					return nil
				}
			}
			return fmt.Errorf("no such lun%d", idx)
		}); err != nil {
			return err
		}
		s.cwd, _ = s.parentOf(s.cwd)
		return nil
	case kACLs:
		if len(args) != 1 {
			return fmt.Errorf("usage: delete <initiator-iqn>")
		}
		return s.deleteACL(args[0])
	case kACL:
		if err := s.deleteACL(s.cwd.initiator); err != nil {
			return err
		}
		s.cwd, _ = s.parentOf(s.cwd)
		return nil
	case kMappedLUN:
		return s.cmdUnmapIndex(s.cwd.initiator, s.cwd.index, true)
	case kPortals:
		p, err := parsePortal(args)
		if err != nil {
			return err
		}
		return s.deletePortal(p)
	case kPortal:
		if err := s.deletePortal(s.cwd.portal); err != nil {
			return err
		}
		s.cwd, _ = s.parentOf(s.cwd)
		return nil
	}
	return fmt.Errorf("cannot delete at %s", s.pathOf(s.cwd))
}

func (s *Shell) deleteBackstore(bt lio.BackstoreType, name string) error {
	return s.mutate(func(cfg *lio.Config) error {
		for i, b := range cfg.Backstores {
			if b.Type == bt && b.Name == name {
				cfg.Backstores = append(cfg.Backstores[:i], cfg.Backstores[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("no such %s backstore %q", bt, name)
	})
}

func (s *Shell) deleteACL(iqn string) error {
	return s.editTPG(func(g *lio.TPG) error {
		for i, a := range g.ACLs {
			if a.InitiatorIQN == iqn {
				g.ACLs = append(g.ACLs[:i], g.ACLs[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("no such acl %q", iqn)
	})
}

func (s *Shell) deletePortal(p lio.Portal) error {
	return s.editTPG(func(g *lio.TPG) error {
		for i, pt := range g.Portals {
			if pt == p {
				g.Portals = append(g.Portals[:i], g.Portals[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("no such portal %s", p)
	})
}

// --- set / enable / map ---------------------------------------------------

func (s *Shell) cmdSet(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: set <attr> <value>")
	}
	attr, val := args[0], args[1]
	if val == "" { // to lio that means "leave it as it is"
		return fmt.Errorf("%s can't be set to nothing", attr)
	}
	switch s.cwd.kind {
	case kBackstore:
		name, bt := s.cwd.name, s.cwd.btype
		return s.mutate(func(cfg *lio.Config) error {
			b := findBackstore(cfg, bt, name)
			if b == nil {
				return fmt.Errorf("no such backstore %q", name)
			}
			switch attr {
			case "wwn":
				b.WWN = val
			case "vendor_id":
				b.VendorID = val
			case "product_id":
				b.ProductID = val
			case "revision":
				b.Revision = val
			default:
				// Only what was discovered would be saved and restored.
				if _, ok := b.Attributes[attr]; !ok {
					known := append([]string{"wwn", "vendor_id", "product_id", "revision"}, sortedKeys(b.Attributes)...)
					return fmt.Errorf("unknown backstore attr %q (%s)", attr, strings.Join(known, "|"))
				}
				b.Attributes[attr] = val
			}
			return nil
		})
	case kTPG:
		if !slices.Contains(lio.DiscoveredTPGAttrs(), attr) {
			s.printf("WARNING: %s is not an attribute that Discover reads, so `save` omits it "+
				"and a restore doesn't bring it back\n", attr)
		}
		return s.editTPG(func(g *lio.TPG) error {
			if g.Attributes == nil {
				g.Attributes = map[string]string{}
			}
			g.Attributes[attr] = val
			return nil
		})
	}
	return fmt.Errorf("cannot set at %s", s.pathOf(s.cwd))
}

func (s *Shell) cmdEnable(on bool) error {
	if s.cwd.kind != kTPG {
		return fmt.Errorf("enable/disable only apply to a tpg")
	}
	return s.editTPG(func(g *lio.TPG) error { g.Enable = on; return nil })
}

func (s *Shell) cmdMap(args []string) error {
	if s.cwd.kind != kACL {
		return fmt.Errorf("map only applies to an acl")
	}
	ml, err := parseMappedLUN(args)
	if err != nil {
		return err
	}
	iqn := s.cwd.initiator
	return s.editACL(iqn, func(a *lio.ACL) error {
		a.MappedLUNs = append(a.MappedLUNs, ml)
		return nil
	})
}

// parseMappedLUN reads the operands of map. An unrecognised mode is an error:
// taking it as "writable" would give away the write access a mistyped "ro" was
// meant to withhold.
func parseMappedLUN(args []string) (lio.MappedLUN, error) {
	var ml lio.MappedLUN
	if len(args) < 2 || len(args) > 3 {
		return ml, fmt.Errorf("usage: map <mapped-lun> <tpg-lun> [ro|rw]")
	}
	var err error
	if ml.Index, err = strconv.Atoi(args[0]); err != nil {
		return ml, fmt.Errorf("bad mapped-lun %q: %w", args[0], err)
	}
	if ml.TPGLUN, err = strconv.Atoi(args[1]); err != nil {
		return ml, fmt.Errorf("bad tpg-lun %q: %w", args[1], err)
	}
	if len(args) == 3 {
		switch args[2] {
		case "ro", "1", "true":
			ml.WriteProtect = true
		case "rw", "0", "false":
		default:
			return ml, fmt.Errorf("bad mode %q: want ro or rw", args[2])
		}
	}
	return ml, nil
}

func (s *Shell) cmdUnmap(args []string) error {
	if s.cwd.kind != kACL {
		return fmt.Errorf("unmap only applies to an acl")
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: unmap <mapped-lun>")
	}
	ml, err := strconv.Atoi(args[0])
	if err != nil {
		return fmt.Errorf("bad mapped-lun %q: %w", args[0], err)
	}
	return s.cmdUnmapIndex(s.cwd.initiator, ml, false)
}

func (s *Shell) cmdUnmapIndex(iqn string, ml int, cdUp bool) error {
	if err := s.editACL(iqn, func(a *lio.ACL) error {
		for i, m := range a.MappedLUNs {
			if m.Index == ml {
				a.MappedLUNs = append(a.MappedLUNs[:i], a.MappedLUNs[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("no such mapped_lun%d", ml)
	}); err != nil {
		return err
	}
	if cdUp {
		s.cwd, _ = s.parentOf(s.cwd)
	}
	return nil
}

// --- info / get -----------------------------------------------------------

func (s *Shell) cmdInfo(args []string) error {
	n := s.cwd
	if len(args) > 0 {
		r, err := s.resolve(args[0])
		if err != nil {
			return err
		}
		n = r
	}
	cfg, err := s.config()
	if err != nil {
		return err
	}
	switch n.kind {
	case kBackstore:
		b := findBackstore(&cfg, n.btype, n.name)
		if b == nil {
			return fmt.Errorf("no such backstore %q", n.name)
		}
		s.printf("name:       %s\n", b.Name)
		s.printf("type:       %s\n", b.Type)
		s.printf("dev:        %s\n", b.Dev)
		s.printf("size:       %d\n", b.Size)
		s.printf("wwn:        %s\n", b.WWN)
		if w := wwidOf(b.WWN); w != "" {
			s.printf("wwid:       %s (with the kernel's default company_id)\n", w)
		}
		if b.VendorID != "" {
			s.printf("vendor_id:  %s\n", b.VendorID)
		}
		if b.ProductID != "" {
			s.printf("product_id: %s\n", b.ProductID)
		}
		if b.Revision != "" {
			s.printf("revision:   %s\n", b.Revision)
		}
		for _, k := range sortedKeys(b.Attributes) {
			s.printf("attr %s: %s\n", k, b.Attributes[k])
		}
	case kTPG:
		for _, g := range tpgOf(cfg, n.iqn, n.tag) {
			s.printf("tpg:      %d\n", g.Tag)
			s.printf("enabled:  %t\n", g.Enable)
			s.printf("portals:  %d\n", len(g.Portals))
			s.printf("luns:     %d\n", len(g.LUNs))
			s.printf("acls:     %d\n", len(g.ACLs))
			for _, k := range sortedKeys(g.Attributes) {
				s.printf("attr %s: %s\n", k, g.Attributes[k])
			}
		}
	default:
		s.printf("%s%s\n", n.name, summarySuffix(n.summary(s)))
	}
	return nil
}

func (s *Shell) cmdGet(args []string) error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	switch s.cwd.kind {
	case kBackstore:
		b := findBackstore(&cfg, s.cwd.btype, s.cwd.name)
		if b == nil {
			return fmt.Errorf("no such backstore %q", s.cwd.name)
		}
		got := map[string]string{
			"wwn": b.WWN, "vendor_id": b.VendorID,
			"product_id": b.ProductID, "revision": b.Revision,
		}
		maps.Copy(got, b.Attributes)
		return s.printMap(got, args)
	case kTPG:
		for _, g := range tpgOf(cfg, s.cwd.iqn, s.cwd.tag) {
			return s.printMap(g.Attributes, args)
		}
	}
	return fmt.Errorf("cannot get at %s", s.pathOf(s.cwd))
}

func (s *Shell) printMap(m map[string]string, want []string) error {
	if len(want) > 0 {
		for _, k := range want {
			s.printf("%s=%s\n", k, m[k])
		}
		return nil
	}
	for _, k := range sortedKeys(m) {
		s.printf("%s=%s\n", k, m[k])
	}
	return nil
}

func (s *Shell) cmdHelp() error {
	s.printf(`navigation: ls [path]  tree [path]  cd [path]  pwd  info [path]  get [attr...]
globals:    saveconfig [file]  restoreconfig [file]  clearconfig (from /)  help  exit
  (tree = recursive dump from here; 'lish discover' dumps the whole config as JSON)
contextual verbs by location:
  /backstores/<type>   create <name> <dev> [size] [wwn=<serial>] | delete <name>
  <backstore>          set wwn|vendor_id|product_id|revision|<attr> <v> | info
  /iscsi               create <iqn> | (cd <iqn>) delete
  <tpg>                enable | disable | set <attr> <v> | info
  <tpg>/luns           create <index> <backstore> | delete <index>
  <tpg>/acls           create <iqn> | delete <iqn>
  <acl>                map <mapped-lun> <tpg-lun> [ro|rw] | unmap <mapped-lun>
  <tpg>/portals        create <ip> [port] | delete <ip> [port]
creating a backstore needs the directory where the kernel saves reservations. If it is
missing, mount what holds it. Only if no volume had a reservation, as on a new host, make it:
  mkdir -p "$(cat /sys/kernel/config/target/dbroot)/pr"
taking away the mapping of the host that holds a reservation (unmap, or delete its acl or
lun) can end the reservation: the other hosts can then write. The kernel's saved file still
lists an unmapped host, so if it is mapped again as it was, a restore after a restart or a
clear can register it again, even if it hasn't registered since.
`)
	return nil
}

// --- persistence globals --------------------------------------------------

func (s *Shell) cmdSave(args []string) error {
	path := saveconfig.DefaultPath
	if len(args) > 0 {
		path = args[0]
	}
	if err := saveconfig.Save(s.m, path); err != nil {
		return err
	}
	s.printf("saved to %s\n", path)
	return nil
}

func (s *Shell) cmdRestore(args []string) error {
	path := saveconfig.DefaultPath
	if len(args) > 0 {
		path = args[0]
	}
	rep, err := saveconfig.Restore(s.m, path)
	s.invalidate()
	return PrintReport(s.out, "restored from "+path, rep, err)
}

// cmdClear removes every export on the host. A path, typed after it or as the
// current location, looks like a limit on that, so refuse rather than ignore it.
func (s *Shell) cmdClear(args []string) error {
	if len(args) > 0 || s.cwd.kind != kRoot {
		return errors.New("clear removes everything, not one path: run it from / without arguments")
	}
	rep, err := s.m.Clear()
	s.invalidate()
	return PrintReport(s.out, "cleared", rep, err)
}

// --- edit helpers ---------------------------------------------------------

// editTPG mutates the TPG identified by the current node's (iqn,tag).
func (s *Shell) editTPG(fn func(g *lio.TPG) error) error {
	iqn, tag := s.cwd.iqn, s.cwd.tag
	return s.mutate(func(cfg *lio.Config) error {
		ti := targetIdx(cfg, iqn)
		if ti < 0 {
			return fmt.Errorf("no such target %q", iqn)
		}
		for gi := range cfg.Targets[ti].TPGs {
			if cfg.Targets[ti].TPGs[gi].Tag == tag {
				return fn(&cfg.Targets[ti].TPGs[gi])
			}
		}
		return fmt.Errorf("no such tpg%d", tag)
	})
}

// editACL mutates the ACL identified by iqn within the current node's TPG.
func (s *Shell) editACL(initiator string, fn func(a *lio.ACL) error) error {
	return s.editTPG(func(g *lio.TPG) error {
		for i := range g.ACLs {
			if g.ACLs[i].InitiatorIQN == initiator {
				return fn(&g.ACLs[i])
			}
		}
		return fmt.Errorf("no such acl %q", initiator)
	})
}

// --- pure helpers ---------------------------------------------------------

// newSerial returns a random serial, as the kernel doesn't make one up. Initiators
// take backstores with equal serials for one disk, and saved reservations go by it.
func newSerial() string {
	var serial [8]byte
	rand.Read(serial[:]) // never fails
	return hex.EncodeToString(serial[:])
}

func freeHBA(cfg *lio.Config) int {
	used := map[int]bool{}
	for _, b := range cfg.Backstores {
		used[b.HBA] = true
	}
	for i := 0; ; i++ {
		if !used[i] {
			return i
		}
	}
}

func targetIdx(cfg *lio.Config, iqn string) int {
	for i, t := range cfg.Targets {
		if t.IQN == iqn {
			return i
		}
	}
	return -1
}

func findBackstore(cfg *lio.Config, bt lio.BackstoreType, name string) *lio.Backstore {
	for i := range cfg.Backstores {
		if cfg.Backstores[i].Type == bt && cfg.Backstores[i].Name == name {
			return &cfg.Backstores[i]
		}
	}
	return nil
}

// wwidOf renders the initiator-visible NAA wwid for a 16-hex wwn, or "" if the
// wwn is not the expected width (kernel-assigned values are still 16 hex). It
// assumes the backstore's wwn/company_id is still the kernel's default, 001405.
func wwidOf(wwn string) string {
	if len(wwn) != 16 {
		return ""
	}
	return "0x6001405" + wwn + "000000000"
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

func summarySuffix(s string) string {
	if s == "" {
		return ""
	}
	return " " + s
}

// parsePort converts operator input to a port, refusing anything a port
// cannot be.
//
// strconv.Atoi returns an int and this used to narrow it with uint16(...),
// which TRUNCATES: "70000" became 4464, so the shell would quietly create a
// portal on a port nobody asked for. lio.Portal.Port was made a uint16
// precisely so that value is unrepresentable, and a mechanical uint16(...) at
// the parse boundary put the bug straight back at the one place untrusted
// input arrives. Found by CodeQL on its first run against the public repo.
func parsePort(s string) (uint16, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("bad port %q: must be 0-65535", s)
	}
	return uint16(n), nil
}
