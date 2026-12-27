package appliance

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// Health verdicts, as served on /health.
const (
	healthOK       = "ok"
	healthWarning  = "warning"
	healthDegraded = "degraded"
)

// Health is what /health reports. Each one published is complete, and is not
// changed afterwards. Lists that come from a map are sorted.
type Health struct {
	// Degraded means that the last reconcile failed, so the kernel may not match
	// the database, and Detail says why. The reservation and drift warnings are
	// then those of the last one that succeeded.
	Degraded bool
	Detail   string

	// PRUnbound names saved SCSI-3 PR state that is not in effect, and live
	// reservations that were not saved.
	PRUnbound []string
	// PRStranded names reservations that are in effect, but that their holder
	// can no longer release, because its session identifier changed. They keep
	// hosts out rather than let them in, and waiting won't end them. Each says
	// what will.
	PRStranded []string
	// CheckedAt is when those two were last worked out; zero if never.
	CheckedAt time.Time
	// PRHeld names each object that no host is given because its saved
	// reservation was not restored, or that could not be told, and says which.
	PRHeld []string
	// Withheld names the objects that no host is given until a clear of their
	// reservation succeeds, because one failed.
	Withheld []string
	// ClearInProgress names the object whose reservation is being cleared, so
	// that it is not presented for the moment, or is "".
	ClearInProgress string
	// Missing and Truncated name the objects no host is given because their
	// backing file is gone, or shorter than recorded.
	Missing, Truncated []string
	// Unavailable has the objects that the last five name, and says which they
	// are: a volume and a snapshot can have the same name. An object is in it once
	// for each reason.
	Unavailable []UnavailableObject

	// Drift names attributes the kernel did not take; see lio.Report.Drift. It
	// makes the backstores again at the next boot, and then takes the ones it
	// refuses to change while a volume is exported.
	Drift []string
	// BackupErr says why the database is not being backed up, or is "".
	BackupErr string
	// Quarantined names object directories that had no record and were set aside
	// at startup with their data; see storage.Store.Quarantined.
	Quarantined []string
	// PortalFlagIgnored and IQNFlagIgnored say that a flag disagrees with the
	// database, which wins.
	PortalFlagIgnored, IQNFlagIgnored string
}

// UnavailableObject is an object that no host is given for now.
type UnavailableObject struct {
	Kind Kind   `json:"kind"`
	UUID string `json:"uuid"`
	Name string `json:"name"`
	// Condition is the key on /health that names it too, such as "pr_held".
	Condition string `json:"condition"`
	// Detail says why, if the condition alone doesn't.
	Detail string `json:"detail,omitempty"`
}

// condition is something standing that /health reports under key.
type condition struct {
	key   string
	warns bool // it makes the verdict at least a warning
	text  string
	list  []string
}

func (d condition) present() bool { return d.text != "" || len(d.list) > 0 }

// value is what /health serves under the key.
func (d condition) value() any {
	if d.text != "" {
		return d.text
	}
	return d.list
}

// The keys of the conditions that say which objects no host is given.
const (
	keyClearing  = "clear_in_progress"
	keyHeld      = "pr_held"
	keyMissing   = "storage_missing"
	keyTruncated = "storage_truncated"
	keyWithheld  = "withheld_after_failed_clear"
)

// conditions returns every condition there can be, by key.
func (h Health) conditions() []condition {
	return []condition{
		{key: "attribute_drift", list: h.Drift},
		{key: keyClearing, warns: true, text: h.ClearInProgress},
		{key: "db_backup_failing", text: h.BackupErr},
		{key: "iqn_flag_ignored", text: h.IQNFlagIgnored},
		{key: "portal_flag_ignored", text: h.PortalFlagIgnored},
		{key: keyHeld, warns: true, list: h.PRHeld},
		{key: "pr_stranded", warns: true, list: h.PRStranded},
		{key: "pr_unbound", warns: true, list: h.PRUnbound},
		{key: "quarantined_volume_dirs", list: h.Quarantined},
		{key: keyMissing, warns: true, list: h.Missing},
		{key: keyTruncated, warns: true, list: h.Truncated},
		{key: keyWithheld, warns: true, list: h.Withheld},
	}
}

