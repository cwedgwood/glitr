// Package appliance is a control plane: it serves stored volumes over iSCSI and
// has a REST API. It owns the volumes, snapshots, hosts, connections and target
// configuration. It reaches the kernel only through package lio, and the bytes
// only through package storage.
//
// It is an example of building on those packages rather than a product. The
// parts worth borrowing are how it reconciles and how it treats reservations,
// not the REST API or the object model.
//
// The appliance is the only writer of the LIO tree. A change takes the lock, is
// saved in one JSON file, the database, and is then brought to the kernel by
// reconciling it with the whole desired state. Startup does the same, so a
// change that was saved and not applied is applied then.
//
// A volume or snapshot has its bytes made before it is recorded, and removed
// after its record is. A crash in between leaves bytes without a record, which
// the next start sets aside.
//
// An object whose saved SCSI-3 reservation is not known to be in force is left
// out of the kernel: a volume that is offline can be recovered, and one that
// two hosts wrote to can't. See hold.
package appliance

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/storage"
)

// newUUID returns a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	rand.Read(b[:]) // it never fails
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// newIdentity mints an object's UUID, and the WWN derived from it by which an
// initiator identifies the device: 16 hex digits, as vpd_unit_serial takes.
func newIdentity() (uuid, wwn string) {
	uuid = newUUID()
	return uuid, strings.ReplaceAll(uuid[:18], "-", "")
}

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// validUUID reports whether s is a UUID as newUUID writes it.
func validUUID(s string) bool { return canonicalUUID.MatchString(s) }

// lowerHex reports whether s is n lowercase hex digits.
func lowerHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}

// Config is the appliance's configuration. It has one target with one portal
// group: a second target is a second appliance.
type Config struct {
	// TargetIQN is the name asked for. The recorded one wins, and replaces it
	// at startup. Empty derives one from the machine: see [DeriveTargetIQN].
	TargetIQN string `json:"target_iqn"`
	// MachineIDPath is where the machine ID is read from. Empty means
	// [DefaultMachineIDPath].
	MachineIDPath string `json:"-"`
	// Portals are the endpoints the target listens on, each with its own port.
	// They are recorded at the first start; after that the record wins.
	Portals []lio.Portal `json:"portals"`
	// DBRoot is the kernel's target database root (configfs dbroot, normally
	// /var/target), where it saves SCSI-3 reservations as pr/aptpl_<wwn>. Empty
	// means that they are neither restored nor discarded.
	DBRoot string `json:"db_root"`

	// WriteBack makes volumes acknowledge a write from the page cache, and
	// advertise a volatile write cache (WCE=1).
	//
	// It is off by default, unlike in many fileio configurations. A disk array
	// that advertises a write cache backs it with a battery; this one is host
	// memory, and SCSI gives an initiator no way to tell the two apart. A power
	// failure loses what was not flushed.
	//
	// It is not simply the faster choice. When measured, small writes that are
	// never flushed were much faster with it, and small writes that are flushed
	// were much slower, being a write and then a flush instead of one
	// synchronous write. Sequential throughput did not differ.
	//
	// The mode is fixed when a backstore is created, so it is for the whole
	// appliance rather than for a volume.
	WriteBack bool `json:"write_back"`

	// NoUnmap stops volumes advertising UNMAP, so that a guest can't return
	// space it has freed. The backing files are sparse either way. It is for a
	// backing filesystem that can't punch holes, on which the kernel fails each
	// UNMAP.
	NoUnmap bool `json:"no_unmap"`

	// Logger receives the appliance's events. Nil means [slog.Default].
	Logger *slog.Logger `json:"-"`
}

