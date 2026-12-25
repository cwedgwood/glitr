// Package setup prepares a host to run applianced, and checks whether it is ready.
//
// Unlike the daemon, it runs external commands (modprobe, mkfs.xfs, systemctl).
package setup

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
)

//go:embed assets/modules-load.conf
var modulesLoad string

//go:embed assets/applianced.service
var serviceUnit string

// SetupOptions configures setup-system.
type SetupOptions struct {
	DataRoot   string // where the XFS data disk is mounted (default /var/lib/glitr)
	DataDisk   string // block device to format XFS + mount at DataRoot (optional)
	Force      bool   // allow mkfs over a device that already holds data
	ForceMount bool   // allow mounting the data disk over a NON-EMPTY data root
	Enable     bool   // enable + start applianced.service at the end
	Out        io.Writer
}

// SetupSystem prepares the host to run applianced: it loads the LIO modules, now
// and at boot, mounts configfs, masks targetcli's units, formats and mounts the
// data disk if one is given, prepares the directory for saved reservations and
// installs the systemd unit. It refuses distributions that installXFS doesn't
// have. It can be repeated.
func SetupSystem(opts SetupOptions) error {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("setup-system must run as root")
	}
	if id := distroID(); installXFS[id] == "" {
		return fmt.Errorf("setup-system does not support %q; supported: debian, ubuntu, azurelinux", id)
	}
	step := func(format string, a ...any) { fmt.Fprintf(opts.Out, "==> "+format+"\n", a...) }

	// Everything that can refuse the request does so before the host changes.
	if opts.DataRoot == "" {
		opts.DataRoot = defaultDataRoot
	}
	opts.DataRoot = filepath.Clean(opts.DataRoot)
	if err := checkDataRoot(opts.DataRoot); err != nil {
		return err
	}
	if err := checkEnvRoot(envFile, opts.DataRoot); err != nil {
		return err
	}
	if err := refuseConflicts(); err != nil {
		return err
	}

	// 1. Load the LIO modules now, and persist them for boot.
	step("loading kernel LIO modules: %s", strings.Join(lioModules, " "))
	for _, m := range lioModules {
		if _, err := run("modprobe", m); err != nil {
			return err
		}
	}
	if err := writeFile("/etc/modules-load.d/glitr.conf", modulesLoad); err != nil {
		return err
	}

	// 2. The unit that applianced.service requires. It is a no-op once mounted.
	if _, err := run("systemctl", "start", "sys-kernel-config.mount"); err != nil {
		return err
	}

	// 3. Mask the targetcli boot writers.
	step("masking conflicting targetcli units")
	if err := maskTargetcli(); err != nil {
		return err
	}

	// 4. Data disk (optional): format XFS + mount + persist in fstab.
	if err := os.MkdirAll(opts.DataRoot, 0o755); err != nil {
		return err
	}
	if err := refuseLinks(opts.DataRoot); err != nil {
		return err
	}
	if opts.DataDisk != "" {
		if err := setupDataDisk(step, opts); err != nil {
			return err
		}
	}

	// 5. After the data disk, which could hold it. An installed unit means that
	// setup got past this before.
	_, err := os.Stat(unitFile)
	if err := prepareReservations(step, lio.New(configfs.Default()), os.IsNotExist(err)); err != nil {
		return err
	}

	// 6. Install the systemd unit + a default env file.
	step("installing systemd unit %s", unitFile)
	if err := writeFile(unitFile, serviceUnit); err != nil {
		return err
	}
	// Without its mount, applianced would serve the directory underneath.
	if err := writeFile(unitFile+".d/10-datamount.conf",
		"# installed by `applianced setup-system`\n[Unit]\nRequiresMountsFor="+opts.DataRoot+"\n"); err != nil {
		return err
	}
	if err := writeEnvFile(envFile, opts.DataRoot); err != nil {
		return err
	}
	if _, err := run("systemctl", "daemon-reload"); err != nil {
		return err
	}

	if opts.Enable {
		if err := refuseConflicts(); err != nil { // one could have started meanwhile
			return err
		}
		step("enabling + starting applianced.service")
		if _, err := run("systemctl", "enable", "--now", "applianced.service"); err != nil {
			return err
		}
		step("started — check that it serves with: applianced preflight -runtime")
	} else {
		step("done — start with: systemctl enable --now applianced")
	}
	return nil
}

