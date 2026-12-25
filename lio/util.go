package lio

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func itoa64(i int64) string { return strconv.FormatInt(i, 10) }

func atoi(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func wrapf(format string, args ...any) error { return fmt.Errorf(format, args...) }

// splitLast splits s at the last occurrence of sep: "fileio_0" -> "fileio","0".
func splitLast(s string, sep byte) (head, tail string, ok bool) {
	i := strings.LastIndexByte(s, sep)
	if i < 0 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// lastField returns the text after the last sep, trimmed. LIO reports
// serials as "T10 VPD Unit Serial Number: <serial>".
func lastField(s string, sep byte) string {
	i := strings.LastIndexByte(s, sep)
	if i < 0 {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(s[i+1:])
}

// alias generates a 10-character hex name for a configfs symlink. The kernel
// accepts any unique name; the length is a convention, not a requirement.
func alias() string {
	var b [5]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// fileioInfo matches the end of a fileio info line. It is anchored there
// because the kernel prints the backing filename, unescaped, just before these
// fields (linux v6.6 drivers/target/target_core_file.c,
// fd_show_configfs_dev_params).
var fileioInfo = regexp.MustCompile(`  Size: (\d+)  Mode: (\S+)(\s+Async: \d+)?\s*$`)

// parseInfo extracts the byte size and backing mode from a fileio object's info
// line. The size is -1 if the line cannot be parsed. The mode is "" unless it
// is one of the two values the kernel emits: "O_DSYNC", or "Buffered-WCE" for a
// file opened without O_DSYNC. A token from a later kernel must not be mistaken
// for either, since callers derive a durability claim from it.
func parseInfo(info string) (size int64, mode string) {
	m := fileioInfo.FindStringSubmatch(info)
	if m == nil {
		return -1, ""
	}
	size, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return -1, ""
	}
	if m[2] == "O_DSYNC" || m[2] == "Buffered-WCE" {
		mode = m[2]
	}
	return size, mode
}

// isHex16 reports whether s is exactly 16 lowercase hex digits.
func isHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