// Status is the verdict: ok, warning or degraded. Anything automated reads only
// this, so whatever can leave a volume unfenced or absent is a warning.
func (h Health) Status() string {
	if h.Degraded {
		return healthDegraded
	}
	if slices.ContainsFunc(h.conditions(), func(d condition) bool { return d.warns && d.present() }) {
		return healthWarning
	}
	return healthOK
}

// Conditions returns the keys /health serves for the conditions that stand,
// sorted. Some of them don't affect the verdict.
func (h Health) Conditions() []string {
	var out []string
	for _, d := range h.conditions() {
		if d.present() {
			out = append(out, d.key)
		}
	}
	return out
}

// HealthSnapshot returns the last health published. It takes no lock: c.mu is
// held across configfs calls, which can block in the kernel for good, and
// /health has to answer then above all.
func (c *Coordinator) HealthSnapshot() Health {
	p := c.health.Load()
	if p == nil {
		return Health{}
	}
	h := *p
	for _, l := range []*[]string{&h.PRUnbound, &h.PRStranded, &h.PRHeld, &h.Withheld,
		&h.Missing, &h.Truncated, &h.Drift, &h.Quarantined} {
		*l = slices.Clone(*l)
	}
	h.Unavailable = slices.Clone(h.Unavailable)
	return h
}

// publish works out the health from the coordinator's state, and logs what is
// new once it can be read. change, if not nil, sets what that state doesn't
// say. Caller must hold c.mu.
func (c *Coordinator) publish(ctx context.Context, change func(*Health)) {
	prev := c.HealthSnapshot()
	h := prev
	if change != nil {
		change(&h)
	}
	h.Degraded, h.Detail = c.lastReconcileErr != nil, errText(c.lastReconcileErr)
	h.Missing, h.Truncated, h.Withheld, h.PRHeld, h.ClearInProgress = nil, nil, nil, nil, ""
	h.Unavailable = nil
	for _, o := range c.st.Objects {
		unavailable := func(condition, detail string) {
			h.Unavailable = append(h.Unavailable, UnavailableObject{o.Kind, o.UUID, o.Name, condition, detail})
		}
		switch o.State {
		case stateMissing:
			h.Missing = append(h.Missing, o.Name)
			unavailable(keyMissing, "")
		case stateTruncated:
			h.Truncated = append(h.Truncated, o.Name)
			unavailable(keyTruncated, "")
		}
		hold := c.holds[o.UUID]
		switch hold.clear {
		case clearFailed:
			h.Withheld = append(h.Withheld, o.Name)
			unavailable(keyWithheld, "")
		case clearRemoving, clearRebuilding:
			h.ClearInProgress = o.Name
			unavailable(keyClearing, "")
		}
		if hold.why != nil {
			h.PRHeld = append(h.PRHeld, o.Name+": "+hold.why.String())
			unavailable(keyHeld, hold.why.String())
		}
	}
	for _, l := range [][]string{h.Missing, h.Truncated, h.Withheld, h.PRHeld} {
		slices.Sort(l)
	}
	slices.SortFunc(h.Unavailable, func(a, b UnavailableObject) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Condition, b.Condition))
	})
	if c.store != nil {
		h.Quarantined = c.store.Quarantined()
	}
	c.health.Store(&h)

	for _, say := range c.afterPublish {
		say()
	}
	c.afterPublish = nil
	c.logHealth(ctx, prev, h)
}

