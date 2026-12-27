package appliance

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cwedgwood/glitr/lio"
)

// maxLUN is the highest LUN a caller may ask for, so that one the kernel would
// refuse is never recorded.
const maxLUN = 16383

// ConnInfo is what a client needs to connect to a mapped volume.
type ConnInfo struct {
	TargetIQN string       `json:"target_iqn"`
	Portals   []lio.Portal `json:"portals"`
	LUN       int          `json:"lun"`
	Wwid      string       `json:"wwid"`
}

// connInfo is what an initiator needs to reach a mapped volume. Caller must
// hold c.mu.
func (c *Coordinator) connInfo(o *Object, lun int) ConnInfo {
	return ConnInfo{
		TargetIQN: c.cfg.TargetIQN,
		Portals:   c.portals(),
		LUN:       lun, Wwid: Wwid(o.WWN),
	}
}

// CreateHost registers a host, or returns the existing one, with created false,
// when the name is taken by a host with the same bindings in any order.
func (c *Coordinator) CreateHost(ctx context.Context, name string, iqns []string) (h Host, created bool, err error) {
	ev := c.beginOp(ctx, eventHostCreate, "resource_name", name, "iqn_count", len(iqns))
	defer func() { ev.set("created", created).finish(err) }()

	if err := checkName(name); err != nil {
		return Host{}, false, err
	}
	ctx, err = c.lockFor(ctx)
	if err != nil {
		return Host{}, false, err
	}
	defer c.mu.Unlock()

	if existing := c.hostByName(name); existing != nil {
		want := append([]string(nil), iqns...)
		got := append([]string(nil), existing.Bindings.IQNs...)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			return Host{}, false, statusErrCode(http.StatusConflict, CodeConfigurationMismatch,
				"host %q already exists with bindings %v, not %v", name, existing.Bindings.IQNs, iqns)
		}
		ev.set("resource_id", existing.UUID)
		if err := c.settle(ctx, ev); err != nil {
			return Host{}, false, err
		}
		return copyHost(*existing), false, nil
	}
	if err := checkNewName(name); err != nil {
		return Host{}, false, err
	}
	if err := c.checkIQNs(iqns, ""); err != nil {
		return Host{}, false, err
	}
	uuid := newUUID()
	ev.set("resource_id", uuid)
	var newHost Host
	if err := c.commit(ctx, ev, func() error {
		h := &Host{UUID: uuid, Name: name,
			Bindings: Bindings{IQNs: append([]string(nil), iqns...)}}
		c.st.Hosts = append(c.st.Hosts, h)
		newHost = *h
		return nil
	}); err != nil {
		return Host{}, false, err
	}
	return copyHost(newHost), true, nil
}

// checkIQNs validates a proposed binding set, ignoring ownership by exceptHost
// so a host keeping a binding it already holds is not a conflict with itself.
// Caller must hold c.mu.
func (c *Coordinator) checkIQNs(iqns []string, exceptHost string) error {
	seen := map[string]bool{}
	for _, q := range iqns {
		if !lio.ValidInitiatorIQN(q) {
			return statusErrCode(http.StatusBadRequest, CodeInvalidInput,
				"invalid initiator IQN %q (must start with iqn.)", q)
		}
		if seen[q] {
			return statusErrCode(http.StatusBadRequest, CodeInvalidInput,
				"duplicate initiator IQN %q in request", q)
		}
		seen[q] = true
		if owner := c.iqnOwner(q, exceptHost); owner != "" {
			return statusErrCode(http.StatusConflict, CodeAlreadyExists,
				"iqn %s is already bound to host %s", q, owner)
		}
	}
	return nil
}

// ListHosts returns every host.
func (c *Coordinator) ListHosts() []Host {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []Host{}
	for _, h := range c.st.Hosts {
		out = append(out, copyHost(*h))
	}
	return out
}

// GetHost returns one host by name, or by uuid.
func (c *Coordinator) GetHost(ref string) (Host, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, err := c.resolveHost(ref)
	if err != nil {
		return Host{}, err
	}
	return copyHost(*h), nil
}

