package lio

import (
	"net/netip"
	"strconv"
)

// Configfs path helpers. All are relative to the configfs FS root
// (default /sys/kernel/config/target).

func itoa(i int) string { return strconv.Itoa(i) }

// core segments -------------------------------------------------------

func (b Backstore) hbaPath() []string { return []string{"core", b.dirName()} }
func (b Backstore) objPath() []string { return []string{"core", b.dirName(), b.Name} }

// iscsi segments ------------------------------------------------------

func targetPath(iqn string) []string { return []string{"iscsi", iqn} }

func tpgPath(iqn string, tag int) []string {
	return []string{"iscsi", iqn, "tpgt_" + itoa(tag)}
}

// tpgID names a TPG in changes, drift and errors.
func tpgID(iqn string, tag int) string { return "tpg/" + iqn + "/tpgt_" + itoa(tag) }

func portalPath(iqn string, tag int, p Portal) []string {
	return append(tpgPath(iqn, tag), "np", p.String())
}

// String returns "<address>:<port>", which is the name of the portal's configfs
// directory. An IPv6 address must be in brackets. MEASURED on Azure Linux 3.0,
// kernel 6.6.144.1:
//
//	mkdir np/fd00::1:3260    EINVAL
//	mkdir np/[fd00::1]:3260  accepted, and listed as [fd00::1]:3260
func (p Portal) String() string {
	return p.key().String()
}

// ParsePortal parses "<address>[:<port>]", with an IPv6 address in brackets if
// it has a port. Without one, Port is 0, which means DefaultPortalPort. It
// refuses an address with a zone, as the kernel does.
func ParsePortal(name string) (Portal, bool) {
	if ap, err := netip.ParseAddrPort(name); err == nil {
		if ap.Addr().Zone() != "" {
			return Portal{}, false
		}
		return Portal{IP: ap.Addr().Unmap(), Port: ap.Port()}, true
	}
	// A bare address, with or without brackets. They must balance: a mistyped
	// address still binds, as the kernel doesn't check that the host has it.
	bare := name
	if len(bare) >= 2 && bare[0] == '[' && bare[len(bare)-1] == ']' {
		bare = bare[1 : len(bare)-1]
	}
	addr, err := netip.ParseAddr(bare)
	if err != nil {
		return Portal{}, false
	}
	if addr.Zone() != "" {
		return Portal{}, false
	}
	return Portal{IP: addr.Unmap()}, true
}

// key identifies a portal: port 0 is DefaultPortalPort, and an IPv4-mapped
// address is its IPv4 form.
func (p Portal) key() netip.AddrPort {
	return netip.AddrPortFrom(p.IP.Unmap(), p.port())
}

// wildcard reports whether p binds every address of its family, in whichever
// spelling: ::ffff:0.0.0.0 is not itself IsUnspecified.
func (p Portal) wildcard() bool { return p.IP.Unmap().IsUnspecified() }

func lunPath(iqn string, tag, index int) []string {
	return append(tpgPath(iqn, tag), "lun", "lun_"+itoa(index))
}

func aclPath(iqn string, tag int, initiator string) []string {
	return append(tpgPath(iqn, tag), "acls", initiator)
}

func mappedLunPath(iqn string, tag int, initiator string, index int) []string {
	return append(aclPath(iqn, tag, initiator), "lun_"+itoa(index))
}
