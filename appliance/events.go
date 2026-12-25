package appliance

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// Events.
//
// Every operation logs one, saying how far it got. A change is saved before it
// reaches the kernel, so a call can fail over a change that is durable and that
// the next start will replay; a controller that took that for "it did not
// happen" would be wrong.

const (
	eventConnectionCreate = "connection.create"
	eventConnectionDelete = "connection.delete"
	eventHostCreate       = "host.create"
	eventHostDelete       = "host.delete"
	eventHostRename       = "host.rename"
	eventHostBindings     = "host.bindings"
	eventTargetPortals    = "target.portals"
	eventTargetReinit     = "target.reinit"

	eventPRClearing = "pr.clearing"
	eventPRCleared  = "pr.cleared"
	eventPRReleased = "pr.released"
	// The reservation may be gone, or is about to be.
	eventPRReleaseUnproven = "pr.release_unproven"

	eventReconcileFailed    = "reconcile.failed"
	eventReconcileRecovered = "reconcile.recovered"
	eventReconcileApplied   = "reconcile.applied"
	eventCommitNotDurable   = "commit.persisted_not_durable"

	eventBackupFailed    = "storage.backup_failed"
	eventBackupRecovered = "storage.backup_recovered"

	eventHealthChanged = "health.status_changed"
)

// logger returns the coordinator's logger, or the default one: [Reinit] builds
// a Coordinator without any.
func (c *Coordinator) logger() *slog.Logger {
	if c.log == nil {
		return slog.Default()
	}
	return c.log
}

// objectEvent names an event for a kind of object, e.g. "snapshot.resize".
func objectEvent(kind Kind, verb string) string { return string(kind) + "." + verb }

// Outcomes. partial is a call that returned an error over a change that was
// made, in whole or in part. A caller that retries has to treat it differently
// from failed, which changed nothing.
const (
	outcomeSucceeded = "succeeded"
	outcomeFailed    = "failed"
	outcomePartial   = "partial"
)

// Values of reconcile_outcome, which says why reconciled is false: some
// operations don't need a reconcile.
const (
	reconcileNotRequired = "not-required"
	reconcileSucceeded   = "succeeded"
	reconcileFailed      = "failed"
)

// opLog collects one operation's event while it runs. Its methods accept nil.
// commit and persistOnly fill it in, since only they know how far a change got.
type opLog struct {
	c     *Coordinator
	ctx   context.Context
	event string
	attrs []any

	// persisted: the change is on disk. proven: it was also synced, which is
	// false after [errPersistedNotDurable].
	persisted bool
	proven    bool
	// changed: something outside the db was changed, or may have been.
	changed bool
	// reconcile is one of the reconcile_outcome values above.
	reconcile string
}

// beginOp starts an operation's event. It takes no lock, so that a request
// refused before c.mu is taken is logged too.
func (c *Coordinator) beginOp(ctx context.Context, event string, attrs ...any) *opLog {
	return &opLog{c: c, ctx: ctx, event: event, attrs: attrs, reconcile: reconcileNotRequired}
}

// set adds fields.
func (o *opLog) set(attrs ...any) *opLog {
	if o == nil {
		return o
	}
	o.attrs = append(o.attrs, attrs...)
	return o
}

// finish logs the event. The level says whose fault it is: a request that was
// refused is logged at info, a failure of the appliance's own at error, and
// anything partly done at warn.
func (o *opLog) finish(err error) {
	if o == nil {
		return
	}
	outcome, level := outcomeSucceeded, slog.LevelInfo
	switch {
	case err == nil:
	case o.persisted || o.changed:
		outcome, level = outcomePartial, slog.LevelWarn
	default:
		outcome = outcomeFailed
		if asStatus(err).Code >= http.StatusInternalServerError {
			level = slog.LevelError
		}
	}

	attrs := append([]any{
		"outcome", outcome,
		"durable", o.persisted,
		"durable_proven", o.proven,
		"reconciled", o.reconcile == reconcileSucceeded,
		"reconcile_outcome", o.reconcile,
	}, o.attrs...)
	if err != nil {
		attrs = append(attrs, "error", err.Error(), "error_code", asStatus(err).ErrorCode())
	}

	msg := o.event + " " + outcome
	switch level {
	case slog.LevelError:
		applog.Error(o.ctx, o.c.logger(), o.event, msg, attrs...)
	case slog.LevelWarn:
		applog.Warn(o.ctx, o.c.logger(), o.event, msg, attrs...)
	default:
		applog.Info(o.ctx, o.c.logger(), o.event, msg, attrs...)
	}
}

// asStatus returns the status, message and code an error carries. One that
// carries none is a fault of the appliance's own.
func asStatus(err error) *StatusError {
	var se *StatusError
	if errors.As(err, &se) {
		return se
	}
	return &StatusError{Code: http.StatusInternalServerError, Msg: err.Error()}
}

// noteCommit records how far a save got.
func (o *opLog) noteCommit(persisted, proven bool) {
	if o == nil {
		return
	}
	o.persisted, o.proven = persisted, proven
}

// noteReconcile records how a reconcile ended.
func (o *opLog) noteReconcile(err error) {
	if o == nil {
		return
	}
	o.reconcile = reconcileSucceeded
	if err != nil {
		o.reconcile = reconcileFailed
	}
}

// lioFields returns the parts of a *lio.Error as fields.
func lioFields(err error) []any {
	var le *lio.Error
	if !errors.As(err, &le) {
		return nil
	}
	f := []any{"error_kind", le.Kind.String()}
	if le.Op != "" {
		f = append(f, "error_op", le.Op)
	}
	if le.Obj != "" {
		f = append(f, "error_object", le.Obj)
	}
	return f
}

// logReplayApplied says how much the reconcile at startup had to change, and how
// many objects it held back.
func (c *Coordinator) logReplayApplied(ctx context.Context, rep lio.Report) {
	applog.Info(ctx, c.logger(), eventReconcileApplied, "startup replay completed",
		"kind", "startup", "changes_applied", len(rep.Changes), "held", len(rep.Held))
}

// logNotDurable reports a save that landed but may not survive a power cut.
func (c *Coordinator) logNotDurable(ctx context.Context, err error) {
	applog.Warn(ctx, c.logger(), eventCommitNotDurable,
		"database written and in effect, but not proven durable", "error", err.Error())
}

// logFenceReleased reports that an operation released a SCSI-3 reservation. The
// operation's own event has the text too.
func (c *Coordinator) logFenceReleased(ctx context.Context, warning, kind, name, uuid string) {
	applog.Warn(ctx, c.logger(), eventPRReleased, warning,
		"resource_kind", kind, "resource_name", name, "resource_id", uuid)
}

// Events about something the appliance found, rather than was asked for.
const (
	eventConfigIgnored       = "config.flag_ignored"
	eventIdentityAdopted     = "identity.adopted"
	eventIdentityNoMachineID = "identity.no_machine_id"
	eventStorageQuarantined  = "storage.quarantined"
	eventStorageMissing      = "storage.missing"
	eventStorageTruncated    = "storage.truncated"
	eventPROrphans           = "pr.orphans"
	eventPROrphanCheckFailed = "pr.orphan_check_failed"
	eventPRStranded          = "pr.stranded"
	eventPRUnbound           = "pr.unbound"
	eventPRDiscardFailed     = "pr.discard_failed"
	eventAttributeDrift      = "drift.attribute"
	eventCommitSlow          = "commit.slow"
	eventReconcileSlow       = "reconcile.slow"
	eventReconcileFallback   = "reconcile.fallback"
)
