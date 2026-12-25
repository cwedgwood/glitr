// Command applianced runs the glitr storage appliance and its host-prep
// tooling. Subcommands:
//
//	applianced [serve]      run the daemon: startup replay + REST API (default)
//	applianced preflight    read-only host readiness check
//	applianced setup-system idempotent host preparation (root)
//	applianced inspect      read-only dump of the live LIO tree
//	applianced reinit       give a copied appliance an identity of its own
//
// Example bring-up on a fresh host:
//
//	applianced preflight
//	applianced setup-system -data-disk /dev/vdb
//	systemctl enable --now applianced
//
// Give -data-disk at setup, before any volume exists. Without it the storage root
// is on the root filesystem, which often can't clone files, and then snapshots
// fail. Mounting the disk later would hide the volumes that are there.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cwedgwood/glitr/appliance"
	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/hostlock"
	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
	"github.com/cwedgwood/glitr/setup"
	"github.com/cwedgwood/glitr/storage"
)

func main() {
	args := os.Args[1:]
	sub := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "serve":
		serve(args)
	case "preflight":
		preflightCmd(args)
	case "setup-system":
		setupCmd(args)
	case "inspect":
		inspectCmd(args)
	case "reinit":
		reinitCmd(args)
	case "help":
		usage(os.Stdout)
	default:
		usage(os.Stderr)
		log.Fatalf("unknown subcommand %q", sub)
	}
}

// usage lists the subcommands.
func usage(w io.Writer) {
	fmt.Fprint(w, `applianced — iSCSI storage appliance

  applianced serve [flags]          run the daemon (the default with no subcommand)
  applianced preflight [flags]      check host readiness, changing nothing
  applianced setup-system [flags]   prepare the host to run the daemon (root)
  applianced inspect [flags]        report what is configured and live
  applianced reinit [flags]         give a copied appliance an identity of its own

Run any subcommand with -h for its flags.
`)
}

// reinitCmd gives a copied appliance an identity of its own. The daemon refuses to
// start on a copy, and an identity is not for the network to change, so this is
// not in the REST API.
func reinitCmd(args []string) {
	fs := flag.NewFlagSet("applianced reinit", flag.ExitOnError)
	root := fs.String("root", "/var/lib/glitr", "storage root directory")
	iqn := fs.String("iqn", "", "new target IQN (default: derive one from this machine)")
	adopt := fs.Bool("adopt", false, "keep the volumes, giving each a new wwn")
	wipe := fs.Bool("wipe", false, "set the volumes aside and start empty")
	lockPath := fs.String("lock", hostlock.DefaultPath, "host-wide LIO writer lock file")
	parseFlags(fs, args)

	// No default: one keeps the data and the other sets it aside.
	if *adopt == *wipe {
		log.Fatalf("say what to do with the volumes: -adopt keeps them (each gets a new " +
			"wwn), -wipe sets them aside and starts empty")
	}

	// The daemon holds this lock while it runs, and must not run during this.
	lock := hostlock.New(*lockPath)
	if ok, err := lock.TryLock(); err != nil {
		log.Fatalf("lock: %v", err)
	} else if !ok {
		log.Fatalf("another LIO writer holds %s -- stop applianced before re-initialising "+
			"(systemctl stop applianced)", lock.Path())
	}
	defer lock.Unlock()

	if err := appliance.Reinit(appliance.ReinitOptions{
		Root: *root, TargetIQN: *iqn, Wipe: *wipe, Out: os.Stdout,
		LIO: lio.New(configfs.Default()),
	}); err != nil {
		log.Fatalf("reinit: %v", err)
	}
}

