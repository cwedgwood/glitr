package appliance

import (
	"cmp"
	"net/http"
	"slices"
	"time"

	"github.com/cwedgwood/glitr/lio"
)

// The appliance's object model. Callers address things by name; LIO knows only
// WWNs, initiator IQNs, ACLs and LUN indexes. Identity is a UUID, minted here
// and never reused. A name is unique within its kind and can be changed,
// because nothing keys off it.

// Kind is the namespace an object's name is in: a volume and a snapshot may
// have the same name, as CSI requires.
type Kind string

const (
	KindVolume   Kind = "volume"
	KindSnapshot Kind = "snapshot"
)

// Object is a block device the appliance can present: a volume or a snapshot.
// The kind matters only to where its name is looked up and where it is listed.
type Object struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
	Kind Kind   `json:"kind"`
	// WWN is what an initiator identifies the device by. It never changes,
	// except by [Reinit].
	WWN       string    `json:"wwn"`
	Capacity  int64     `json:"capacity"`
	BlockSize int       `json:"block_size"`
	Created   time.Time `json:"created"`
	State     string    `json:"state"`
	// Source is the UUID of the object this was copied from, if any. A clone
	// has one as well as a snapshot does.
	Source string `json:"source,omitempty"`
}

// Bindings are the identities that let an initiator log in as a host. It is a
// struct so that another fabric's can be added.
type Bindings struct {
	IQNs []string `json:"iqns,omitempty"`
}

// Host is an initiator, as the appliance models it. In LIO it becomes one ACL
// per binding. It may have none, if it is registered before its initiator's
// identity is known.
type Host struct {
	UUID     string   `json:"uuid"`
	Name     string   `json:"name"`
	Bindings Bindings `json:"bindings"`
}

// Connection exports one object to one host at one LUN, which the caller chose.
type Connection struct {
	ObjectUUID string `json:"object_uuid"`
	HostUUID   string `json:"host_uuid"`
	LUN        int    `json:"lun"`
}

// db is the appliance's entire durable state: one document, one writer,
// replaced atomically.
type db struct {
	// Version is the on-disk schema version. An older or newer one is refused:
	// see [Coordinator.checkVersion].
	Version     int            `json:"version"`
	Objects     []*Object      `json:"objects"`
	Hosts       []*Host        `json:"hosts"`
	Connections []*Connection  `json:"connections"`
	Exports     map[string]int `json:"exports"` // object uuid -> TPG LUN index
	// Portals is what the target listens on. Empty means "not recorded", and
	// the next start takes the flag.
	Portals []lio.Portal `json:"portals"`
	// TargetIQN is what this appliance is called on the fabric. Empty means
	// "not recorded": see [Coordinator.adoptIdentity].
	TargetIQN string `json:"target_iqn,omitempty"`
	// MachineID is the machine this database was made on, so that a copy of it
	// on another can be refused. Empty means that the host had none.
	MachineID string `json:"machine_id,omitempty"`
	// PRStore identifies the directory the kernel saves reservations in, as
	// written there too. Without it an empty directory that has taken that
	// one's place would read as "nothing was reserved". Empty means "not
	// recorded", and is recorded by the next start.
	PRStore string `json:"pr_store,omitempty"`
	// Detached names, per object UUID, initiators whose registrations in a
	// saved reservation file are over. See [detachment].
	Detached map[string]detachment `json:"detached,omitempty"`
}

// detachment names initiators a caller took an object away from, whether or
// not they have been given it back. Losing its mapping ends an initiator's
// registrations, but the kernel leaves them in the saved file until the next
// PR command.
//
// It does not say the reservation ended: an All Registrants one passes to
// another registered initiator, and the file still names the old holder.
type detachment struct {
	// SavedPR is the write of the saved file this applies to, from
	// [savedPRVersion]. It explains nothing about any other.
	SavedPR    string   `json:"saved_pr"`
	Initiators []string `json:"initiators"`
}

// dbVersion is the current on-disk schema version.
const dbVersion = 1

// find returns the first record that is accepts, or nil.
func find[T any](records []*T, is func(*T) bool) *T {
	if i := slices.IndexFunc(records, is); i >= 0 {
		return records[i]
	}
	return nil
}

// These find a record by UUID or by name, or return nil. A name is unique only
// within its kind. Caller must hold c.mu.

func (c *Coordinator) object(uuid string) *Object {
	return find(c.st.Objects, func(o *Object) bool { return o.UUID == uuid })
}

func (c *Coordinator) objectByName(kind Kind, name string) *Object {
	return find(c.st.Objects, func(o *Object) bool { return o.Kind == kind && o.Name == name })
}

func (c *Coordinator) host(uuid string) *Host {
	return find(c.st.Hosts, func(h *Host) bool { return h.UUID == uuid })
}

func (c *Coordinator) hostByName(name string) *Host {
	return find(c.st.Hosts, func(h *Host) bool { return h.Name == name })
}

// resolveObject finds an object of a kind by name, or else by UUID.
//
// A database written before checkNewName existed can hold a name that is
// another object's UUID. That reference is refused: either answer could delete
// or map the wrong one. Caller must hold c.mu.
func (c *Coordinator) resolveObject(kind Kind, ref string) (*Object, error) {
	named, id := c.objectByName(kind, ref), c.object(ref)
	if id != nil && id.Kind != kind {
		id = nil
	}
	if named != nil && id != nil && named != id {
		return nil, ambiguousRef(string(kind), ref, named.UUID, id.Name)
	}
	if o := cmp.Or(named, id); o != nil {
		return o, nil
	}
	return nil, notFound(string(kind), ref)
}

// resolveHost finds a host by name, falling back to a UUID match, and refuses
// an ambiguous reference as resolveObject does. Caller must hold c.mu.
func (c *Coordinator) resolveHost(ref string) (*Host, error) {
	named, id := c.hostByName(ref), c.host(ref)
	if named != nil && id != nil && named != id {
		return nil, ambiguousRef("host", ref, named.UUID, id.Name)
	}
	if h := cmp.Or(named, id); h != nil {
		return h, nil
	}
	return nil, notFound("host", ref)
}

func isNotFound(err error) bool { return err != nil && asStatus(err).Code == http.StatusNotFound }

// connectionsOf returns every connection of an object or of a host. Caller must
// hold c.mu.
func (c *Coordinator) connectionsOf(uuid string) []*Connection {
	var out []*Connection
	for _, cn := range c.st.Connections {
		if cn.ObjectUUID == uuid || cn.HostUUID == uuid {
			out = append(out, cn)
		}
	}
	return out
}

func copyHost(h Host) Host {
	h.Bindings.IQNs = slices.Clone(h.Bindings.IQNs)
	return h
}
