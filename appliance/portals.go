package appliance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// adoptPortals records the configured portals if none are recorded. Otherwise
// the record wins, because a list set through the API must outlast a restart,
// and a flag that differs from it is reported. Caller must hold c.mu.
func (c *Coordinator) adoptPortals() error {
	if len(c.st.Portals) == 0 {
		c.st.Portals = slices.Clone(c.cfg.Portals)
		if err := c.persist(context.Background(), nil); err != nil {
			return fmt.Errorf("recording the initial portal list: %w", err)
		}
		return nil
	}
	if !samePortalSet(c.st.Portals, c.cfg.Portals) {
		msg := fmt.Sprintf(
			"the -portals flag says %s but the recorded portals are %s; "+
				"the record wins. Change portals through the API, or clear "+
				"the portals field in appliance.json to re-adopt the flag",
			portalsText(c.cfg.Portals), portalsText(c.st.Portals))
		c.publish(context.Background(), func(h *Health) { h.PortalFlagIgnored = msg })
		applog.Notice(context.Background(), c.logger(), eventConfigIgnored, msg,
			"setting", "portals",
			"flag_value", portalsText(c.cfg.Portals),
			"recorded_value", portalsText(c.st.Portals))
	}
	return nil
}

// samePortalSet reports whether two lists have the same portals, in any order.
func samePortalSet(a, b []lio.Portal) bool {
	return len(a) == len(b) && len(without(a, b)) == 0 && len(without(b, a)) == 0
}

func portalsText(ps []lio.Portal) string {
	if len(ps) == 0 {
		return "(none)"
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
	}
	return strings.Join(out, ",")
}

// portals returns the recorded portals, or the configured ones until some are
// recorded, which startup does after its reconcile. Caller must hold c.mu.
func (c *Coordinator) portals() []lio.Portal {
	if len(c.st.Portals) == 0 {
		return slices.Clone(c.cfg.Portals)
	}
	return slices.Clone(c.st.Portals)
}

// SetPortals replaces the target's portals, and records them once the kernel
// has them.
func (c *Coordinator) SetPortals(ctx context.Context, portals []lio.Portal) (out []lio.Portal, err error) {
	ev := c.beginOp(ctx, eventTargetPortals, "portals", portalsText(portals))
	defer func() { ev.finish(err) }()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return nil, err
	}
	defer c.mu.Unlock()

	if len(portals) == 0 {
		return nil, statusErr(http.StatusBadRequest,
			"refusing to remove every portal: the target would answer on no "+
				"address and could not be reached to fix it")
	}

	next := Config{TargetIQN: c.cfg.TargetIQN, Portals: portals}
	if err := next.Validate(); err != nil {
		return nil, statusErr(http.StatusBadRequest, "%v", err)
	}

	prev := slices.Clone(c.st.Portals)
	ev.set("previous_portals", portalsText(prev))
	if samePortalSet(prev, portals) {
		if err := c.settle(ctx, ev); err != nil {
			return nil, err
		}
		return c.portals(), nil
	}

	// Recorded only once the kernel has it: startup refuses to run on a list
	// the kernel rejects. Not healed first, because a recorded portal the
	// kernel refuses is a reason to be degraded, and this is what fixes it.
	c.st.Portals = slices.Clone(portals)
	_, err = c.reconcile(ctx, ev)
	if err == nil {
		err = c.persist(ctx, ev)
	}
	if errors.Is(err, errPersistedNotDurable) {
		return nil, fmt.Errorf("portals are now %s and the kernel accepted them, "+
			"but the record may not survive a power failure: %w", portalsText(portals), err)
	}
	if err != nil {
		c.st.Portals = prev
		if _, rerr := c.reconcile(ctx, nil); rerr != nil {
			ev.changed = true
			return nil, statusErr(http.StatusConflict,
				"portals %s were not kept (%v), and the kernel could not be "+
					"returned to the recorded ones, %s (%v); set a working list to recover",
				portalsText(portals), err, portalsText(prev), rerr)
		}
		return nil, statusErr(http.StatusConflict,
			"portals %s were not kept (%v); the previous portals (%s) are "+
				"back in effect", portalsText(portals), err, portalsText(prev))
	}
	c.publish(ctx, func(h *Health) { h.PortalFlagIgnored = "" })
	return c.portals(), nil
}

// Target returns the target's IQN and its portals.
func (c *Coordinator) Target() (string, []lio.Portal) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg.TargetIQN, c.portals()
}

// ParsePortals reads a comma-separated list of portals, each an address or
// address:port, with an IPv6 address in brackets if it has a port. One without
// a port gets defaultPort.
func ParsePortals(spec string, defaultPort uint16) ([]lio.Portal, error) {
	var out []lio.Portal
	for entry := range strings.SplitSeq(spec, ",") {
		p, ok := lio.ParsePortal(entry)
		if !ok {
			return nil, fmt.Errorf("appliance: portal %q is not an address or address:port "+
				"(-portals). Hostnames are not accepted -- the kernel wants a literal "+
				"address, and resolving one here would bind to whatever DNS said at "+
				"startup", entry)
		}
		if p.Port == 0 {
			p.Port = defaultPort
		}
		out = append(out, p)
	}
	return out, nil
}

// checkPortalOverlap refuses a list the kernel can't bind: a wildcard and
// another address it covers, on one port. The socket has SO_REUSEADDR but not
// SO_REUSEPORT (linux v6.6 drivers/target/iscsi/iscsi_target_login.c,
// iscsit_setup_np), so the second bind fails with EADDRINUSE. Configfs shows
// that as EINVAL.
//
// Measured on kernel 6.6.144.1: 0.0.0.0 conflicts with other IPv4 addresses and
// not with IPv6 ones, and :: conflicts with both. With the sysctl
// net.ipv6.bindv6only set, :: would not cover IPv4; the list is refused all the
// same, and naming the addresses works either way.
func checkPortalOverlap(portals []lio.Portal) error {
	for _, w := range portals {
		for _, o := range portals {
			if o.Port == w.Port && o.IP != w.IP && wildcardCovers(w.IP, o.IP) {
				return fmt.Errorf("appliance: portals %s and %s cannot both be bound on port "+
					"%d -- %s is a wildcard that already covers %s, and the kernel refuses "+
					"the second with EADDRINUSE. Use the wildcard alone, or list only "+
					"specific addresses (-portals)",
					w.IP, o.IP, w.Port, w.IP, o.IP)
			}
		}
	}
	return nil
}

// wildcardCovers reports whether w is a wildcard whose binding excludes other.
func wildcardCovers(w, other netip.Addr) bool {
	return w.IsUnspecified() && (w.Is6() || other.Is4())
}
