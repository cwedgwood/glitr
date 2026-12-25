// Command lish is an interactive shell and example program for the glitr/lio
// declarative library. It drives a live kernel LIO target -- create, map,
// save, restore, clear -- to show what building on that library looks like.
// It is a worked example, not a full administration tool.
//
// It has four modes:
//
//	lish                       interactive shell over the live LIO tree
//	lish <path> <verb> [args]  single-command mode (e.g. lish /backstores/fileio ls)
//	lish save|restore|clear    whole-config JSON persistence
//	lish apply|discover|validate  JSON in/out for scripting
//
// Mutating verbs take a host-wide advisory lock, so lish will refuse to write
// the kernel LIO tree while another writer holds it.
//
// Nothing here creates a backstore while the directory where the kernel saves
// reservations is missing, or makes that directory: what holds it may not be mounted,
// and an empty one says that nothing was reserved. On a new host, where no volume had
// a reservation, make it by hand, with target_core_mod loaded:
//
//	mkdir -p "$(cat /sys/kernel/config/target/dbroot)/pr"
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
	"github.com/cwedgwood/glitr/lish"
	"github.com/cwedgwood/glitr/saveconfig"
)

func main() {
	if err := run(lio.New(configfs.Default()), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "lish:", err)
		os.Exit(1)
	}
}

func run(m *lio.Manager, args []string) error {
	m.SetSavedReservations(savedReservations(m))
	lockPath := lish.DefaultLockPath
	if v := os.Getenv("GLITR_LOCK"); v != "" {
		lockPath = v
	}
	lock := lish.NewLock(lockPath)

	if len(args) == 0 {
		return repl(m, lock)
	}

	switch args[0] {
	case "discover", "apply", "validate":
		if len(args) > 1 {
			return fmt.Errorf("%s doesn't take %q", args[0], args[1:])
		}
	}
	switch args[0] {
	case "discover":
		cfg, err := m.Discover()
		if err != nil {
			return err
		}
		return emitJSON(cfg)
	case "tree", "ls", "info", "get", "save", "restore", "clear":
		return lish.NewShell(m, os.Stdout, lock).ExecArgs(args)
	case "apply":
		return applyJSON(m, lock)
	case "validate":
		if _, err := saveconfig.Read(os.Stdin); err != nil {
			return fmt.Errorf("stdin: %w", err)
		}
		fmt.Println("ok")
		return nil
	default:
		// single-command mode: lish <path> <verb> [args...]
		return oneShot(m, lock, args)
	}
}

// savedReservations supplies what was reserved on a backstore that is about to be
// created. Without it, a restore would let in an initiator that was fenced off. The
// directory is looked up on use, as commands that create nothing need no LIO tree.
func savedReservations(m *lio.Manager) func(lio.Backstore) (lio.SavedReservations, error) {
	return func(b lio.Backstore) (lio.SavedReservations, error) {
		dbRoot, err := m.DBRoot()
		if err != nil {
			return lio.SavedReservations{}, err
		}
		return lio.ReadSavedReservations(dbRoot, b.WWN)
	}
}

// repl runs the interactive shell.
func repl(m *lio.Manager, lock *lish.Lock) error {
	sh := lish.NewShell(m, os.Stdout, lock)
	in := bufio.NewScanner(os.Stdin)
	fmt.Print(sh.Prompt())
	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line != "" {
			if err := sh.Exec(line); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
			}
		}
		if sh.Done() {
			return nil
		}
		fmt.Print(sh.Prompt())
	}
	fmt.Println()
	return in.Err()
}

// oneShot resolves a path, then runs one verb there: lish <path> <verb> ...
func oneShot(m *lio.Manager, lock *lish.Lock, args []string) error {
	sh := lish.NewShell(m, os.Stdout, lock)
	if err := sh.ExecArgs([]string{"cd", args[0]}); err != nil {
		return err
	}
	if len(args) == 1 {
		return sh.Exec("ls")
	}
	return sh.ExecArgs(args[1:])
}

func applyJSON(m *lio.Manager, lock *lish.Lock) error {
	if err := lock.Acquire(); err != nil {
		return err
	}
	defer lock.Release()
	cfg, err := saveconfig.Read(os.Stdin)
	if err != nil {
		return fmt.Errorf("stdin: %w", err)
	}
	rep, err := m.Sync(cfg)
	return lish.PrintReport(os.Stdout, "applied", rep, err)
}

func emitJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
