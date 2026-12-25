// Package lish is an interactive shell over the declarative lio library: it
// navigates the live LIO tree and edits it, plus save, restore and clear.
//
// It is a worked example rather than a product. A full administration tool
// would want far more than this -- lish exists to exercise the library below
// it against a live kernel and to show what using that library looks like.
// Read it for the pattern; run it to poke at a real target.
//
// The pattern is worth stating, because it is the whole point of a
// declarative library. Every create, delete and set discovers the live
// configuration, edits that value in memory, and calls lio.Manager.Sync to
// make the kernel match. Nothing writes configfs directly and no command
// tracks what it changed: the kernel converges to the edited state, or Sync
// reports why it could not.
//
// That has a consequence worth understanding before building anything the
// same way. Because each edit re-Syncs the whole discovered configuration,
// fidelity depends entirely on Discover capturing every property that is
// managed -- anything Discover omits is absent from the edited value, and the
// next Sync prunes it. The library discovers a curated set of attributes for
// exactly this reason.
//
// Mutating verbs take a host-wide advisory lock (see Lock) so that only one
// writer touches the kernel tree at a time. Read-only verbs do not lock.
package lish

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/cwedgwood/glitr/lio"
)

// Shell is an interactive/one-shot session over the live LIO tree. It caches
// a discovered configuration for the duration of a single command and
// invalidates it after every mutation.
type Shell struct {
	m    *lio.Manager
	out  io.Writer
	lock *Lock // host-wide mutation interlock (may be nil to disable)

	cwd    *Node
	cached *lio.Config
	done   bool
}

// NewShell returns a shell rooted at "/" driving manager m. Output is written
// to out; lock (may be nil) guards mutating verbs. m has to have saved reservations
// (lio.Manager.SetSavedReservations), or a backstore that comes back, by restore or
// by create with the serial it had, comes back without its reservation.
func NewShell(m *lio.Manager, out io.Writer, lock *Lock) *Shell {
	return &Shell{m: m, out: out, lock: lock, cwd: rootNode()}
}

// config returns the live configuration, discovering it at most once per
// command cycle.
func (s *Shell) config() (lio.Config, error) {
	if s.cached != nil {
		return *s.cached, nil
	}
	cfg, err := s.m.Discover()
	if err != nil {
		return lio.Config{}, err
	}
	s.cached = &cfg
	return cfg, nil
}

// invalidate drops the cached configuration (call after any mutation).
func (s *Shell) invalidate() { s.cached = nil }

func (s *Shell) printf(format string, a ...any) { fmt.Fprintf(s.out, format, a...) }

// Prompt is the interactive prompt string for the current location.
func (s *Shell) Prompt() string { return "lish " + s.pathOf(s.cwd) + "> " }

// Done reports whether the session was ended (exit/quit).
func (s *Shell) Done() bool { return s.done }

// Exec runs a single command line, split at white space, and returns any error
// (which the caller prints; it is not fatal to an interactive session).
func (s *Shell) Exec(line string) error { return s.ExecArgs(strings.Fields(line)) }

// ExecArgs is Exec for a command that is already split, whose arguments may have
// spaces in them.
func (s *Shell) ExecArgs(args []string) error {
	s.invalidate() // each command sees fresh kernel state
	if len(args) == 0 {
		return nil
	}
	cmd, args := args[0], args[1:]
	if verbMutates(cmd) {
		return s.withLock(func() error { return s.dispatch(cmd, args) })
	}
	return s.dispatch(cmd, args)
}

// maxOperands limits the verbs that don't check their operands themselves. One that
// is ignored may have been meant to say which file, or how much to delete.
var maxOperands = map[string]int{
	"ls": 1, "tree": 1, "cd": 1, "info": 1, "pwd": 0, "help": 0, "?": 0, "exit": 0, "quit": 0,
	"save": 1, "saveconfig": 1, "restore": 1, "restoreconfig": 1, "enable": 0, "disable": 0,
}

// dispatch routes a verb. It takes no view on locking -- see ExecArgs.
func (s *Shell) dispatch(cmd string, args []string) error {
	if n, ok := maxOperands[cmd]; ok && len(args) > n {
		return fmt.Errorf("%s doesn't take %q", cmd, args[n:])
	}
	switch cmd {
	case "ls":
		return s.cmdLs(args)
	case "tree":
		return s.cmdTree(args)
	case "cd":
		return s.cmdCd(args)
	case "pwd":
		s.printf("%s\n", s.pathOf(s.cwd))
		return nil
	case "help", "?":
		return s.cmdHelp()
	case "exit", "quit":
		s.done = true
		return nil
	case "info":
		return s.cmdInfo(args)
	case "get":
		return s.cmdGet(args)
	case "saveconfig", "save":
		return s.cmdSave(args)
	case "restoreconfig", "restore":
		return s.cmdRestore(args)
	case "clearconfig", "clear":
		return s.cmdClear(args)
	default:
		// Contextual, node-specific mutating verbs.
		return s.cmdContextual(cmd, args)
	}
}