// RenameHost changes a host's name, keeping its uuid, bindings and connections.
func (c *Coordinator) RenameHost(ctx context.Context, ref, newName string) (h Host, err error) {
	ev := c.beginOp(ctx, eventHostRename, "new_name", newName, "ref", ref)
	defer func() { ev.finish(err) }()

	if err := checkName(newName); err != nil {
		return Host{}, err
	}
	ctx, err = c.lockFor(ctx)
	if err != nil {
		return Host{}, err
	}
	defer c.mu.Unlock()

	target, err := c.resolveHost(ref)
	if err != nil {
		return Host{}, err
	}
	ev.set("resource_id", target.UUID, "old_name", target.Name)
	if target.Name == newName {
		if err := c.confirmRecorded(ctx); err != nil {
			return Host{}, err
		}
		return copyHost(*target), nil
	}
	if c.hostByName(newName) != nil {
		return Host{}, nameTaken("host", newName)
	}
	if err := checkNewName(newName); err != nil {
		return Host{}, err
	}
	if err := c.persistOnly(ctx, ev, func() error {
		target.Name = newName
		return nil
	}); err != nil {
		return Host{}, err
	}
	return copyHost(*target), nil
}

// SetBindings replaces, adds to, or removes from a host's bindings. An
// initiator that is dropped loses its access, and the kernel releases any
// reservation it holds; the warning says so.
func (c *Coordinator) SetBindings(ctx context.Context, ref string, replace, add, remove []string) (h Host, warning string, err error) {
	ev := c.beginOp(ctx, eventHostBindings, "ref", ref)
	defer func() { ev.finish(err) }()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return Host{}, "", err
	}
	defer c.mu.Unlock()

	host, err := c.resolveHost(ref)
	if err != nil {
		return Host{}, "", err
	}

	ev.set("resource_name", host.Name, "resource_id", host.UUID)

	next := slices.Clone(host.Bindings.IQNs)
	if replace != nil {
		next = slices.Clone(replace)
	}
	for _, q := range add {
		if !slices.Contains(next, q) {
			next = append(next, q)
		}
	}
	next = without(next, remove)
	if err := c.checkIQNs(next, host.UUID); err != nil {
		return Host{}, "", err
	}

	dropped := without(host.Bindings.IQNs, next)

	// Read before the change, while these bindings still have their ACLs, but
	// after any change still owed to the kernel, which may move a reservation.
	if err := c.healIfDegraded(ctx, ev); err != nil {
		return Host{}, "", err
	}
	var risks []*fenceRisk
	if len(dropped) > 0 {
		for _, cn := range c.connectionsOf(host.UUID) {
			if r := c.fenceRiskOf(cn.ObjectUUID, dropped,
				fmt.Sprintf("removing %s from host %q (object %s)",
					strings.Join(dropped, ", "), host.Name, cn.ObjectUUID)); r != nil {
				risks = append(risks, r)
			}
		}
	}

	err = c.commit(ctx, ev, func() error {
		host.Bindings.IQNs = next
		return nil
	})
	warning = c.reportFenceRisks(ctx, ev, risks, "host", host.Name, host.UUID)
	if err != nil {
		return Host{}, warning, err
	}
	return copyHost(*host), warning, nil
}

// DeleteHost removes a host. Refused while it has connections.
func (c *Coordinator) DeleteHost(ctx context.Context, ref string) (err error) {
	ev := c.beginOp(ctx, eventHostDelete, "ref", ref)
	defer func() { ev.finish(err) }()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return err
	}
	defer c.mu.Unlock()

	h, err := c.resolveHost(ref)
	if err != nil {
		return err
	}
	ev.set("resource_name", h.Name, "resource_id", h.UUID)
	if len(c.connectionsOf(h.UUID)) > 0 {
		return statusErrCode(http.StatusConflict, CodeResourceConnected,
			"host %q has connections; disconnect first", h.Name)
	}
	return c.commit(ctx, ev, func() error {
		c.st.Hosts = slices.DeleteFunc(c.st.Hosts, func(x *Host) bool { return x.UUID == h.UUID })
		return nil
	})
}