// Coordinator is the single-writer control plane.
type Coordinator struct {
	mu     sync.Mutex
	store  *storage.Store
	lio    *lio.Manager
	cfg    Config
	dbPath string
	st     db
	log    *slog.Logger
	// dbSynced says the last db write is known to survive a power failure.
	// False until proven, as a restart may follow a sync that failed.
	// Guarded by mu.
	dbSynced bool
	// applied is what the kernel was last reconciled to, for the next reconcile
	// to work out a delta from. It is nil at startup and after a failure, which
	// makes the next one a full one. Guarded by mu.
	applied *lio.Config
	// fencesPending holds reservations a recorded change will cost once a
	// reconcile succeeds, for that reconcile to report. Guarded by mu.
	fencesPending []*fenceRisk
	// holds says which objects are left out of the kernel, by UUID. Guarded by
	// mu.
	holds map[string]hold
	// lastReconcileErr is the outcome of the last reconcile. After a failure the
	// kernel may not match the database, and the appliance is degraded until one
	// succeeds. Guarded by mu.
	lastReconcileErr error
	// started says that startup is over. Guarded by mu.
	started bool

	// health is what /health serves; see publish.
	health atomic.Pointer[Health]
	// afterPublish logs what a reader should find on /health by then. Guarded by
	// mu.
	afterPublish []func()
}

// Open loads the database and brings the kernel to it. It fails, rather than
// serving something else, if the database, the backing files or the saved
// reservations are not what the appliance left behind.
func Open(root string, store *storage.Store, m *lio.Manager, cfg Config) (*Coordinator, error) {
	if store == nil {
		return nil, errors.New("appliance: nil storage store")
	}
	if m == nil {
		return nil, errors.New("appliance: nil lio manager")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	c := &Coordinator{
		store:  store,
		lio:    m,
		cfg:    cfg,
		log:    cfg.Logger,
		dbPath: filepath.Join(root, "appliance.json"),
		st:     db{Version: dbVersion, Exports: map[string]int{}},
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	existed, err := c.load()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.adoptStorage(existed); err != nil {
		return nil, err
	}
	if err := c.adoptIdentity(); err != nil {
		return nil, err
	}
	if err := c.adoptPRStore(); err != nil {
		return nil, err
	}
	if c.cfg.DBRoot != "" {
		m.SetSavedReservations(c.savedReservations)
	}
	rep, err := c.reconcile(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	c.logReplayApplied(context.Background(), rep)
	c.logOrphanPRState()
	// After the reconcile, so that a -portals the kernel rejects can still be
	// corrected: once recorded, the record would win over the flag.
	if err := c.adoptPortals(); err != nil {
		return nil, err
	}
	c.started = true
	return c, nil
}

// lockFor takes c.mu for an operation that changes something, unless ctx ended while
// it waited: the caller was told that it failed, and may have undone it since. The
// operation runs under the context returned, which has the values of ctx and never
// ends, because a write to configfs can't be interrupted and a change must not stop
// halfway. On an error c.mu is not held.
func (c *Coordinator) lockFor(ctx context.Context) (context.Context, error) {
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return ctx, statusErrWrap(http.StatusRequestTimeout, CodeRequestAbandoned, err,
			"nothing was changed: the caller had gone before the operation could start (%v)", err)
	}
	return applog.Observability(ctx), nil
}

// Validate checks what comes from flags or a configuration file, so that a
// mistake is reported by its setting. The kernel would refuse most of it with a
// bare EINVAL.
func (c Config) Validate() error {
	if c.TargetIQN != "" && !lio.ValidTargetIQN(c.TargetIQN) {
		return fmt.Errorf("appliance: target IQN %q is not usable: it must start with "+
			"iqn. or naa. and contain no '/', spaces or control characters (-iqn)",
			c.TargetIQN)
	}
	if len(c.Portals) == 0 {
		return errors.New("appliance: at least one portal address is required (-portals)")
	}
	for i, p := range c.Portals {
		if !p.IP.IsValid() {
			return errors.New("appliance: a portal has no address -- check for a stray " +
				"comma in -portals")
		}
		if p.Port == 0 {
			return fmt.Errorf("appliance: portal %s has no port (-portals)", p.IP)
		}
		if slices.Contains(c.Portals[:i], p) {
			return fmt.Errorf("appliance: portal %s is listed twice, possibly written two "+
				"different ways -- one address has many spellings and the kernel binds "+
				"it once (-portals)", p)
		}
	}
	if err := checkPortalOverlap(c.Portals); err != nil {
		return err
	}
	// A relative path would depend on the working directory.
	if c.DBRoot != "" && !filepath.IsAbs(c.DBRoot) {
		return fmt.Errorf("appliance: db root %q must be an absolute path", c.DBRoot)
	}
	return nil
}
