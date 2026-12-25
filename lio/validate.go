package lio

import (
	"math"
	"net/netip"
	"slices"
	"strings"
)

// maxIQNLen is the maximum length of an iSCSI name (RFC 3720 section 3.2.6.1).
const maxIQNLen = 223

// validIQNSeg reports whether an iSCSI name can be the name of a configfs
// directory, and can be written to a saved reservation record, whose fields are
// separated by commas. RFC 3720 names have none.
func validIQNSeg(iqn string) bool {
	if iqn == "" || iqn == "." || iqn == ".." || len(iqn) > maxIQNLen {
		return false
	}
	for _, r := range iqn {
		if r == '/' || r == ' ' || r < 0x20 || r == 0x7f {
			return false
		}
		if r == ',' {
			return false
		}
	}
	return true
}

// ValidInitiatorIQN reports whether Validate accepts s as an initiator's name.
func ValidInitiatorIQN(s string) bool {
	return strings.HasPrefix(s, "iqn.") && validIQNSeg(s)
}

// ValidTargetIQN reports whether Validate accepts s as a target's name. That
// may also be naa.<hex>, which an initiator's may not.
func ValidTargetIQN(s string) bool {
	return (strings.HasPrefix(s, "iqn.") || strings.HasPrefix(s, "naa.")) && validIQNSeg(s)
}

// Validate checks the desired Config for structural and naming errors
// before any configfs operation is attempted. It reports the first
// problem found as an *Error with Kind KindInvalidSpec.
func (c Config) Validate() error {
	names, wwns := map[string]bool{}, map[string]string{}
	for _, b := range c.Backstores {
		if err := b.validate(); err != nil {
			return errf(KindInvalidSpec, "validate", "backstore/"+b.Name, err)
		}
		if names[b.Name] {
			return errf(KindInvalidSpec, "validate", "backstore/"+b.Name,
				wrapf("duplicate backstore name"))
		}
		names[b.Name] = true
		// Initiators take equal serials for paths to one device, and saved
		// reservations are filed by serial.
		if other, dup := wwns[b.WWN]; dup {
			return errf(KindInvalidSpec, "validate", "backstore/"+b.Name,
				wrapf("wwn %s is already used by backstore %q", b.WWN, other))
		}
		wwns[b.WWN] = b.Name
	}
	tgtIQNs := map[string]bool{}
	for _, t := range c.Targets {
		if tgtIQNs[t.IQN] {
			return errf(KindInvalidSpec, "validate", "target/"+t.IQN,
				wrapf("duplicate target IQN"))
		}
		tgtIQNs[t.IQN] = true
		if err := t.validate(names); err != nil {
			return err
		}
	}
	return nil
}

func (b Backstore) validate() error {
	switch b.Type {
	case FileIO, IBlock:
	default:
		return wrapf("unsupported backstore type %q", b.Type)
	}
	if b.Name == "" {
		return wrapf("backstore name is required")
	}
	if strings.ContainsAny(b.Name, "/ \t\n") {
		return wrapf("backstore name %q contains invalid characters", b.Name)
	}
	if b.Name == "." || b.Name == ".." {
		return wrapf("backstore name %q is not a name configfs accepts", b.Name)
	}
	if b.HBA < 0 {
		return wrapf("backstore HBA index must be >= 0")
	}
	if b.Dev == "" {
		return wrapf("backstore backing device/file path is required")
	}
	// The kernel splits the control string on commas and newlines, so either
	// would open (and for fileio, create) some other path.
	if strings.ContainsAny(b.Dev, ",\n\x00") {
		return wrapf("backing path %q contains a comma, newline or NUL", b.Dev)
	}
	// Longer paths are silently truncated by the fileio control parser
	// (FD_MAX_DEV_NAME), or refused by udev_path, which counts our newline
	// against SE_UDEV_PATH_LEN.
	maxDev := 510
	if b.Type == FileIO {
		maxDev = 255
	}
	if len(b.Dev) > maxDev {
		return wrapf("backing path is %d bytes, longer than the kernel's limit of %d", len(b.Dev), maxDev)
	}
	if !isHex16(b.WWN) {
		return wrapf("wwn %q must be 16 lowercase hex digits, so that no two devices are taken for one", b.WWN)
	}
	// The kernel accepts a write that hides the cache of a buffered device,
	// after which initiators never flush data that is only in memory.
	if v, ok := b.Attributes["emulate_write_cache"]; ok && b.Type == FileIO && b.BufferedIO && v != "1" {
		return wrapf("emulate_write_cache is %q, but buffered_io requires \"1\"", v)
	}
	// The kernel also takes y, on, true and others, but reads them back as 0 or
	// 1, so they would never compare equal.
	for _, k := range []string{"emulate_write_cache", "force_pr_aptpl"} {
		if v, ok := b.Attributes[k]; ok && v != "0" && v != "1" {
			return wrapf("%s %q must be 0 or 1", k, v)
		}
	}
	// linux v6.6 drivers/target/target_core_configfs.c, block_size_store. Whether
	// the size is a multiple of it is checked when the backstore is created, by
	// controlString. An existing device can't be changed, and must not fail the
	// whole config.
	if v, ok := b.Attributes["block_size"]; ok && !slices.Contains([]string{"512", "1024", "2048", "4096"}, v) {
		return wrapf("block_size %q must be one of 512, 1024, 2048, 4096", v)
	}
	return nil
}