// setupCmd idempotently prepares the host to run applianced (root).
func setupCmd(args []string) {
	fs := flag.NewFlagSet("setup-system", flag.ExitOnError)
	root := fs.String("root", "/var/lib/glitr", "storage root, and where -data-disk is mounted; it must "+
		"be the one that /etc/glitr/applianced.env gives the daemon, if that exists")
	dataDisk := fs.String("data-disk", "", "block device to mount at -root, formatted as XFS if it is blank "+
		"(optional; refused if something else is mounted there. An /etc/fstab entry for something else "+
		"there is an error too, but found only after the disk is formatted and mounted)")
	force := fs.Bool("force", false, "format the data disk even if it holds data or cannot be probed; "+
		"an XFS disk is still kept, if XFS is all that is found on it")
	forceMount := fs.Bool("force-mount", false, "allow mounting the data disk over a non-empty data root (hides existing data)")
	enable := fs.Bool("start", false, "enable + start applianced.service when done")
	parseFlags(fs, args)

	if err := setup.SetupSystem(setup.SetupOptions{
		DataRoot: *root, DataDisk: *dataDisk, Force: *force, ForceMount: *forceMount,
		Enable: *enable, Out: os.Stdout,
	}); err != nil {
		log.Fatalf("setup-system: %v", err)
	}
}

