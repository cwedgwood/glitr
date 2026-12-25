package lio

import (
	"errors"
	"fmt"
	"syscall"
)

// ErrNoLIOTree reports that the configfs target root doesn't exist, usually
// because configfs isn't mounted or target_core_mod isn't loaded. It doesn't
// mean that nothing is configured. It is returned wrapped in an *Error, which
// adds the "lio:" prefix.
var ErrNoLIOTree = errors.New("kernel LIO tree not present (is configfs mounted and target_core_mod loaded?)")

// Kind categorises LIO library errors so callers can react
// programmatically without string matching.
type Kind int

const (
	// KindUnknown is the zero value.
	KindUnknown Kind = iota
	// KindNotFound: a required object does not exist.
	KindNotFound
	// KindInvalidSpec: the desired object description is invalid.
	KindInvalidSpec
	// KindKernelRejected: configfs accepted the operation syntactically
	// but the kernel rejected it (e.g. enabling a backstore whose file
	// is missing).
	KindKernelRejected
	// KindDependency: an operation was attempted out of dependency order
	// (e.g. a LUN referencing an absent backstore).
	KindDependency
	// KindBusy: the object is in use and cannot be modified/removed.
	KindBusy
	// KindIncompatible: an existing object differs from the desired spec
	// in an immutable way and cannot be reconciled without replacement.
	KindIncompatible
	// KindConfigfs: an underlying filesystem/configfs operation failed.
	KindConfigfs
)

func (k Kind) String() string {
	switch k {
	case KindNotFound:
		return "not-found"
	case KindInvalidSpec:
		return "invalid-spec"
	case KindKernelRejected:
		return "kernel-rejected"
	case KindDependency:
		return "dependency"
	case KindBusy:
		return "busy"
	case KindIncompatible:
		return "incompatible"
	case KindConfigfs:
		return "configfs"
	default:
		return "unknown"
	}
}

// Error is the library's structured error type.
type Error struct {
	Kind Kind
	Op   string // operation, e.g. "apply", "discover", "create"
	Obj  string // object identity, e.g. "backstore/fileio/test0"
	Err  error  // wrapped cause, if any
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("lio: %s %s: %s", e.Op, e.Obj, e.Kind)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

func errf(kind Kind, op, obj string, err error) *Error {
	return &Error{Kind: kind, Op: op, Obj: obj, Err: err}
}

// KindOf returns the Kind of the first *Error in err's tree, as errors.As finds
// it, or KindUnknown.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindUnknown
}

// classifyCreate returns the Kind for a failed configfs mkdir, or fallback if
// the errno doesn't tell. EEXIST means that something other than a directory
// has the name, as configfs.Mkdir accepts a directory that is already there.
func classifyCreate(err error, fallback Kind) Kind {
	switch {
	case errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.EOPNOTSUPP):
		// The kernel refused the name: a malformed IQN, or a duplicate portal.
		return KindKernelRejected
	case errors.Is(err, syscall.ENOENT):
		// The parent is missing.
		return KindDependency
	case errors.Is(err, syscall.EEXIST), errors.Is(err, syscall.ENOTDIR):
		return KindConfigfs
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM),
		errors.Is(err, syscall.EROFS), errors.Is(err, syscall.ENOSPC),
		errors.Is(err, syscall.ENOMEM):
		return KindConfigfs
	}
	return fallback
}

// classifyRemove returns the Kind for a failed configfs rmdir, or fallback if
// the errno doesn't tell. ENOENT doesn't get here, as configfs.Rmdir accepts
// it.
func classifyRemove(err error, fallback Kind) Kind {
	switch {
	case errors.Is(err, syscall.EBUSY):
		return KindBusy
	case errors.Is(err, syscall.ENOTEMPTY):
		return KindDependency
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM),
		errors.Is(err, syscall.EROFS):
		return KindConfigfs
	}
	return fallback
}