func (t Target) validate(backstores map[string]bool) error {
	id := "target/" + t.IQN
	if !strings.HasPrefix(t.IQN, "iqn.") && !strings.HasPrefix(t.IQN, "naa.") {
		return errf(KindInvalidSpec, "validate", id,
			wrapf("target IQN %q must start with iqn. or naa.", t.IQN))
	}
	if !validIQNSeg(t.IQN) {
		return errf(KindInvalidSpec, "validate", id,
			wrapf("target IQN %q contains characters invalid for a configfs name", t.IQN))
	}
	tpgTags := map[int]bool{}
	for _, tpg := range t.TPGs {
		if tpg.Tag < 1 {
			return errf(KindInvalidSpec, "validate", id,
				wrapf("TPG tag must be >= 1, got %d", tpg.Tag))
		}
		if tpg.Tag > math.MaxUint16 {
			return errf(KindInvalidSpec, "validate", id,
				wrapf("TPG tag must be <= %d, got %d", math.MaxUint16, tpg.Tag))
		}
		if tpgTags[tpg.Tag] {
			return errf(KindInvalidSpec, "validate", id,
				wrapf("duplicate TPG tag %d", tpg.Tag))
		}
		tpgTags[tpg.Tag] = true
		lunIdx := map[int]bool{}
		for _, l := range tpg.LUNs {
			if l.Index < 0 {
				return errf(KindInvalidSpec, "validate", id,
					wrapf("LUN index must be >= 0"))
			}
			if lunIdx[l.Index] {
				return errf(KindInvalidSpec, "validate", id,
					wrapf("duplicate LUN index %d", l.Index))
			}
			lunIdx[l.Index] = true
			if !backstores[l.Backstore] {
				return errf(KindDependency, "validate", id,
					wrapf("LUN %d references unknown backstore %q", l.Index, l.Backstore))
			}
		}
		portals := map[netip.AddrPort]bool{}
		for _, p := range tpg.Portals {
			if !p.IP.IsValid() {
				return errf(KindInvalidSpec, "validate", id, wrapf("portal IP is required"))
			}
			if p.IP.Zone() != "" {
				return errf(KindInvalidSpec, "validate", id,
					wrapf("portal IP %s has a zone, which is not supported", p.IP))
			}
			key := p.key()
			if portals[key] {
				return errf(KindInvalidSpec, "validate", id, wrapf("duplicate portal %s", key))
			}
			portals[key] = true
		}
		aclIQNs := map[string]bool{}
		for _, acl := range tpg.ACLs {
			if !strings.HasPrefix(acl.InitiatorIQN, "iqn.") {
				return errf(KindInvalidSpec, "validate", id,
					wrapf("initiator IQN %q must start with iqn.", acl.InitiatorIQN))
			}
			if !validIQNSeg(acl.InitiatorIQN) {
				return errf(KindInvalidSpec, "validate", id,
					wrapf("initiator IQN %q contains characters invalid for a configfs name", acl.InitiatorIQN))
			}
			if aclIQNs[acl.InitiatorIQN] {
				return errf(KindInvalidSpec, "validate", id,
					wrapf("duplicate ACL initiator IQN %q", acl.InitiatorIQN))
			}
			aclIQNs[acl.InitiatorIQN] = true
			mlIdx := map[int]bool{}
			for _, m := range acl.MappedLUNs {
				if m.Index < 0 {
					return errf(KindInvalidSpec, "validate", id,
						wrapf("mapped LUN index must be >= 0 (initiator %q)", acl.InitiatorIQN))
				}
				if mlIdx[m.Index] {
					return errf(KindInvalidSpec, "validate", id,
						wrapf("duplicate mapped LUN index %d (initiator %q)", m.Index, acl.InitiatorIQN))
				}
				mlIdx[m.Index] = true
				if !lunIdx[m.TPGLUN] {
					return errf(KindDependency, "validate", id,
						wrapf("mapped LUN %d references unknown TPG LUN %d", m.Index, m.TPGLUN))
				}
			}
		}
	}
	return nil
}
