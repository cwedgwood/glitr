package appliance

import (
	"fmt"
	"net/http"
	"strings"
	"unicode"
)

// maxNameLen bounds a name, in bytes. CSI drivers generate names of 40 or more.
const maxNameLen = 128

// validName rejects a name that a URL path, a log line or a shell would change
// or misread. It is not cleaned up instead: a caller would look for the name it
// sent and find nothing.
func validName(name string) error {
	if name == "" {
		return fmt.Errorf("name is required")
	}
	if len(name) > maxNameLen {
		return fmt.Errorf("name is %d bytes, over the %d-byte limit", len(name), maxNameLen)
	}
	if strings.TrimSpace(name) != name {
		return fmt.Errorf("name %q has leading or trailing whitespace", name)
	}
	// A client that builds a URL path from one would leave the collection.
	if name == "." || name == ".." {
		return fmt.Errorf("name %q is reserved", name)
	}
	for _, r := range name {
		switch {
		case r == '/':
			return fmt.Errorf("name %q contains a path separator", name)
		case r < 0x20 || r == 0x7f:
			return fmt.Errorf("name %q contains a control character (%#U)", name, r)
		case unicode.IsSpace(r) && r != ' ':
			return fmt.Errorf("name %q contains whitespace other than a space (%#U)", name, r)
		}
	}
	return nil
}

// checkName validates a requested name and reports it as a client error.
func checkName(name string) error {
	if err := validName(name); err != nil {
		return statusErrCode(http.StatusBadRequest, CodeInvalidInput, "%s", err.Error())
	}
	return nil
}

// checkNewName validates a name being given to something. One shaped like a
// UUID could be the uuid a caller stored for something else, now or since
// deleted. Older databases can hold such names, and they keep working.
func checkNewName(name string) error {
	if validUUID(name) {
		return statusErrCode(http.StatusBadRequest, CodeInvalidInput,
			"%q has the form of a uuid, so it cannot be a name", name)
	}
	return checkName(name)
}

// nameTaken reports that a name is already in use within its kind.
func nameTaken(what, name string) error {
	return statusErrCode(http.StatusConflict, CodeNameTaken,
		"a %s named %q already exists", what, name)
}

// ambiguousRef reports a reference that is one thing's name and another's uuid.
func ambiguousRef(what, ref, namedUUID, idName string) error {
	return statusErrCode(http.StatusBadRequest, CodeInvalidInput,
		"%q is both the name of %s %s and the uuid of %s %q; "+
			"use the first one's uuid or the second one's name, and rename the first",
		ref, what, namedUUID, what, idName)
}

// notFound reports that nothing answers to this name or uuid.
func notFound(what, ref string) error {
	return statusErrCode(http.StatusNotFound, CodeNotFound, "%s %q not found", what, ref)
}
