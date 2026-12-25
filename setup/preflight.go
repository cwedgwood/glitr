package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Status is the result of one check.
type Status string

const (
	OK    Status = "OK"
	Warn  Status = "WARN"
	Fatal Status = "FATAL" // the appliance cannot run until this is fixed
)

// Check is one preflight result.
type Check struct {
	Name   string
	Status Status
	Detail string // what was found and, on failure, how to fix it
}

// Report is the full preflight result.
type Report []Check

// Fprint writes a human-readable report. Returns whether any check was FATAL.
func (r Report) Fprint(w io.Writer) bool {
	count := map[Status]int{}
	for _, c := range r {
		count[c.Status]++
		fmt.Fprintf(w, "  [%-5s] %-24s %s\n", c.Status, c.Name, c.Detail)
	}
	switch {
	case count[Fatal] > 0:
		fmt.Fprintln(w, "\nRESULT: NOT READY — resolve the FATAL items above.")
	case count[Warn] > 0:
		fmt.Fprintf(w, "\nRESULT: READY with %d warning(s).\n", count[Warn])
	default:
		fmt.Fprintln(w, "\nRESULT: READY.")
	}
	return count[Fatal] > 0
}

// Options says how the appliance is, or will be, served.
type Options struct {
	ISCSIPort  int    // iSCSI portal port, 0 to leave it out
	RESTListen string // REST listen address (host:port)
	Runtime    bool   // ask the running appliance how it is, instead of looking at the ports
}

// lioModules are the kernel target modules the appliance needs.
var lioModules = []string{"target_core_mod", "iscsi_target_mod", "target_core_file"}

// targetcliUnits restore targetcli's configuration at boot.
var targetcliUnits = []string{"target.service", "rtslib-fb-targetctl.service"}

// conflictingUnits write the kernel's one LIO tree and clear it when stopped,
// which starting applianced does to them.
var conflictingUnits = append(slices.Clone(targetcliUnits), lishUnit)

// lishUnit restores a saved configuration at boot. Setup does not mask it: it
// is the operator's own.
const lishUnit = "lish.service"

// Preflight looks, without changing anything, for what would keep this host from
// serving. What setup-system makes itself is not reported as missing.
func Preflight(opts Options) Report {
	var r Report
	add := func(name string, status Status, detail string) { r = append(r, Check{name, status, detail}) }

	for _, m := range lioModules {
		if moduleFound(m) {
			add("module:"+m, OK, "loaded or available")
		} else {
			add("module:"+m, Fatal, "this kernel does not have it")
		}
	}
	for _, u := range conflictingUnits {
		switch why, err := conflict(u); {
		case err != nil:
			add("conflict:"+u, Warn, err.Error())
		case why != "":
			add("conflict:"+u, Fatal, why)
		default:
			add("conflict:"+u, OK, "none")
		}
	}
	if opts.Runtime {
		status, detail := checkHealth(opts.RESTListen)
		add("appliance-health", status, detail)
		return r
	}
	if opts.ISCSIPort != 0 {
		status, detail := checkPort(fmt.Sprintf(":%d", opts.ISCSIPort))
		add("port:iscsi", status, detail)
	}
	if opts.RESTListen != "" {
		status, detail := checkPort(opts.RESTListen)
		add("port:rest", status, detail)
	}
	return r
}

// checkPort reports whether addr can be served. In use is only a warning,
// because both ports are in use while the appliance runs.
func checkPort(addr string) (Status, string) {
	ln, err := net.Listen("tcp", addr)
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return Warn, addr + " is in use: as it should be if applianced is running (ask it with -runtime), " +
			"and otherwise another service has it"
	case err != nil:
		return Fatal, addr + " is not bindable: " + err.Error()
	}
	ln.Close()
	return OK, addr + " is free"
}

// checkHealth asks the appliance that serves on listen how it is. Dialing the
// unspecified address, in any spelling, reaches this host.
func checkHealth(listen string) (Status, string) {
	// "/v1" is appliance.APIPrefix, which is in a layer above this one.
	url := "http://" + listen + "/v1/health"
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return Fatal, "appliance not responding: " + err.Error()
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return Fatal, "appliance not responding: " + err.Error()
	}
	var body struct{ Status string }
	if err := json.Unmarshal(data, &body); err != nil {
		return Fatal, fmt.Sprintf("%s answered HTTP %d, but not as an appliance does: %v", url, resp.StatusCode, err)
	}
	detail := fmt.Sprintf("%s: HTTP %d %s", url, resp.StatusCode, strings.TrimSpace(string(data)))
	switch {
	case resp.StatusCode == http.StatusOK && body.Status == "ok":
		return OK, detail
	case resp.StatusCode == http.StatusOK && body.Status == "warning":
		return Warn, detail
	}
	return Fatal, detail
}

// moduleFound reports whether module name is loaded, or there to be loaded.
func moduleFound(name string) bool {
	if _, err := os.Stat("/sys/module/" + name); err == nil {
		return true
	}
	_, err := run("modinfo", "-F", "filename", name)
	return err == nil
}

// conflict says how unit competes with applianced for the kernel's one LIO tree,
// "" if it doesn't.
func conflict(unit string) (string, error) {
	out, err := run("systemctl", "show", "--property=ActiveState,UnitFileState", unit)
	props := strings.Fields(out)
	has := func(p string) bool { return slices.Contains(props, p) }
	switch {
	case err != nil:
		return "", fmt.Errorf("cannot tell whether %s is running or enabled: %w", unit, err)
	case !strings.Contains(out, "ActiveState="):
		return "", fmt.Errorf("cannot tell whether %s is running or enabled: systemctl show said %q", unit, out)
	case !has("ActiveState=inactive") && !has("ActiveState=failed"):
		return "is active, and stopping it removes its exports: save what you need from it, then run " +
			"`systemctl disable --now " + unit + "`", nil
	case unit == lishUnit && (has("UnitFileState=enabled") || has("UnitFileState=enabled-runtime")):
		return "is enabled, so it would start at the next boot: run `systemctl disable " + unit + "`", nil
	}
	return "", nil
}
