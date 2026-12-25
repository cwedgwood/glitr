package appliance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/cwedgwood/glitr/applog"
)

// Identity: what this appliance is called, and which machine it was called that
// on.
//
// An appliance copied by cloning a disk has the same IQN and WWNs as its
// original. An initiator offered both does not report a conflict: it merges
// them, and writes land on either. So the machine is recorded, and a database
// that wakes up on another one is refused.

// IQNPrefix starts a generated target IQN: iqn.<date>.<reversed domain>: (RFC
// 3720). The machine ID follows it.
const IQNPrefix = "iqn.2026-01.dev.glitr:"

// DefaultMachineIDPath is where systemd records this installation's ID. Fresh
// clones share a hostname, and reading the DMI product UUID needs root. A clone
// gets a new machine ID if its file is emptied, which cloning procedures do.
const DefaultMachineIDPath = "/etc/machine-id"

// readMachineID returns the machine ID, or "" if the host has none, as a
// container or a host without systemd may not. Without one a clone can't be
// detected.
func readMachineID(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		// An empty file asks systemd for a new ID at the next boot.
		return "", nil
	}
	if !lowerHex(id, 32) {
		return "", fmt.Errorf("%s does not contain a machine ID (%q)", path, id)
	}
	return id, nil
}

// DeriveTargetIQN builds the target IQN for a machine. Every character of a
// machine ID is allowed in an IQN.
func DeriveTargetIQN(machineID string) string { return IQNPrefix + machineID }

// identityConflictError says that the database was made on another machine.
// Only an operator knows whether this is a clone, which needs a new identity,
// or a disk that was moved, which must keep its own.
type identityConflictError struct {
	Recorded string
	Actual   string
	DBPath   string
}

func (e *identityConflictError) Error() string {
	return fmt.Sprintf(
		"appliance: this database was created on machine %s but this machine is %s.\n"+
			"The disk has been cloned, or the OS reinstalled. Refusing to start: "+
			"serving with the recorded identity would put a second target with the same "+
			"IQN -- and volumes with the same WWNs -- on the fabric beside the original, "+
			"and an initiator merges those rather than reporting them.\n"+
			"Resolve it explicitly with one of:\n"+
			"  applianced reinit -root <root> -adopt   keep the volumes, take a new identity\n"+
			"                                          (every volume gets a new WWN, so this\n"+
			"                                          appliance cannot collide with the one\n"+
			"                                          it was cloned from)\n"+
			"  applianced reinit -root <root> -wipe    set the volumes aside and start empty\n"+
			"(database: %s)",
		e.Recorded, e.Actual, e.DBPath)
}

// adoptIdentity settles what this appliance is called, at startup:
//
//  1. A database made on another machine is refused.
//  2. A recorded IQN wins over the flag. Renaming a target destroys it,
//     with every session and every reservation, which are bound to its IQN
//     (linux v6.6 drivers/target/target_core_pr.c:949-953).
//  3. With none recorded, it is the flag's, or that of the target the kernel
//     is serving already, or one derived from the machine ID.
//
// Caller must hold c.mu.
func (c *Coordinator) adoptIdentity() error {
	actual, err := readMachineID(c.machineIDPath())
	if err != nil {
		return fmt.Errorf("appliance: %w", err)
	}

	if c.st.MachineID != "" && actual == "" {
		// A prepared clone looks like this until systemd writes its ID, and
		// recording the blank would let the next start adopt the new one.
		return fmt.Errorf("appliance: this database was created on machine %s but %s is "+
			"absent or empty, so this cannot be shown to be that machine. Refusing to start: "+
			"a clone would serve the original's IQN and WWNs. Restore the machine ID if this "+
			"is the same machine, otherwise run applianced reinit -root <root> with -adopt "+
			"or -wipe (database: %s)", c.st.MachineID, c.machineIDPath(), c.dbPath)
	}
	if c.st.MachineID != "" && c.st.MachineID != actual {
		return &identityConflictError{Recorded: c.st.MachineID, Actual: actual, DBPath: c.dbPath}
	}

	iqn := c.st.TargetIQN
	live := ""
	if iqn == "" && c.cfg.TargetIQN == "" {
		if live, err = c.liveTargetIQN(); err != nil {
			return err
		}
	}
	switch {
	case iqn != "":
		if c.cfg.TargetIQN != "" && c.cfg.TargetIQN != iqn {
			msg := fmt.Sprintf(
				"the -iqn flag says %s but the recorded target IQN is %s; the record wins. "+
					"The IQN is set once, when the appliance is initialised: renaming a target "+
					"destroys it and every reservation bound to it, so it is not something a "+
					"restart is allowed to do",
				c.cfg.TargetIQN, iqn)
			c.publish(context.Background(), func(h *Health) { h.IQNFlagIgnored = msg })
			applog.Notice(context.Background(), c.logger(), eventConfigIgnored, msg,
				"setting", "target_iqn",
				"flag_value", c.cfg.TargetIQN, "recorded_value", iqn)
		}
	case c.cfg.TargetIQN != "":
		iqn = c.cfg.TargetIQN
	case live != "":
		// An appliance that predates this field: initiators are logged in to
		// the target under this name.
		iqn = live
		applog.Notice(context.Background(), c.logger(), eventIdentityAdopted,
			"adopting the target already live in the kernel as this appliance's "+
				"recorded identity", "target_iqn", iqn, "source", "kernel")
	case actual != "":
		iqn = DeriveTargetIQN(actual)
	default:
		return fmt.Errorf("appliance: no target IQN was given and none can be derived: "+
			"%s is absent or empty, so there is nothing unique to this machine to build "+
			"one from. Pass -iqn explicitly", c.machineIDPath())
	}

	if c.st.TargetIQN == iqn && c.st.MachineID == actual {
		c.cfg.TargetIQN = iqn
		return nil
	}
	c.st.TargetIQN, c.st.MachineID = iqn, actual
	c.cfg.TargetIQN = iqn
	if err := c.persist(context.Background(), nil); err != nil {
		return fmt.Errorf("appliance: recording the target identity: %w", err)
	}
	if actual == "" {
		applog.Warn(context.Background(), c.logger(), eventIdentityNoMachineID,
			"no machine ID, so a cloned copy of this database cannot be detected",
			"machine_id_path", c.machineIDPath(), "target_iqn", iqn)
	}
	return nil
}

// liveTargetIQN is the IQN of the target this host is already serving, or "" if
// there is none. With more than one, something else is managing LIO too, and
// which is the appliance's is not known.
func (c *Coordinator) liveTargetIQN() (string, error) {
	if c.lio == nil {
		return "", nil
	}
	live, err := c.lio.Discover()
	if err != nil {
		return "", fmt.Errorf("appliance: no target IQN is recorded, and looking for one "+
			"already being served failed: %w", err)
	}
	switch len(live.Targets) {
	case 0:
		return "", nil
	case 1:
		return live.Targets[0].IQN, nil
	}
	return "", fmt.Errorf("appliance: no target IQN is recorded and the kernel is serving %d "+
		"targets, so which one is this appliance's is not known. Pass -iqn", len(live.Targets))
}

func (c *Coordinator) machineIDPath() string {
	if c.cfg.MachineIDPath != "" {
		return c.cfg.MachineIDPath
	}
	return DefaultMachineIDPath
}