// Connect exports an object to a host at a LUN. The caller has to choose the
// LUN: in a cluster an object usually has to have the same one on every node,
// which the appliance can't arrange one connection at a time.
//
// Repeating a connect at the same LUN returns the same details, with created
// false. created is true with an error if the connection was made but the
// object is held.
func (c *Coordinator) Connect(ctx context.Context, kind Kind, objectRef, hostRef string, lun int, lunGiven bool) (info ConnInfo, created bool, err error) {
	ev := c.beginOp(ctx, eventConnectionCreate,
		"object_name", objectRef, "object_kind", string(kind), "host_name", hostRef)
	if lunGiven {
		ev.set("lun", lun)
	}
	defer func() { ev.set("created", created).finish(err) }()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return ConnInfo{}, false, err
	}
	defer c.mu.Unlock()

	o, err := c.resolveObject(kind, objectRef)
	if err != nil {
		return ConnInfo{}, false, err
	}
	if err := c.checkReady(ctx, o); err != nil {
		return ConnInfo{}, false, err
	}
	ev.set("object_id", o.UUID, "wwn", o.WWN)
	if c.holds[o.UUID].clear == clearFailed {
		return ConnInfo{}, false, statusErrCode(http.StatusConflict, CodeUnsupportedState,
			"%s %q is not presented to any initiator until a clear of its reservation "+
				"succeeds; re-run the clear, then connect it", o.Kind, o.Name)
	}
	h, err := c.resolveHost(hostRef)
	if err != nil {
		return ConnInfo{}, false, err
	}
	ev.set("host_id", h.UUID)
	if !lunGiven {
		return ConnInfo{}, false, statusErrCode(http.StatusBadRequest, CodeLUNRequired,
			"a lun is required: the appliance does not assign one, because in a "+
				"cluster the same object usually has to appear at the same lun on every node")
	}
	if lun < 0 || lun > maxLUN {
		return ConnInfo{}, false, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
			"invalid lun %d (must be 0..%d)", lun, maxLUN)
	}

	for _, cn := range c.st.Connections {
		if cn.ObjectUUID == o.UUID && cn.HostUUID == h.UUID {
			if cn.LUN == lun {
				if err := c.settle(ctx, ev); err != nil {
					return ConnInfo{}, false, err
				}
				if err := c.checkHeld(o); err != nil {
					return ConnInfo{}, false, err
				}
				return c.connInfo(o, cn.LUN), false, nil
			}
			// Remapping would change the device under an initiator that is
			// using it.
			return ConnInfo{}, false, statusErrCode(http.StatusConflict, CodeConfigurationMismatch,
				"%s %q is already connected to host %q at lun %d, not %d",
				o.Kind, o.Name, h.Name, cn.LUN, lun)
		}
		if cn.HostUUID == h.UUID && cn.LUN == lun {
			return ConnInfo{}, false, statusErrCode(http.StatusConflict, CodeLUNConflict,
				"lun %d is already in use on host %q", lun, h.Name)
		}
	}

	if err := c.commit(ctx, ev, func() error {
		return c.addConnection(o, &Connection{ObjectUUID: o.UUID, HostUUID: h.UUID, LUN: lun})
	}); err != nil {
		return ConnInfo{}, false, err
	}
	if err := c.checkHeld(o); err != nil {
		return ConnInfo{}, true, err
	}
	return c.connInfo(o, lun), true, nil
}

