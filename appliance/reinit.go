package appliance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/storage"
)

// Giving a copied appliance an identity of its own. [Coordinator.adoptIdentity]
// refuses to start one. This is a subcommand, not a REST endpoint: the network
// does not get to change identity, and the daemon is not running.

// ReinitOptions describes a re-initialisation.
type ReinitOptions struct {
	// Root is the data root, the directory holding appliance.json.
	Root string
	// TargetIQN is the new name. Empty derives one from this machine.
	TargetIQN string
	// Wipe sets every volume and snapshot aside instead of keeping them.
	Wipe bool
	// MachineIDPath overrides where the machine ID is read from. For tests.
	MachineIDPath string
	// LIO is the kernel target, which must not be serving any volume. Nil
	// leaves that unchecked.
	LIO *lio.Manager
	// Out receives a description of what was done.
	Out io.Writer
}

// Reinit gives a copied appliance a new target IQN, and every volume a new WWN.
// Both are needed: an initiator that sees one WWN on two appliances treats them
// as paths to one device, and writes to both. UUIDs stay, since no initiator
// sees them.
//
// The daemon must not be running, and the caller holds the host lock. Nor may
// the kernel still be serving the volumes, which stopping the daemon does not
// end.
func Reinit(opts ReinitOptions) (err error) {
	if opts.Root == "" {
		return errors.New("appliance: reinit needs a data root (-root)")
	}
	if opts.TargetIQN != "" && !lio.ValidTargetIQN(opts.TargetIQN) {
		return fmt.Errorf("appliance: target IQN %q is not usable (-iqn)", opts.TargetIQN)
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}

	if err := refuseLiveExports(opts.LIO); err != nil {
		return err
	}

	machineIDPath := opts.MachineIDPath
	if machineIDPath == "" {
		machineIDPath = DefaultMachineIDPath
	}
	machineID, err := readMachineID(machineIDPath)
	if err != nil {
		return fmt.Errorf("appliance: %w", err)
	}

	iqn := opts.TargetIQN
	if iqn == "" {
		if machineID == "" {
			return fmt.Errorf("appliance: no target IQN was given and none can be derived: "+
				"%s is absent or empty. Pass -iqn", machineIDPath)
		}
		iqn = DeriveTargetIQN(machineID)
	}

	store, err := storage.Open(opts.Root)
	if err != nil {
		return err
	}
	c := &Coordinator{
		store:  store,
		st:     db{Version: dbVersion, Exports: map[string]int{}},
		dbPath: filepath.Join(opts.Root, "appliance.json"),
	}
	existed, err := c.load()
	if err != nil {
		return err
	}
	if !existed && !opts.Wipe {
		dirs, err := store.ObjectDirs()
		if err != nil {
			return err
		}
		if len(dirs) > 0 {
			return c.lostRecords(len(dirs))
		}
	}
	ev := c.beginOp(context.Background(), eventTargetReinit,
		"root", opts.Root, "wipe", opts.Wipe)
	defer func() { ev.finish(err) }()

	was := c.st.MachineID
	if was == "" {
		was = "(none recorded)"
	}
	fmt.Fprintf(out, "re-initialising %s\n", c.dbPath)
	fmt.Fprintf(out, "  machine   %s -> %s\n", was, orNone(machineID))
	fmt.Fprintf(out, "  target    %s -> %s\n", orNone(c.st.TargetIQN), iqn)

	if opts.Wipe {
		fmt.Fprintf(out, "  volumes   %d record(s) dropped\n", len(c.st.Objects))
		c.st.Objects, c.st.Connections, c.st.Exports = nil, nil, map[string]int{}
	} else {
		remintWWNs(c, out)
	}

	// Portals belong to the machine, so the next start takes the flag's.
	if len(c.st.Portals) > 0 {
		fmt.Fprintf(out, "  portals   cleared (%d); the next start adopts -portals\n",
			len(c.st.Portals))
		c.st.Portals = nil
	}

	// So does the kernel's store of saved reservations. None of them applies
	// to the new WWNs.
	c.st.PRStore, c.st.Detached = "", nil
	c.st.TargetIQN, c.st.MachineID = iqn, machineID
	if err := c.persist(context.Background(), ev); err != nil {
		return fmt.Errorf("appliance: writing the re-initialised database: %w; run reinit again", err)
	}
	if opts.Wipe {
		if err := setObjectsAside(c.store, out); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "done. Start the appliance normally.\n")
	return nil
}

// refuseLiveExports refuses while the kernel holds any volume's backstore: an
// initiator could be writing to it.
func refuseLiveExports(m *lio.Manager) error {
	if m == nil {
		return nil
	}
	live, err := m.Discover()
	if errors.Is(err, lio.ErrNoLIOTree) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("appliance: cannot tell whether volumes are still being served: %w", err)
	}
	n := 0
	for _, b := range live.Backstores {
		if strings.HasPrefix(b.Name, backstoreName("")) {
			n++
		}
	}
	if n > 0 {
		return fmt.Errorf("appliance: the kernel is still serving %d volume(s), which stopping "+
			"applianced does not end. Either run lish clear, which removes every LIO target on "+
			"this host, or run systemctl disable applianced and reboot", n)
	}
	return nil
}

// remintWWNs gives every object a device identity of its own.
func remintWWNs(c *Coordinator, out io.Writer) {
	if len(c.st.Objects) == 0 {
		fmt.Fprintf(out, "  volumes   none to re-mint\n")
		return
	}
	for _, o := range c.st.Objects {
		_, o.WWN = newIdentity()
	}
	fmt.Fprintf(out, "  volumes   %d kept, each with a NEW wwn -- an initiator sees them as\n"+
		"            different devices from the ones on the appliance this was copied from\n",
		len(c.st.Objects))
}

// setObjectsAside sets every object's bytes aside. It comes after the empty
// records are saved: a record whose directory is gone is a volume lost, but the
// next start sets aside a directory that has no record.
func setObjectsAside(store *storage.Store, out io.Writer) error {
	dirs, err := store.ObjectDirs()
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if _, err := store.Quarantine(d); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "  volumes   %d directory(ies) set aside\n", len(dirs))
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
