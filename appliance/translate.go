package appliance

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// slowReconcile is how long a reconcile takes before its phases are logged.
const slowReconcile = 100 * time.Millisecond

// slowCommit is how long a change takes before the split between saving and
// reconciling is logged. Other callers wait that long. Measured normally: 2-4ms
// to save, 45-60ms to reconcile.
const slowCommit = 250 * time.Millisecond

// backstoreName is the LIO backstore name for a volume: "vol_" and all 32 hex
// digits of its UUID, since a shortened one could collide.
func backstoreName(volumeUUID string) string {
	return "vol_" + strings.ReplaceAll(volumeUUID, "-", "")
}

// Wwid returns the device identifier an initiator sees for a WWN: LIO's NAA
// prefix, the 16 hex digits, and zeros up to 32. It is "" for anything else,
// rather than something that looks like an identifier and matches nothing.
func Wwid(wwn string) string {
	if !lowerHex(wwn, 16) {
		return ""
	}
	return "0x6001405" + wwn + "000000000"
}

// maxUnmapBytes bounds a single discard. The kernel frees the whole range in
// one fallocate, and every other write to the volume waits for it. Measured on
// a badly fragmented file that shares blocks with a clone: the longest stall
// was 0.3s at 4MiB, 1.2s at 64MiB and 8.9s at 1GiB. Several of the last,
// queued, approach an initiator's 30s timeout.
const maxUnmapBytes = 64 << 20

// servedSize is the capacity floored to whole blocks, which is what the kernel
// serves whatever it is told (linux v6.6
// drivers/target/target_core_file.c:804-822). Only an old record can end in
// part of a block. The result is at least one block, because validateLoaded
// refuses anything smaller.
func (o *Object) servedSize() int64 {
	return o.Capacity - o.Capacity%int64(o.BlockSize)
}

// desiredLIO is what the kernel should have: one target with one TPG. An object
// held over its reservation is left out unless it is named in try. Caller must
// hold c.mu.
func (c *Coordinator) desiredLIO(try ...string) lio.Config {
	exported := map[string]bool{}
	for _, cn := range c.st.Connections {
		if o := c.object(cn.ObjectUUID); o != nil && o.State == stateReady {
			exported[cn.ObjectUUID] = true
		}
	}
	for uuid, h := range c.holds {
		if h.out() || h.why != nil && !slices.Contains(try, uuid) {
			delete(exported, uuid)
		}
	}

	tpg := lio.TPG{
		Tag:    1,
		Enable: true,
		Attributes: map[string]string{
			"generate_node_acls":      "0",
			"authentication":          "0",
			"demo_mode_write_protect": "0",
		},
	}
	tpg.Portals = c.portals()

	var cfg lio.Config
	for vol := range exported {
		v := c.object(vol)
		// Always there: Connect allocates it, and validateLoaded refuses a
		// record without one.
		idx := c.st.Exports[vol]
		name := backstoreName(vol)
		cfg.Backstores = append(cfg.Backstores, lio.Backstore{
			Type: lio.FileIO, HBA: idx, Name: name,
			Dev: c.store.DiskPath(vol), WWN: v.WWN, Size: v.servedSize(),
			BufferedIO: c.cfg.WriteBack,
			// Stated even when it is the default, so that lio enforces it on
			// every reconcile.
			Attributes: map[string]string{
				"block_size": strconv.Itoa(v.BlockSize),
				// None advertised. The kernel's default for a file is 16384,
				// whatever the block size (linux v6.6
				// drivers/target/target_core_device.c:948,
				// target_core_file.c:196). In the Block Limits page it scales
				// the maximum by the block size but not this
				// (target_core_spc.c:552-563), so at 4096 the optimum, 64MiB,
				// would exceed the maximum, 8MiB. Linux logs a warning about
				// that on every attach.
				//
				// A volume in use can't be changed, so one that is live during
				// an upgrade reports drift until the target restarts.
				"optimal_sectors": "0",
				// This has to match BufferedIO above. The kernel lets them
				// differ (measured on 6.6.144.1), and a volume that buffers
				// writes without saying so loses acknowledged data when the
				// power fails. The backing mode is fixed at creation, so lio
				// holds this to the live mode, not to a changed setting.
				"emulate_write_cache": boolAttr(c.cfg.WriteBack),
				// Whether the initiator may hand space back: UNMAP, and WRITE
				// SAME with the UNMAP bit, by which a guest zeroes a large
				// range. unmap_zeroes_data stays off. A hole does read back as
				// zeros, but that would be a promise about every future store
				// too.
				"emulate_tpu":  boolAttr(!c.cfg.NoUnmap),
				"emulate_tpws": boolAttr(!c.cfg.NoUnmap),
				// The kernel's default for a file is 8192 blocks. At 512 bytes
				// that is 4MiB, so mkfs.xfs, which discards the whole volume
				// first, took more than 5 minutes for 1TiB over a 9ms round
				// trip.
				"max_unmap_lba_count": strconv.Itoa(maxUnmapBytes / v.BlockSize),
				// Save a reservation across a restart of the target even if the
				// initiator didn't ask for it (APTPL). Without this the volume
				// comes back unfenced, with nothing saved to say so. A volume
				// in use can't be changed, as for optimal_sectors.
				"force_pr_aptpl": "1",
			},
		})
		tpg.LUNs = append(tpg.LUNs, lio.LUN{Index: idx, Backstore: name})
	}

	// One ACL per IQN, even for a host with no connections, so that it can log
	// in.
	for _, h := range c.st.Hosts {
		var mls []lio.MappedLUN
		for _, cn := range c.st.Connections {
			if cn.HostUUID == h.UUID && exported[cn.ObjectUUID] {
				mls = append(mls, lio.MappedLUN{Index: cn.LUN, TPGLUN: c.st.Exports[cn.ObjectUUID]})
			}
		}
		for _, iqn := range h.Bindings.IQNs {
			tpg.ACLs = append(tpg.ACLs, lio.ACL{InitiatorIQN: iqn, MappedLUNs: mls})
		}
	}

	cfg.Targets = []lio.Target{{IQN: c.cfg.TargetIQN, TPGs: []lio.TPG{tpg}}}
	return cfg
}