// serve runs the daemon.
func serve(args []string) {
	fs := flag.NewFlagSet("applianced serve", flag.ExitOnError)
	root := fs.String("root", "/var/lib/glitr", "storage root directory")
	iqn := fs.String("iqn", "",
		"target IQN. Empty -- the default -- derives one from this machine's ID the "+
			"first time the appliance starts and records it, so two appliances built "+
			"from one unit file do not both answer to the same name. Once recorded, "+
			"the record wins over this flag: renaming a target destroys it and every "+
			"reservation bound to it, so it is a re-initialisation (applianced reinit), "+
			"not a restart.")
	portals := fs.String("portals", "0.0.0.0",
		"comma-separated portals, each \"ip\" or \"ip:port\" (IPv6 bracketed when a port "+
			"is given: [fd00::1]:3260). Entries without a port use -port.")
	port := fs.Int("port", 3260, "iSCSI portal TCP port")
	listen := fs.String("listen", "127.0.0.1:8080", "REST API listen address (unauthenticated; bind to a trusted interface)")
	prInterval := fs.Duration("pr-recheck-interval", 30*time.Second,
		"how often to re-verify saved SCSI-3 PR state against the kernel, and to try again "+
			"to restore a volume held offline over it (0 disables)")
	lockPath := fs.String("lock", hostlock.DefaultPath, "host-wide LIO writer lock file")
	writeBack := fs.Bool("write-back", false,
		"acknowledge writes from the page cache and advertise a volatile write cache "+
			"(WCE=1). FASTER, and NOT durable across power loss -- for development and "+
			"test targets only. Off means every write reaches stable storage before it "+
			"is acknowledged. It applies when a volume's backstore is made, as after a "+
			"reboot: restarting only the daemon changes nothing for those there are.")
	noUnmap := fs.Bool("no-unmap", false,
		"do not advertise UNMAP, so a guest cannot return space it has freed. The "+
			"backing files are sparse either way: without this the device is thin on "+
			"disk and claims to be fully provisioned on the wire, so the pool can fill "+
			"up with space nothing will ever give back. Set it only where the backing "+
			"filesystem cannot punch holes.")
	logFormat := fs.String("log-format", "text",
		"log output format: text or json. Text is the default deliberately -- these "+
			"logs are read on a console and by journald at least as often as by a "+
			"collector, and a logging change must not silently alter the output of a "+
			"running deployment.")
	logLevel := fs.String("log-level", "info",
		"log level: debug, info, notice, warn or error. notice sits above info and "+
			"is used for conditions an operator should see that are not faults -- a "+
			"stranded reservation is still enforcing, so warn would be a false alert.")
	parseFlags(fs, args)

	logger, logHandler, err := applog.New(applog.Options{Format: *logFormat, Level: *logLevel})
	if err != nil {
		log.Fatalf("%v", err)
	}
	applog.Install(logger)

	version, commit, goVersion := applog.BuildInfo()

	// Before the lock is taken or anything is touched.
	if err := checkServeFlags(*port, *prInterval); err != nil {
		fatal(logger, "lifecycle.startup_failed", "a flag was refused", "error", err.Error())
	}
	parsedPortals, err := appliance.ParsePortals(*portals, uint16(*port))
	if err != nil {
		fatal(logger, "lifecycle.startup_failed", "the -portals flag could not be parsed",
			"error", err.Error())
	}
	cfg := appliance.Config{
		TargetIQN: *iqn,
		Portals:   parsedPortals,
		WriteBack: *writeBack,
		NoUnmap:   *noUnmap,
	}
	if err := cfg.Validate(); err != nil {
		fatal(logger, "lifecycle.startup_failed", "the configuration was refused",
			"error", err.Error())
	}

	lock := hostlock.New(*lockPath)
	if ok, err := lock.TryLock(); err != nil {
		fatal(logger, "lifecycle.startup_failed", "the host lock could not be taken",
			"lock_path", lock.Path(), "error", err.Error())
	} else if !ok {
		fatal(logger, "lifecycle.startup_failed",
			"another LIO writer holds the host lock (lish mutating or a second applianced?)",
			"lock_path", lock.Path())
	}
	defer lock.Unlock()

	store, err := storage.Open(*root)
	if err != nil {
		fatal(logger, "lifecycle.startup_failed", "the storage root could not be opened",
			"root", *root, "error", err.Error())
	}
	m := lio.New(configfs.Default())

	// The kernel saves reservations under db_root and never loads them itself.
	// Without them an initiator that was fenced off could write again, so not
	// knowing where they are is fatal.
	cfg.DBRoot, err = m.DBRoot()
	if err != nil {
		fatal(logger, "lifecycle.startup_failed",
			"cannot locate the kernel target db_root; refusing to start: SCSI-3 PR "+
				"reservations could not be restored, and serving volumes without them "+
				"would let a previously-fenced initiator write again",
			"error", err.Error())
	}

	if *writeBack {
		applog.Warn(context.Background(), logger, "config.write_back_enabled",
			"-write-back is set: writes are acknowledged from the page cache and are NOT "+
				"durable across power loss. Volumes advertise a volatile write cache (WCE=1), "+
				"so a consumer that flushes correctly stays consistent, but anything relying "+
				"on an acknowledged write being on stable storage must not use this.",
			"write_back", true)
	}
	c, err := appliance.Open(*root, store, m, cfg)
	if err != nil {
		fatal(logger, "lifecycle.startup_failed", "the appliance could not be opened",
			"error", err.Error())
	}
	// What is served, which is not always what the flags say: the database wins.
	liveIQN, livePortals := c.Target()
	started := func() {
		applog.Info(context.Background(), logger, "lifecycle.start", "glitr appliance started",
			"target_iqn", liveIQN,
			"portals", portalList(livePortals),
			"listen", *listen,
			"root", *root,
			"write_back", *writeBack,
			"no_unmap", *noUnmap,
			"pr_recheck_interval", prInterval.String(),
			"version", version,
			"commit", commit,
			"go_version", goVersion,
		)
	}

	// The API is unauthenticated, so the access log is the only record of who asked
	// for what, including what drops a fence.
	srv := newRESTServer(*listen, applog.AccessLog(logger, appliance.Handler(c)), logHandler)

	// Hosts change reservations without the appliance, so look regularly. Not in
	// the /health handler: this reads configfs, which can block in the kernel, and
	// /health has to answer just then.
	stop, rechecked := make(chan struct{}), make(chan struct{})
	if *prInterval > 0 {
		go func() {
			defer close(rechecked)
			recheck(*prInterval, stop, func() { c.RecheckPR(context.Background()) })
		}()
	} else {
		close(rechecked)
		applog.Notice(context.Background(), logger, "config.pr_check_disabled",
			"periodic SCSI-3 PR re-verification is DISABLED; pr_unbound in /health will "+
				"only refresh on mutations that change the LIO config",
			"pr_check_interval", "0")
	}

	// Requests and a check get 5 s to finish, which is far more than a reconcile
	// takes: 25 ms with 200 exports (MEASURED). One that is cut off is put right at
	// the next start, as it was after a SIGKILL during mapping changes (MEASURED).
	// The lock goes with the process.
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		sig_ := <-sig
		applog.Info(context.Background(), logger, "lifecycle.shutdown",
			"shutting down", "signal", sig_.String())
		close(stop)
	}()
	serveFn := func() error { return listenAndServe(srv, started) }
	if err := runServer(logger, serveFn, srv, stop, rechecked, 5*time.Second); err != nil {
		applog.Error(context.Background(), logger, "lifecycle.startup_failed",
			"the appliance stopped serving", "error", err.Error())
		os.Exit(1)
	}
}