// prepareReservations makes the directory where the kernel saves reservations.
// Only the kernel can say where: it chose when target_core_mod was loaded.
//
// Unless this is the first setup, a missing directory is refused: it can be on a
// filesystem that isn't mounted, and an empty one says that nothing was reserved.
func prepareReservations(step func(string, ...any), m *lio.Manager, first bool) error {
	dbRoot, err := m.DBRoot()
	if err != nil {
		return err
	}
	pr := filepath.Dir(lio.APTPLPath(dbRoot, ""))
	if _, err := os.Stat(pr); err != nil && !first {
		return fmt.Errorf("this host was set up before, but its saved reservations are missing: %w. "+
			"Mount what holds them, or create %s if no volume had a reservation", err, pr)
	}
	step("preparing %s for saved reservations", dbRoot)
	err = lio.PrepareSavedDir(dbRoot)
	if errors.Is(err, lio.ErrNotSynchronous) {
		step("WARNING: a crash can undo the latest reservation change: %v", err)
		return nil
	}
	return err
}

// refuseConflicts stops setup while another service owns the LIO tree, or would
// at the next boot. Starting applianced stops such a service, which removes its
// exports on the way out, so that is the operator's decision.
func refuseConflicts() error {
	for _, u := range conflictingUnits {
		if why, err := conflict(u); err != nil {
			return err
		} else if why != "" {
			return fmt.Errorf("%s %s. Then run setup-system again", u, why)
		}
	}
	return nil
}

// maskTargetcli stops targetcli's units from starting again. Masking a unit that
// is absent works, so a failure means one of them could still start. Masking
// does not stop one that started since the first check, so look again.
func maskTargetcli() error {
	if _, err := run("systemctl", append([]string{"mask"}, targetcliUnits...)...); err != nil {
		return err
	}
	return refuseConflicts()
}

// setupDataDisk formats the data disk if it is blank (or opts.Force), mounts
// it, and adds an fstab entry so the mount survives reboot.
func setupDataDisk(step func(string, ...any), opts SetupOptions) error {
	dev, root := opts.DataDisk, opts.DataRoot
	if _, err := exec.LookPath("mkfs.xfs"); err != nil {
		step("installing xfsprogs for mkfs.xfs")
		if _, err := run("sh", "-c", installXFS[distroID()]); err != nil {
			return err
		}
	}
	src, err := checkMountPoint(opts)
	if err != nil {
		return err
	}
	if err := formatDataDisk(step, dev, opts.Force); err != nil {
		return err
	}
	if src == "" {
		step("mounting %s at %s", dev, root)
		if _, err := run("mount", dev, root); err != nil {
			return err
		}
	}
	// By UUID, because a device name can change. nofail, because without it a disk
	// that is missing at boot leaves the host in emergency mode (MEASURED), and the
	// timeout because systemd otherwise waits 90 s for it. RequiresMountsFor keeps
	// applianced from starting on the directory underneath.
	uuid, err := run("blkid", "-s", "UUID", "-o", "value", dev)
	if err != nil {
		return err
	}
	if uuid = strings.TrimSpace(uuid); uuid == "" {
		return fmt.Errorf("%s has no filesystem UUID", dev)
	}
	step("mounting UUID=%s at %s from /etc/fstab", uuid, root)
	return addFstab("/etc/fstab", "UUID="+uuid, root)
}

// refuseLinks refuses a data root reached through a symbolic link: the mount
// table and systemd's mount units have only the real path.
func refuseLinks(root string) error {
	real, err := filepath.EvalSymlinks(root)
	if err == nil && real != root {
		err = fmt.Errorf("data root %s is a link to %s: use that path", root, real)
	}
	return err
}

// checkMountPoint decides whether the data disk may be mounted at the data
// root, and returns what is mounted there now, "" for nothing. It runs before
// anything is formatted, so a refusal leaves the disk as it was.
func checkMountPoint(opts SetupOptions) (string, error) {
	dev, root := opts.DataDisk, opts.DataRoot
	src, err := mountAt(root)
	if err != nil {
		return "", fmt.Errorf("cannot tell what is mounted at %s: %w", root, err)
	}
	if src == "" {
		return "", checkMountTarget(root, dev, opts.ForceMount)
	}
	if !sameDevice(src, dev) {
		// The next boot would put another filesystem there.
		return "", fmt.Errorf("%s is already mounted from %s, not %s: unmount it, or run without -data-disk",
			root, src, dev)
	}
	return src, nil
}