// verbMutates reports whether a verb changes kernel state and therefore needs the
// host-wide writer lock. The read-only verbs are listed and all others mutate, so a
// new one that is missing here is locked needlessly, not left to race an appliance.
//
// save only reads configfs and writes a file elsewhere. applianced holds the lock for
// as long as it runs, and saving must work then. If another writer is part way through
// a change, the file can have half of it.
func verbMutates(verb string) bool {
	switch verb {
	case "ls", "tree", "cd", "pwd", "help", "?", "exit", "quit",
		"info", "get", "save", "saveconfig":
		return false
	}
	return true
}

// withLock runs fn while holding the host-wide mutation lock (if configured).
func (s *Shell) withLock(fn func() error) error {
	if s.lock == nil {
		return fn()
	}
	if err := s.lock.Acquire(); err != nil {
		return err
	}
	defer s.lock.Release()
	return fn()
}

// --- navigation -----------------------------------------------------------

func (s *Shell) cmdLs(args []string) error {
	base := s.cwd
	if len(args) > 0 {
		n, err := s.resolve(args[0])
		if err != nil {
			return err
		}
		base = n
	}
	kids, err := base.children(s)
	if err != nil {
		return err
	}
	if len(kids) == 0 {
		return nil
	}
	slices.SortFunc(kids, func(a, b *Node) int { return strings.Compare(a.name, b.name) })
	for _, k := range kids {
		if sum := k.summary(s); sum != "" {
			s.printf("%s %s\n", k.name, sum)
		} else {
			s.printf("%s\n", k.name)
		}
	}
	return nil
}

func (s *Shell) cmdCd(args []string) error {
	if len(args) == 0 {
		s.cwd = rootNode()
		return nil
	}
	n, err := s.resolve(args[0])
	if err != nil {
		return err
	}
	s.cwd = n
	return nil
}

// cmdTree recursively prints the subtree rooted at the current node (or the
// given path) with summaries — the human-readable "dump the world" view. A
// single command cycle shares one discovered config (see config()).
func (s *Shell) cmdTree(args []string) error {
	base := s.cwd
	if len(args) > 0 {
		n, err := s.resolve(args[0])
		if err != nil {
			return err
		}
		base = n
	}
	label := base.name
	if base.kind == kRoot {
		label = "/"
	}
	s.printf("%s%s\n", label, summarySuffix(base.summary(s)))
	return s.treeChildren(base, "")
}

func (s *Shell) treeChildren(n *Node, indent string) error {
	kids, err := n.children(s)
	if err != nil {
		return err
	}
	slices.SortFunc(kids, func(a, b *Node) int { return strings.Compare(a.name, b.name) })
	for i, k := range kids {
		branch, cont := "├─ ", "│  "
		if i == len(kids)-1 {
			branch, cont = "└─ ", "   "
		}
		s.printf("%s%s%s%s\n", indent, branch, k.name, summarySuffix(k.summary(s)))
		if err := s.treeChildren(k, indent+cont); err != nil {
			return err
		}
	}
	return nil
}

// resolve walks a "/"-separated path (absolute or relative, with "..") to a
// node, validating each segment against live children.
func (s *Shell) resolve(path string) (*Node, error) {
	cur := s.cwd
	if strings.HasPrefix(path, "/") {
		cur = rootNode()
	}
	for seg := range strings.SplitSeq(path, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			p, err := s.parentOf(cur)
			if err != nil {
				return nil, err
			}
			cur = p
			continue
		}
		kids, err := cur.children(s)
		if err != nil {
			return nil, err
		}
		var next *Node
		for _, k := range kids {
			if k.name == seg {
				next = k
				break
			}
		}
		if next == nil {
			return nil, fmt.Errorf("no such path element: %q", seg)
		}
		cur = next
	}
	return cur, nil
}

// pathOf renders a node's absolute path by walking parents.
func (s *Shell) pathOf(n *Node) string {
	if n.kind == kRoot {
		return "/"
	}
	var segs []string
	for cur := n; cur != nil && cur.kind != kRoot; {
		segs = append([]string{cur.name}, segs...)
		p, err := s.parentOf(cur)
		if err != nil {
			break
		}
		cur = p
	}
	return "/" + strings.Join(segs, "/")
}