// fatal logs a startup failure as an error and exits. log.Fatalf would log it at a
// level that -log-level can hide.
func fatal(logger *slog.Logger, event, msg string, args ...any) {
	applog.Error(context.Background(), logger, event, msg, args...)
	os.Exit(1)
}

// listenAndServe is srv.ListenAndServe, calling started once the address is
// bound.
func listenAndServe(srv *http.Server, started func()) error {
	ln, err := net.Listen("tcp", cmp.Or(srv.Addr, ":http"))
	if err != nil {
		return err
	}
	started()
	return srv.Serve(ln)
}

// recheck calls check at every interval until stop is closed.
func recheck(interval time.Duration, stop <-chan struct{}, check func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-stop:
			return
		}
		select {
		case <-stop: // both were ready
			return
		default:
			check()
		}
	}
}

// runServer runs serveFn until stop is closed, then shuts srv down and waits for
// the requests in flight and for rechecked, for up to budget in all. serveFn
// returns as soon as the shutdown begins, so returning then would end the process
// under them.
func runServer(logger *slog.Logger, serveFn func() error, srv *http.Server, stop, rechecked <-chan struct{}, budget time.Duration) error {
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		err := srv.Shutdown(ctx)
		select {
		case <-rechecked:
		case <-ctx.Done():
			err = cmp.Or(err, ctx.Err())
		}
		if err != nil {
			applog.Warn(context.Background(), logger, "lifecycle.drain_failed",
				"shutdown did not drain in time; a reconcile may be interrupted and "+
					"will be replayed at startup",
				"budget_ms", budget.Milliseconds(), "error", err.Error())
		}
	}()
	if err := serveFn(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-drained
	return nil
}

// checkServeFlags refuses a port that would be cut down to a different uint16, and
// an interval that can't be one.
func checkServeFlags(port int, prInterval time.Duration) error {
	if prInterval < 0 {
		return fmt.Errorf("-pr-recheck-interval %s is negative (0 disables the check)", prInterval)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("-port %d is not a TCP port (1 to 65535)", port)
	}
	return nil
}

// preflightCmd runs the read-only host readiness check.
func preflightCmd(args []string) {
	fs := flag.NewFlagSet("preflight", flag.ExitOnError)
	port := fs.Int("port", 3260, "iSCSI portal TCP port (checked free, except with -runtime; 0 skips it)")
	listen := fs.String("listen", "127.0.0.1:8080", "REST listen address (checked free, or with -runtime, asked for its health)")
	runtime := fs.Bool("runtime", false, "ask the running appliance for its health instead of checking that the ports are free")
	parseFlags(fs, args)

	rep := setup.Preflight(setup.Options{ISCSIPort: *port, RESTListen: *listen, Runtime: *runtime})
	if rep.Fprint(os.Stdout) {
		os.Exit(1)
	}
}