// sameDevice reports whether two paths name one device, so that a
// /dev/disk/by-id link matches the kernel's name in the mount table.
func sameDevice(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// formatDataDisk puts XFS on a blank dev. It keeps a disk that is already XFS,
// and refuses one carrying any other signature unless force is set.
func formatDataDisk(step func(string, ...any), dev string, force bool) error {
	// blkid's TYPE is not enough: it is empty, with exit status 0, for a
	// partitioned disk.
	out, err := run("wipefs", "--noheadings", "--output", "TYPE", dev)
	sigs := strings.Fields(out)
	if err != nil && !force {
		return fmt.Errorf("cannot probe %s for existing data: %w (use -force to format anyway)", dev, err)
	}
	if len(sigs) == 1 && sigs[0] == "xfs" {
		step("data disk %s already XFS; keeping it", dev)
		return nil
	}
	if len(sigs) > 0 && !force {
		return fmt.Errorf("%s already holds data (%s); refusing to format (use -force to override)",
			dev, strings.Join(sigs, ", "))
	}
	if !force {
		if err := checkBlank(dev); err != nil {
			return err
		}
	}
	// -f turns off mkfs.xfs's own check for existing data.
	args := []string{dev}
	if force {
		args = []string{"-f", dev}
	}
	step("formatting %s as XFS", dev)
	_, err = run("mkfs.xfs", args...)
	return err
}

// checkBlank refuses a disk that doesn't start with zeros: wipefs doesn't know
// what a program wrote to the disk itself.
func checkBlank(dev string) error {
	f, err := os.Open(dev)
	if err != nil {
		return err
	}
	defer f.Close()
	start, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.Trim(start, "\x00")) > 0 {
		return fmt.Errorf("%s is not blank, though it has no filesystem; refusing to format (use -force to override)", dev)
	}
	return nil
}

// checkMountTarget refuses to mount dev over a data root that holds something,
// or that it can't read: the volumes there would be hidden, which looks like
// data loss. -force is about wiping the device, so it doesn't override this.
func checkMountTarget(root, dev string, forceMount bool) error {
	entries, err := os.ReadDir(root)
	switch {
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("cannot check whether %s is empty before mounting %s: %w "+
			"(use -force-mount to override)", root, dev, err)
	case len(entries) > 0 && !forceMount:
		return fmt.Errorf("%s is not empty; mounting %s over it would hide the existing data "+
			"(migrate or empty it, or use -force-mount to override)", root, dev)
	}
	return nil
}

// installXFS has the command that installs mkfs.xfs, by os-release ID.
var installXFS = map[string]string{
	"debian":     "apt-get update; apt-get install -y xfsprogs",
	"ubuntu":     "apt-get update; apt-get install -y xfsprogs",
	"azurelinux": "tdnf install -y xfsprogs",
	"mariner":    "tdnf install -y xfsprogs",
}

// distroID returns the ID in /etc/os-release, "" if there is none.
func distroID() string {
	data, _ := os.ReadFile("/etc/os-release")
	for line := range strings.Lines(string(data)) {
		if id, ok := strings.CutPrefix(line, "ID="); ok {
			return strings.Trim(id, "\"'\n")
		}
	}
	return ""
}

// run returns what a command wrote to stdout. An error has all that it wrote.
//
// The locale is fixed because callers read the output. LANGUAGE overrides
// LC_ALL for messages, in gettext.
func run(name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	c.Env = append(os.Environ(), "LC_ALL=C", "LANGUAGE=")
	var stderr strings.Builder
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		err = fmt.Errorf("%s: %w: %s", strings.Join(c.Args, " "), err, strings.TrimSpace(string(out)+stderr.String()))
	}
	return string(out), err
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

const (
	unitFile        = "/etc/systemd/system/applianced.service"
	envFile         = "/etc/glitr/applianced.env"
	defaultDataRoot = "/var/lib/glitr" // applianced serve's own default
)