// parentOf reconstructs a node's parent from its context fields. This avoids
// storing back-pointers in Node (which is rebuilt fresh on every ls).
func (s *Shell) parentOf(n *Node) (*Node, error) {
	switch n.kind {
	case kRoot:
		return rootNode(), nil
	case kBackstores, kISCSI:
		return rootNode(), nil
	case kBSType:
		return &Node{kind: kBackstores, name: "backstores"}, nil
	case kBackstore:
		return &Node{kind: kBSType, name: string(n.btype), btype: n.btype}, nil
	case kTarget:
		return &Node{kind: kISCSI, name: "iscsi"}, nil
	case kTPG:
		return &Node{kind: kTarget, name: n.iqn, iqn: n.iqn}, nil
	case kLUNs, kACLs, kPortals:
		return &Node{kind: kTPG, name: "tpg" + strconv.Itoa(n.tag), iqn: n.iqn, tag: n.tag}, nil
	case kLUN:
		return &Node{kind: kLUNs, name: "luns", iqn: n.iqn, tag: n.tag}, nil
	case kACL:
		return &Node{kind: kACLs, name: "acls", iqn: n.iqn, tag: n.tag}, nil
	case kMappedLUN:
		return &Node{kind: kACL, name: n.initiator, iqn: n.iqn, tag: n.tag, initiator: n.initiator}, nil
	case kPortal:
		return &Node{kind: kPortals, name: "portals", iqn: n.iqn, tag: n.tag}, nil
	}
	return rootNode(), nil
}

// --- mutation core --------------------------------------------------------

// mutate discovers the live config, applies edit to a copy, and Syncs the
// result so the kernel converges to the edited state.
func (s *Shell) mutate(edit func(cfg *lio.Config) error) error {
	cfg, err := s.m.Discover()
	if err != nil {
		return err
	}
	refused := cfg.Validate()
	if err := edit(&cfg); err != nil {
		return err
	}
	rep, err := s.m.Sync(cfg)
	s.invalidate()
	err = PrintReport(s.out, "", rep, err)
	if err != nil && refused != nil {
		return fmt.Errorf("%w%s", err, refusedAdvice)
	}
	return err
}

// refusedAdvice is for a live tree that lio refuses, such as one with a backstore
// that something else made without a serial. As every edit syncs the whole tree, one
// that doesn't put it right is refused, whatever it was for.
const refusedAdvice = `
The live tree was refused before this command too, and lish can change nothing until that is put right.
If one backstore is all that is wrong and no LUN uses it, delete it, or give it a serial: cd to it, then
  set wwn <16 lowercase hex digits>
Otherwise, stop every initiator, and then:
  lish discover > FILE
  lish clear             (removes every export on this host)
  correct FILE           (each backstore needs a "wwn" of its own)
  lish restore FILE
With another serial it is another disk to initiators, and a reservation saved under the old one is not
restored: first make sure that no host which that kept out can still write.`

// PrintReport shows what a Sync that returned rep and err did, and returns the
// error its command should. Finishing without an error is not enough for
// success: the kernel can refuse a setting on an exported volume, and a saved
// reservation can fail to take effect.
//
// done describes a command that set the whole configuration, and is shown only if all
// of it is in effect. It is empty for one edit, which is not blamed for a
// reservation that was already out of effect before it.
func PrintReport(w io.Writer, done string, rep lio.Report, err error) error {
	for _, d := range rep.Drift {
		fmt.Fprintf(w, "WARNING: %s\n", d)
	}
	for _, u := range rep.APTPLUnbound {
		fmt.Fprintf(w, "WARNING: reservation: %s\n", u)
	}
	for _, h := range rep.Held {
		fmt.Fprintf(w, "WARNING: %s is not exported to any initiator: %s\n", h.Name, h)
	}
	if err != nil {
		if len(rep.Changes) > 0 {
			fmt.Fprintf(w, "stopped part way, after:\n  %s\n", strings.Join(rep.Changes, "\n  "))
		}
		return err
	}
	switch {
	case len(rep.Held) > 0:
		return fmt.Errorf("%d backstores are held back until their saved reservations can be "+
			"restored (see the warnings)", len(rep.Held))
	case len(rep.Drift) > 0:
		return fmt.Errorf("%d settings are not as requested (see the warnings)", len(rep.Drift))
	case done != "" && len(rep.APTPLUnbound) > 0:
		return fmt.Errorf("%d saved reservations are not confirmed to be in effect (see the warnings)", len(rep.APTPLUnbound))
	}
	if done != "" {
		fmt.Fprintf(w, "%s (%d changes)\n", done, len(rep.Changes))
	}
	return nil
}

func (s *Shell) cmdContextual(cmd string, args []string) error {
	switch cmd {
	case "create":
		return s.cmdCreate(args)
	case "delete":
		return s.cmdDelete(args)
	case "set":
		return s.cmdSet(args)
	case "enable", "disable":
		return s.cmdEnable(cmd == "enable")
	case "map":
		return s.cmdMap(args)
	case "unmap":
		return s.cmdUnmap(args)
	}
	return fmt.Errorf("unknown command %q (try 'help')", cmd)
}