// logHealth logs what is in now and was not in prev, and what is over.
func (c *Coordinator) logHealth(ctx context.Context, prev, now Health) {
	for _, u := range without(now.PRUnbound, prev.PRUnbound) {
		applog.Warn(ctx, c.logger(), eventPRUnbound,
			"live SCSI-3 PR state is not confirmed to match what was saved", "detail", u)
	}
	// A notice: it does its job, but its holder can't lift it.
	for _, s := range without(now.PRStranded, prev.PRStranded) {
		applog.Notice(ctx, c.logger(), eventPRStranded,
			"SCSI-3 PR reservation is in effect but its holder cannot release it", "detail", s)
	}
	for _, d := range without(now.Drift, prev.Drift) {
		applog.Warn(ctx, c.logger(), eventAttributeDrift,
			"desired attribute could not be applied", "detail", d)
	}
	switch {
	case now.BackupErr != "" && prev.BackupErr == "":
		applog.Warn(ctx, c.logger(), eventBackupFailed,
			"cannot keep a backup of the appliance database", "error", now.BackupErr)
	case now.BackupErr == "" && prev.BackupErr != "":
		applog.Info(ctx, c.logger(), eventBackupRecovered,
			"database backups are being kept again")
	}

	// What an appliance starts with is not a change.
	if !c.started {
		return
	}
	from, to := prev.Status(), now.Status()
	was, is := prev.Conditions(), now.Conditions()
	added, cleared := without(is, was), without(was, is)
	if from == to && len(added) == 0 && len(cleared) == 0 {
		return
	}
	attrs := []any{"from", from, "to", to}
	if len(added) > 0 {
		attrs = append(attrs, "fields_added", added)
	}
	if len(cleared) > 0 {
		attrs = append(attrs, "fields_cleared", cleared)
	}
	msg := "health changed from " + from + " to " + to
	if from == to {
		msg = "health conditions changed, verdict still " + to
	}
	log, ranks := applog.Info, []string{healthOK, healthWarning, healthDegraded}
	if slices.Index(ranks, to) > slices.Index(ranks, from) {
		log = applog.Warn
	}
	log(ctx, c.logger(), eventHealthChanged, msg, attrs...)
}

// noteReconciled records and publishes the outcome of a reconcile, and logs it
// if it differs from the last. pr and drift describe the kernel after one that
// succeeded. Caller must hold c.mu.
func (c *Coordinator) noteReconciled(ctx context.Context, kind string, rep lio.Report, err error,
	unbound, stranded []string, drift []lio.AttrDrift) {

	prev := c.lastReconcileErr
	c.lastReconcileErr = err
	c.publish(ctx, func(h *Health) {
		if err != nil {
			return
		}
		h.PRUnbound, h.PRStranded, h.CheckedAt = unbound, stranded, time.Now()
		h.Drift = nil
		for _, d := range drift {
			h.Drift = append(h.Drift, d.String())
		}
	})

	attrs := []any{"kind", kind, "changes_applied", len(rep.Changes)}
	switch {
	case err != nil && prev == nil:
		// It can have made some of its changes, so their number matters here too.
		attrs = append(append(attrs, "error", err.Error()), lioFields(err)...)
		applog.Error(ctx, c.logger(), eventReconcileFailed,
			"reconcile failed; the kernel may not match the durable database", attrs...)
	case err == nil && prev != nil:
		applog.Info(ctx, c.logger(), eventReconcileRecovered,
			"reconcile succeeded after an earlier failure", attrs...)
	}
}

// RecheckPR works out the reservation warnings again from the kernel. Hosts
// change reservations without the appliance, so call it periodically. It
// changes the kernel only for an object held back over its reservation, once
// something that decides that has changed.
//
// It does nothing if c.mu is taken: whoever has it may be stuck in the kernel,
// and otherwise publishes something newer.
func (c *Coordinator) RecheckPR(ctx context.Context) {
	if !c.mu.TryLock() {
		return
	}
	defer c.mu.Unlock()
	if c.lastReconcileErr != nil {
		// The kernel is not what the database describes, so a check against it
		// could drop a warning that still holds.
		return
	}
	for uuid := range c.holds {
		if c.changedHold(uuid) != "" {
			_, _ = c.reconcile(ctx, nil) // it reports a failure itself
			return
		}
	}
	desired := c.desiredLIO()
	unbound, stranded := c.lio.VerifyAPTPL(desired), c.stranded(desired)
	c.publish(ctx, func(h *Health) {
		h.PRUnbound, h.PRStranded, h.CheckedAt = unbound, stranded, time.Now()
	})
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