// checkDataRoot refuses a cleaned root that the env file, the systemd drop-in or
// fstab might read as something else, and "/".
func checkDataRoot(root string) error {
	if !regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`).MatchString(root) {
		return fmt.Errorf("data root %q: want an absolute path of letters, digits, '.', '_' and '-'", root)
	}
	return nil
}

// checkEnvRoot refuses a data root other than the one an existing env file
// gives the service. Setup never rewrites that file, so going on would prepare
// one directory while applianced served another.
func checkEnvRoot(path, root string) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot tell which data root applianced uses: %w", err)
	}
	got, ok := envRoot(string(data))
	if !ok {
		return fmt.Errorf("cannot tell which data root applianced uses: write GLITR_ARGS in %s once, on one line, "+
			"with quotes only around the whole value, and nothing there with a backslash or over several lines", path)
	}
	if got != root {
		return fmt.Errorf("%s runs applianced with data root %s, not %s; "+
			"edit GLITR_ARGS there, or pass -root %s", path, got, root, got)
	}
	return nil
}

// envRoot returns the data root in env, a systemd environment file. It knows only
// the form in checkEnvRoot's message, and reports whether env has it.
func envRoot(env string) (root string, ok bool) {
	root = defaultDataRoot
	if strings.ContainsAny(env, "\\\r") {
		return "", false
	}
	seen := false
	for line := range strings.Lines(env) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.Count(line, `"`)%2 != 0 || strings.Count(line, "'")%2 != 0 {
			return "", false // a value that goes on, so the next line isn't an assignment
		}
		if !strings.Contains(line, "GLITR_ARGS") {
			continue
		}
		val, ok := strings.CutPrefix(line, "GLITR_ARGS=")
		if n := len(val); n > 1 && val[0] == val[n-1] && strings.ContainsAny(val[:1], `"'`) {
			val = val[1 : n-1]
		}
		if !ok || seen || strings.ContainsAny(val, `"'`) {
			return "", false
		}
		seen = true
		args := strings.Fields(val)
		for i, a := range args {
			name, val, hasVal := strings.Cut(a, "=")
			if name != "-root" && name != "--root" {
				continue
			}
			if !hasVal && i+1 < len(args) {
				val = args[i+1]
			}
			root = val
		}
	}
	return filepath.Clean(root), true
}

// writeEnvFile installs default flags. An existing file holds the operator's
// own settings and is left alone.
func writeEnvFile(path, root string) error {
	if _, err := os.Stat(path); err == nil || !os.IsNotExist(err) {
		return err
	}
	return writeFile(path, "# glitr applianced flags (edit to taste; the REST API is unauthenticated)\n"+
		"GLITR_ARGS=-root "+root+" -listen 127.0.0.1:8080\n")
}

// addFstab makes the fstab at path mount src at root. It keeps an entry that does,
// with its options, as long as it is writable and has nofail. It refuses any other for root:
// systemd makes one mount unit for each mount point, so a second entry leaves
// which one wins to chance, and removing it is the operator's decision.
func addFstab(path, src, root string) error {
	want := src + " " + root + " xfs nofail,x-systemd.device-timeout=10s 0 0"
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	found := false
	for line := range strings.Lines(string(data)) {
		f := strings.Fields(line)
		if len(f) < 2 || strings.HasPrefix(f[0], "#") || filepath.Clean(f[1]) != root {
			continue
		}
		ok := f[0] == src && len(f) >= 4 && f[2] == "xfs"
		if ok {
			o := strings.Split(f[3], ",")
			ok = slices.Contains(o, "nofail") && !slices.Contains(o, "ro")
		}
		if !ok {
			return fmt.Errorf("%s has another entry for %s: %q. Replace it with %q, then run setup-system again",
				path, root, strings.TrimSpace(line), want)
		}
		found = true
	}
	if found {
		return nil
	}
	if len(data) > 0 && !strings.HasSuffix(string(data), "\n") {
		want = "\n" + want
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(want + "\n")
	if err = errors.Join(err, f.Sync()); err != nil {
		err = errors.Join(err, f.Truncate(int64(len(data)))) // half a line can stop the boot
	}
	return errors.Join(err, f.Close())
}

var mountInfo = "/proc/self/mountinfo" // replaced in tests

// mountAt returns what is mounted at path, "" for nothing: a device, followed by
// the directory of it that appears there if that isn't the top, as with a bind
// mount. The last entry for path is the one that is seen.
func mountAt(path string) (string, error) {
	data, err := os.ReadFile(mountInfo)
	if err != nil {
		return "", err
	}
	src := ""
	for line := range strings.Lines(string(data)) {
		// id parent major:minor root mountpoint options... - type source options
		mount, fs, _ := strings.Cut(line, " - ")
		m, f := strings.Fields(mount), strings.Fields(fs)
		if len(m) >= 5 && len(f) >= 2 && m[4] == path {
			src = f[1] + strings.TrimSuffix(m[3], "/")
		}
	}
	return src, nil
}