// reconcile brings the kernel to the desired state.
//
// It applies only the difference from what it applied last, if it knows that. A
// full pass costs about 0.75ms per exported volume (measured), which every
// change would otherwise pay. The full pass runs at startup, when the
// difference can't be expressed as a delta, and after any failure, when what
// the kernel has is no longer known.
//
// The outcome goes into op, which may be nil. Caller must hold c.mu.
func (c *Coordinator) reconcile(ctx context.Context, op *opLog) (rep lio.Report, err error) {
	tried := c.worthTrying()
	desired := c.desiredLIO(slices.Collect(maps.Keys(tried))...)

	kind := "full"
	if c.applied != nil {
		if delta, ok := lio.Diff(*c.applied, desired); ok {
			kind = "incremental"
			if rep, err = c.lio.ApplyDelta(desired, delta); errors.Is(err, lio.ErrStaleScope) {
				// The kernel lost what we believed it had.
				applog.Info(ctx, c.logger(), eventReconcileFallback,
					"incremental reconcile refused; falling back to a full reconcile",
					"error", err.Error())
				kind = "full"
			}
		}
	}
	if kind == "full" {
		rep, err = c.lio.Sync(desired)
	}
	defer func() { c.logSlow(ctx, rep, kind) }()
	op.noteReconcile(err)
	if err != nil {
		c.applied = nil
		c.noteHeld(ctx, rep, tried)
		c.noteReconciled(ctx, kind, rep, err, nil, nil, nil)
		return rep, err
	}
	desired = c.settleHeld(ctx, desired, rep, tried)

	// All of it is read before any is published: configfs can block for good,
	// and an "ok" beside the warnings from before would hide a lost fence. A
	// delta's report covers only what it touched.
	unbound, drift := rep.APTPLUnbound, rep.Drift
	if kind == "incremental" {
		unbound, drift = c.lio.VerifyAPTPL(desired), c.lio.VerifyDrift(desired)
	}
	stranded := c.stranded(desired)
	c.applied = appliedView(desired, drift)
	c.noteReconciled(ctx, kind, rep, nil, unbound, stranded, drift)
	// Changes that an earlier failure kept from the kernel have reached it now.
	for _, r := range c.fencesPending {
		c.logFenceOutcome(ctx, r)
	}
	c.fencesPending = nil
	return rep, nil
}

func (c *Coordinator) logSlow(ctx context.Context, rep lio.Report, kind string) {
	if rep.Timings.Total() > slowReconcile {
		applog.Notice(ctx, c.logger(), eventReconcileSlow, "slow reconcile",
			"kind", kind, "timings", rep.Timings.String(),
			"exported_count", len(c.st.Exports))
	}
}

// appliedView is what the kernel has now: the desired config, with each
// attribute that drifted set to its live value. The next delta then sees a
// difference and tries that attribute again, so one changed behind the
// appliance's back is put right, and one the kernel refuses costs a failed
// write.
func appliedView(desired lio.Config, drift []lio.AttrDrift) *lio.Config {
	if len(drift) == 0 {
		return &desired
	}
	live := map[string]map[string]string{}
	for _, d := range drift {
		if d.Err != nil {
			// The live value could not be read.
			continue
		}
		if live[d.Backstore] == nil {
			live[d.Backstore] = map[string]string{}
		}
		live[d.Backstore][d.Attr] = d.Live
	}
	out := desired
	out.Backstores = slices.Clone(desired.Backstores)
	for i, b := range out.Backstores {
		patch, ok := live[b.Name]
		if !ok {
			continue
		}
		attrs := maps.Clone(b.Attributes)
		maps.Copy(attrs, patch)
		out.Backstores[i].Attributes = attrs
	}
	return &out
}

func boolAttr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// exportIndex gives a volume the lowest free TPG LUN index, if it has none.
func (c *Coordinator) exportIndex(objectUUID string) error {
	if _, ok := c.st.Exports[objectUUID]; ok {
		return nil
	}
	used := map[int]bool{}
	for _, idx := range c.st.Exports {
		used[idx] = true
	}
	idx := 0
	for used[idx] {
		idx++
	}
	if idx > maxLUN {
		return statusErrCode(http.StatusConflict, CodeUnsupportedState,
			"%d objects are connected, which is as many as one target can present", idx)
	}
	c.st.Exports[objectUUID] = idx
	return nil
}

// pruneExports drops export indexes for volumes with no attachments.
func (c *Coordinator) pruneExports() {
	for obj := range c.st.Exports {
		if len(c.connectionsOf(obj)) == 0 {
			delete(c.st.Exports, obj)
		}
	}
}

// stranded describes the reservations whose holder can't release them.
func (c *Coordinator) stranded(desired lio.Config) []string {
	var out []string
	for _, s := range c.lio.StrandedReservations(desired) {
		out = append(out, s.String()+". If no session can, clear the reservation through this appliance")
	}
	return out
}