// Disconnect withdraws an object from a host. It returns a warning, rather than
// refusing, when this releases a SCSI-3 reservation the host held: it must be
// possible to detach a host that is dead. Disconnecting what is not connected
// succeeds.
func (c *Coordinator) Disconnect(ctx context.Context, kind Kind, objectRef, hostRef string) (warning string, err error) {
	ev := c.beginOp(ctx, eventConnectionDelete,
		"object_name", objectRef, "object_kind", string(kind), "host_name", hostRef)
	defer func() { ev.finish(err) }()

	ctx, err = c.lockFor(ctx)
	if err != nil {
		return "", err
	}
	defer c.mu.Unlock()

	o, err := c.resolveObject(kind, objectRef)
	if err != nil {
		return "", err
	}
	h, err := c.resolveHost(hostRef)
	if err != nil {
		return "", err
	}
	if err := c.healIfDegraded(ctx, ev); err != nil {
		return "", err
	}
	connected := func(cn *Connection) bool { return cn.ObjectUUID == o.UUID && cn.HostUUID == h.UUID }
	if !slices.ContainsFunc(c.st.Connections, connected) {
		return "", c.confirmRecorded(ctx)
	}

	var risks []*fenceRisk
	if r := c.fenceRiskOf(o.UUID, h.Bindings.IQNs,
		fmt.Sprintf("disconnecting host %q from object %s", h.Name, o.UUID)); r != nil {
		risks = append(risks, r)
	}
	err = c.commit(ctx, ev, func() error {
		c.st.Connections = slices.DeleteFunc(c.st.Connections, connected)
		c.pruneExports()
		return nil
	})
	return c.reportFenceRisks(ctx, ev, risks, string(o.Kind), o.Name, o.UUID), err
}

// ConnectionView is one connection as a caller sees it: names, not just UUIDs.
type ConnectionView struct {
	Object     string `json:"object"`
	ObjectKind Kind   `json:"object_kind"`
	ObjectUUID string `json:"object_uuid"`
	Host       string `json:"host"`
	HostUUID   string `json:"host_uuid"`
	LUN        int    `json:"lun"`
	TargetIQN  string `json:"target_iqn"`
	Wwid       string `json:"wwid"`
}

// ListConnections returns the recorded connections, optionally only those of
// one object or host. An empty objectKind looks for objectRef among volumes and
// snapshots, and refuses a name that is both.
func (c *Coordinator) ListConnections(objectRef string, objectKind Kind, hostRef string) ([]ConnectionView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var wantObj, wantHost string
	if objectRef != "" {
		kinds := []Kind{objectKind}
		switch objectKind {
		case KindVolume, KindSnapshot:
		case "":
			kinds = []Kind{KindVolume, KindSnapshot}
		default:
			return nil, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
				"unknown object_kind %q (use %q or %q)", objectKind, KindVolume, KindSnapshot)
		}
		for _, kind := range kinds {
			o, err := c.resolveObject(kind, objectRef)
			switch {
			case isNotFound(err):
				continue
			case err != nil:
				return nil, err
			case wantObj != "":
				return nil, statusErrCode(http.StatusBadRequest, CodeInvalidInput,
					"%q names both a volume and a snapshot; say which with object_kind", objectRef)
			}
			wantObj = o.UUID
		}
		if wantObj == "" {
			return []ConnectionView{}, nil
		}
	}
	if hostRef != "" {
		h, err := c.resolveHost(hostRef)
		if isNotFound(err) {
			return []ConnectionView{}, nil
		}
		if err != nil {
			return nil, err
		}
		wantHost = h.UUID
	}

	out := []ConnectionView{}
	for _, cn := range c.st.Connections {
		if wantObj != "" && cn.ObjectUUID != wantObj {
			continue
		}
		if wantHost != "" && cn.HostUUID != wantHost {
			continue
		}
		o := c.object(cn.ObjectUUID)
		out = append(out, ConnectionView{
			Object:     o.Name,
			ObjectUUID: o.UUID,
			ObjectKind: o.Kind,
			Host:       c.host(cn.HostUUID).Name,
			HostUUID:   cn.HostUUID,
			LUN:        cn.LUN,
			TargetIQN:  c.cfg.TargetIQN,
			Wwid:       Wwid(o.WWN),
		})
	}
	return out, nil
}

// iqnOwner returns the host UUID that owns iqn (excluding exceptHost), or "".
func (c *Coordinator) iqnOwner(iqn, exceptHost string) string {
	for _, h := range c.st.Hosts {
		if h.UUID == exceptHost {
			continue
		}
		if slices.Contains(h.Bindings.IQNs, iqn) {
			return h.UUID
		}
	}
	return ""
}