// inspectCmd dumps the live LIO tree (read-only; no host lock needed).
func inspectCmd(args []string) {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	verbose := fs.Bool("v", false, "show backing devices, WWNs, every portal, and each ACL's LUN mappings")
	parseFlags(fs, args)
	m := lio.New(configfs.Default())
	cfg, err := m.Discover()
	if err != nil {
		log.Fatalf("discover: %v", err)
	}

	fmt.Printf("backstores: %d, targets: %d\n", len(cfg.Backstores), len(cfg.Targets))
	for _, b := range cfg.Backstores {
		// It decides which hosts can write, so it is shown without -v too.
		pr := describePR(m, b)
		if !*verbose {
			if pr != "" {
				fmt.Printf("  backstore %s  %s\n", b.Name, pr)
			}
			continue
		}
		fmt.Printf("  backstore %s/%s dev=%s wwn=%s%s\n",
			b.Type, b.Name, b.Dev, b.WWN, blockSizeNote(b))
		if d := describeVolume(b); d != "" {
			fmt.Printf("      %s\n", d)
		}
		if pr != "" {
			fmt.Printf("      %s\n", pr)
		}
	}

	for _, t := range cfg.Targets {
		fmt.Printf("  target %s\n", t.IQN)
		for _, g := range t.TPGs {
			fmt.Printf("    tpg%d enable=%t portals=%s luns=%d acls=%d\n",
				g.Tag, g.Enable, portalSummary(g.Portals), len(g.LUNs), len(g.ACLs))
			if *verbose {
				for _, p := range g.Portals {
					fmt.Printf("      portal %s%s\n", p, portalNote(p))
				}
			}
			for _, l := range g.LUNs {
				fmt.Printf("      lun%d -> %s\n", l.Index, l.Backstore)
			}
			for _, a := range g.ACLs {
				fmt.Printf("      acl %s (mapped %d)\n", a.InitiatorIQN, len(a.MappedLUNs))
				if !*verbose {
					continue
				}
				// The first number is the LUN that the initiator sees, and the
				// second is the target's own.
				for _, ml := range a.MappedLUNs {
					mode := "rw"
					if ml.WriteProtect {
						mode = "ro"
					}
					fmt.Printf("        mapped_lun%d -> lun%d (%s) %s\n",
						ml.Index, ml.TPGLUN, lunBackstore(g, ml.TPGLUN), mode)
				}
			}
		}
	}
	reportOrphanPRState(os.Stdout, m, cfg)
}

// describePR says what the kernel has of reservations on a backstore, or "" if
// there are none. A state that can't be read is not "none".
func describePR(m *lio.Manager, b lio.Backstore) string {
	st, err := m.PRState(b)
	if err != nil {
		return "SCSI-3 PR state UNREADABLE: " + err.Error()
	}
	holder := st.Reservation.Holder
	// If the kernel's format changed, every line could be unparsable, which leaves
	// Truncated and no registrations.
	if len(st.Registrations) == 0 && holder == "" && !st.Truncated {
		return ""
	}
	var sb strings.Builder
	if holder != "" {
		fmt.Fprintf(&sb, "RESERVED by %s", holder)
		if st.Reservation.Type != "" {
			sb.WriteString(" [" + st.Reservation.Type + "]")
		}
	} else if len(st.Registrations) == 0 {
		sb.WriteString("registration list UNPARSABLE")
	} else {
		sb.WriteString("registered, no reservation held")
	}
	fmt.Fprintf(&sb, "; %d registration(s)", len(st.Registrations))
	for _, r := range st.Registrations {
		fmt.Fprintf(&sb, "\n        key 0x%x  %s", r.Key, r.Initiator)
	}
	if st.APTPLActive {
		sb.WriteString("\n        APTPL active (does not show that the latest state was saved)")
	}
	if st.Truncated {
		sb.WriteString("\n        WARNING: the kernel's registration list was truncated or " +
			"unparsable; absence from this list does NOT mean not registered")
	}
	return sb.String()
}

// describeVolume gives the size the kernel has for a backstore, and what its file
// takes up.
func describeVolume(b lio.Backstore) string {
	var parts []string
	if b.Size > 0 {
		parts = append(parts, fmt.Sprintf("capacity=%s", humanBytes(b.Size)))
	}
	if alloc, err := allocatedBytes(b.Dev); err == nil {
		// Not "used": a volume and its snapshot share extents, and each file
		// counts them in full.
		parts = append(parts, fmt.Sprintf("allocated=%s", humanBytes(alloc)))
	}
	return strings.Join(parts, "  ")
}

// allocatedBytes returns how much of a file the filesystem has allocated, which for
// a sparse one is less than its length.
func allocatedBytes(path string) (int64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, err
	}
	return st.Blocks * 512, nil
}

// humanBytes renders a byte count with a binary prefix, and one decimal if it is not
// a whole number.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	suffix := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}[exp]
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d%s", int64(v), suffix)
	}
	return fmt.Sprintf("%.1f%s", v, suffix)
}

// blockSizeNote gives the logical block size an initiator sees. The physical one is
// the same: fileio has no get_lbppbe (linux v6.6
// drivers/target/target_core_file.c:927-928), so a disk is 512n or 4Kn, never 512e.
func blockSizeNote(b lio.Backstore) string {
	bs := b.Attributes["block_size"]
	switch bs {
	case "":
		// Discover leaves out what it could not read.
		return "  block=?(unreadable)"
	case "512":
		return "  block=512 (512n)"
	case "4096":
		return "  block=4096 (4Kn)"
	default:
		return "  block=" + bs
	}
}

