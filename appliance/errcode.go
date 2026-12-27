package appliance

import (
	"fmt"
	"net/http"
)

// Error codes, for a program to branch on. The message is for a person, and its
// wording can change.
const (
	CodeNotFound              = "not_found"
	CodeAlreadyExists         = "already_exists"
	CodeConfigurationMismatch = "configuration_mismatch"
	CodeResourceConnected     = "resource_connected"
	CodeLUNConflict           = "lun_conflict"
	CodeInvalidInput          = "invalid_input"
	CodeUnsupportedState      = "unsupported_state"
	CodeReconcileFailed       = "reconcile_failed"
	CodeInternal              = "internal"
	CodeNameTaken             = "name_taken"
	CodeLUNRequired           = "lun_required"
	CodeMethodNotAllowed      = "method_not_allowed"
	// CodeClearUnverified means that a clear removed the backstore, and could
	// not prove that the reservation is gone.
	CodeClearUnverified = "clear_unverified"
	// CodeFenceDropped means that a clear failed after the reservation was
	// released, so the object is not fenced.
	CodeFenceDropped = "fence_dropped"
	// CodeFenceUnknown means that a clear failed, and that whether the object
	// is still fenced could not be established.
	CodeFenceUnknown = "fence_unknown"
	// CodeReservationHeld means the object is offline because a reservation it
	// had may not be in force. Retrying does not help.
	CodeReservationHeld = "reservation_held"
	// CodeRequestAbandoned means that the caller had gone before the operation
	// could start, so nothing was changed.
	CodeRequestAbandoned = "request_abandoned"
)

// codeForStatus is the code of an error that has no more specific one.
func codeForStatus(status int) string {
	switch status {
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusBadRequest:
		return CodeInvalidInput
	case http.StatusMethodNotAllowed:
		return CodeMethodNotAllowed
	case http.StatusConflict:
		return CodeUnsupportedState
	case http.StatusServiceUnavailable:
		return CodeReconcileFailed
	default:
		return CodeInternal
	}
}

// statusErrCode is statusErr with a code.
func statusErrCode(status int, code, format string, a ...any) error {
	e := statusErr(status, format, a...).(*StatusError)
	e.Reason = code
	return e
}

// StatusError is an error with an HTTP status. Any other error is a 500.
type StatusError struct {
	Code int // HTTP status
	Msg  string
	// Reason is the error's code. Empty means the one for the status.
	Reason string
	// Err is the cause, if there is one to match with errors.Is.
	Err error
}

func (e *StatusError) Unwrap() error { return e.Err }

// ErrorCode returns the error's code, which is never empty.
func (e *StatusError) ErrorCode() string {
	if e.Reason != "" {
		return e.Reason
	}
	return codeForStatus(e.Code)
}

func (e *StatusError) Error() string { return e.Msg }

// statusErrWrap is statusErrCode with a cause.
func statusErrWrap(status int, reason string, cause error, format string, a ...any) error {
	e := statusErr(status, format, a...).(*StatusError)
	e.Reason = reason
	e.Err = cause
	return e
}

func statusErr(code int, format string, a ...any) error {
	return &StatusError{Code: code, Msg: fmt.Sprintf(format, a...)}
}