// portalNote says whether a portal is on every address or on one.
func portalNote(p lio.Portal) string {
	switch {
	case !p.IP.IsUnspecified():
		return "  (explicit bind)"
	case p.IP.Is4():
		return "  (wildcard: every IPv4 address on this host)"
	default:
		// :: takes IPv4 too, unless net.ipv6.bindv6only is set.
		return "  (wildcard: every address on this host)"
	}
}

// portalSummary lists a few portals, and counts more.
func portalSummary(ps []lio.Portal) string {
	if len(ps) == 0 {
		// Such a target serves nobody.
		return "NONE"
	}
	if len(ps) > 3 {
		return fmt.Sprintf("%d (use -v)", len(ps))
	}
	return portalList(ps)
}

// lunBackstore names the backstore behind a TPG LUN index.
func lunBackstore(g lio.TPG, idx int) string {
	for _, l := range g.LUNs {
		if l.Index == idx {
			return l.Backstore
		}
	}
	return "MISSING TPG LUN"
}

// reportOrphanPRState lists the saved reservations that belong to no backstore; see
// appliance.OrphanPRState. It goes by the kernel's backstores and not the database,
// so it says the most while the daemon runs.
func reportOrphanPRState(w io.Writer, m *lio.Manager, cfg lio.Config) {
	dbRoot, err := m.DBRoot()
	if err != nil {
		fmt.Fprintf(w, "\ncannot check for orphaned SCSI-3 PR state: %v\n", err)
		return
	}
	var live []string
	for _, b := range cfg.Backstores {
		if b.WWN != "" {
			live = append(live, b.WWN)
		}
	}
	orphans, err := appliance.OrphanPRState(dbRoot, live)
	if err != nil {
		fmt.Fprintf(w, "\ncannot check for orphaned SCSI-3 PR state: %v\n", err)
		return
	}
	if len(orphans) == 0 {
		return
	}
	fmt.Fprintf(w, "\nsaved SCSI-3 PR metadata with no matching backstore: %d\n", len(orphans))
	for _, o := range orphans {
		fmt.Fprintf(w, "  %s\n", o)
	}
	fmt.Fprint(w, "these are inert (only read back for a backstore with the same WWN) and are NOT\n"+
		"removed automatically: a volume can be absent temporarily (a partially restored db,\n"+
		"a backstore not yet replayed) and reaping would destroy live fencing state.\n"+
		"Remove them only if those volumes are really gone.\n")
}

// portalList renders portals as -portals takes them.
func portalList(ps []lio.Portal) string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.String())
	}
	return strings.Join(out, ",")
}

// parseFlags parses args, and exits if that fails or anything is left over.
func parseFlags(fs *flag.FlagSet, args []string) {
	_ = fs.Parse(args)
	if err := extraArgsError(fs); err != nil {
		log.Fatalf("%v", err)
	}
}

// extraArgsError refuses arguments that are not flags. Package flag stops at the
// first and ignores the rest. With "-portals 10.0.0.1 10.0.0.2" the daemon would
// serve one portal of the two, and say nothing.
func extraArgsError(fs *flag.FlagSet) error {
	if fs.NArg() == 0 {
		return nil
	}
	return fmt.Errorf("%s: unexpected argument %q -- this command takes no positional "+
		"arguments, so it is usually a flag value split by a space (a portal list "+
		"must be comma-separated with no spaces: -portals a:3260,b:3260)",
		fs.Name(), fs.Arg(0))
}

// newRESTServer returns the REST server, with a limit on each phase of a connection,
// or a client that stops answering would hold one until the daemon restarts. No
// request is long-running, so the limits are far above what one takes.
func newRESTServer(addr string, h http.Handler, lh slog.Handler) *http.Server {
	return &http.Server{
		Addr:    addr,
		Handler: h,
		// Otherwise net/http logs a panic as text, whatever -log-format says.
		ErrorLog:          applog.ServerErrorLog(lh),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}
