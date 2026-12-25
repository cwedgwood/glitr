package lio

import (
	"net/netip"
	"testing"

	"github.com/cwedgwood/glitr/lio/configfs"
)

// TestPortalNameRoundTrip: the kernel takes an IPv6 portal only with brackets,
// and names it so. Measured on Azure Linux 3.0, kernel 6.6.144.1, by mkdir in
// the np/ of a live TPG:
//
//	np/fd00::1:3260    -> EINVAL
//	np/[fd00::1]:3260  -> accepted, reads back as [fd00::1]:3260
//	np/::1:3260        -> EINVAL
//	np/[::1]:3260      -> accepted
//
// Both directions count: a name that did not read back as its portal would be
// made and removed on every pass.
func TestPortalNameRoundTrip(t *testing.T) {
	cases := []struct {
		ip   string
		port uint16
		name string
	}{
		{"10.0.0.1", 3260, "10.0.0.1:3260"},
		{"0.0.0.0", 3260, "0.0.0.0:3260"},
		{"fd00::1", 3260, "[fd00::1]:3260"},
		{"::1", 3260, "[::1]:3260"},
		{"::", 3260, "[::]:3260"},
		{"fe80::5054:ff:fe12:350a", 3260, "[fe80::5054:ff:fe12:350a]:3260"},
		// Another port than the default, so that the port counts.
		{"fd00::1", 3261, "[fd00::1]:3261"},
	}
	for _, c := range cases {
		want := Portal{IP: mustAddr(c.ip), Port: c.port}
		if got := want.String(); got != c.name {
			t.Errorf("Portal{%s:%d}.String() = %q, want %q", c.ip, c.port, got, c.name)
		}
		got, ok := ParsePortal(c.name)
		if !ok {
			t.Errorf("ParsePortal(%q) failed", c.name)
			continue
		}
		if got != want {
			t.Errorf("ParsePortal(%q) = %s, want %s -- discovery must return the same "+
				"value the desired config holds or reconcile churns against it",
				c.name, got, want)
		}
	}
}

// TestPortalSpellingsAreOneValue: one IPv6 address can be written in many ways,
// and the kernel refuses a second portal on it.
func TestPortalSpellingsAreOneValue(t *testing.T) {
	for _, spellings := range [][]string{
		{"fd00::1", "fd00:0:0:0:0:0:0:1", "FD00::1", "fd00::0001", "[fd00::1]"},
		{"::", "0:0:0:0:0:0:0:0", "[::]"},
		{"10.0.0.1", "::ffff:10.0.0.1", "[10.0.0.1]"},
	} {
		first, ok := ParsePortal(spellings[0])
		if !ok {
			t.Fatalf("ParsePortal(%q) failed", spellings[0])
		}
		for _, s := range spellings[1:] {
			got, ok := ParsePortal(s)
			if !ok {
				t.Errorf("ParsePortal(%q) failed", s)
				continue
			}
			if got != first {
				t.Errorf("ParsePortal(%q) = %s, want it to equal ParsePortal(%q) = %s -- "+
					"these are one address, and treating them as two hands the kernel "+
					"the same endpoint twice", s, got, spellings[0], first)
			}
		}
	}
}

// TestParsePortalDefaultsThePort: an address alone is a portal on the default
// port.
func TestParsePortalDefaultsThePort(t *testing.T) {
	for _, s := range []string{"10.0.0.1", "fd00::1", "[fd00::1]"} {
		p, ok := ParsePortal(s)
		if !ok {
			t.Fatalf("ParsePortal(%q) failed", s)
		}
		// 0 stands for the default port, so a caller can tell that none was
		// written.
		if p.Port != 0 {
			t.Errorf("ParsePortal(%q).Port = %d, want 0 (unset)", s, p.Port)
		}
		if got := p.String(); got != s7(s) {
			t.Errorf("ParsePortal(%q).String() = %q, want the default port applied", s, got)
		}
	}
}

// TestParsePortalRejectsNonAddresses: the kernel's own refusal is an EINVAL
// that doesn't say what is wrong.
func TestParsePortalRejectsNonAddresses(t *testing.T) {
	for _, s := range []string{"", "target.example.com", "target.example.com:3260",
		"10.0.0.1:notaport", "10.0.0.999", "[fd00::1]:notaport", "[fd00::1"} {
		if p, ok := ParsePortal(s); ok {
			t.Errorf("ParsePortal(%q) = %s, want failure", s, p)
		}
	}
}

// TestUnbracketedIPv6WithAPortIsADifferentAddress: "fd00::1:3260" is not port
// 3260 of fd00::1 but another valid address. The kernel binds it although the
// host doesn't have it (IP_FREEBIND), so no error follows. String shows the
// address in brackets with its port.
func TestUnbracketedIPv6WithAPortIsADifferentAddress(t *testing.T) {
	got, ok := ParsePortal("fd00::1:3260")
	if !ok {
		t.Fatal("fd00::1:3260 is a valid IPv6 address and must parse as one")
	}
	want := Portal{IP: mustAddr("fd00::1:3260")}
	if got != want {
		t.Errorf("ParsePortal(\"fd00::1:3260\") = %s, want %s", got, want)
	}
	if bracketed, _ := ParsePortal("[fd00::1]:3260"); got.IP == bracketed.IP {
		t.Error("the two forms name DIFFERENT addresses; if they ever compare equal " +
			"the brackets have stopped meaning anything")
	}
}

// TestPortalZeroPortRenders: port 0 stands for the default, and String shows
// the port that the kernel uses.
func TestPortalZeroPortRenders(t *testing.T) {
	if got := (Portal{IP: netip.MustParseAddr("10.0.0.1")}).String(); got != "10.0.0.1:3260" {
		t.Errorf("Portal with unset port = %q, want 10.0.0.1:3260", got)
	}
}

// s7 is the expected form of an address on the default port.
func s7(bare string) string {
	p, _ := ParsePortal(bare)
	return netip.AddrPortFrom(p.IP, DefaultPortalPort).String()
}

// TestParsePortalRejectsZone: netip accepts an address with a zone, such as
// "fe80::1%eth0", and the kernel doesn't.
func TestParsePortalRejectsZone(t *testing.T) {
	for _, s := range []string{
		"fe80::1%eth0",
		"[fe80::1%eth0]",
		"[fe80::1%eth0]:3260",
	} {
		if p, ok := ParsePortal(s); ok {
			t.Errorf("ParsePortal(%q) accepted a zoned address as %v", s, p)
		}
	}
	// The same addresses are accepted without a zone.
	for _, s := range []string{"fe80::1", "[fe80::1]", "[fe80::1]:3260"} {
		if _, ok := ParsePortal(s); !ok {
			t.Errorf("ParsePortal(%q) rejected an unzoned address", s)
		}
	}
}

// TestWildcardPrecludesEverythingOnItsPort: the kernel compares two portal
// addresses in the family of the new one (iscsit_check_np_match in linux v6.6
// drivers/target/iscsi/iscsi_target.c), so to 0.0.0.0 an existing IPv6 portal
// looks the same. Measured on kernel 6.6: with [fd00:10:10::1]:9270 there,
// 0.0.0.0:9270 is refused and 10.10.0.99:9270 accepted.
func TestWildcardPrecludesEverythingOnItsPort(t *testing.T) {
	v4any := netip.MustParseAddr("0.0.0.0")
	v6any := netip.MustParseAddr("::")
	v4 := netip.MustParseAddr("10.10.0.1")
	v6 := netip.MustParseAddr("fd00:10:10::1")

	// Each wildcard precludes both families.
	for _, tc := range []struct{ w, other netip.Addr }{
		{v4any, v6}, {v4any, v4}, {v6any, v4}, {v6any, v6},
	} {
		if !wildcardPrecludes(tc.w, tc.other) {
			t.Errorf("wildcardPrecludes(%v, %v) = false; a live %v would be left "+
				"in place and the %v add would fail", tc.w, tc.other, tc.other, tc.w)
		}
	}

	// Another address precludes nothing.
	for _, tc := range []struct{ w, other netip.Addr }{
		{v4, v6}, {v4, v4}, {v6, v4}, {v6, v6},
	} {
		if wildcardPrecludes(tc.w, tc.other) {
			t.Errorf("wildcardPrecludes(%v, %v) = true, but %v is not a wildcard",
				tc.w, tc.other, tc.w)
		}
	}

	// The zero netip.Addr is not a wildcard.
	if wildcardPrecludes(netip.Addr{}, v4) || wildcardPrecludes(v4any, netip.Addr{}) {
		t.Error("an invalid address took part in a conflict decision")
	}
}

// TestPortalApplyOrderPutsWildcardsFirst: the kernel accepts 0.0.0.0 beside an
// IPv6 portal only if the wildcard is made first.
func TestPortalApplyOrderPutsWildcardsFirst(t *testing.T) {
	mk := func(ss ...string) []Portal {
		var out []Portal
		for _, s := range ss {
			p, ok := ParsePortal(s)
			if !ok {
				t.Fatalf("ParsePortal(%q) failed", s)
			}
			out = append(out, p)
		}
		return out
	}

	// The order that the kernel refuses.
	in := mk("[fd00:10:10::1]:3260", "10.10.0.1:3260", "0.0.0.0:3260")
	got := portalApplyOrder(in)
	if !got[0].IP.IsUnspecified() {
		t.Errorf("applied %v first; the wildcard must lead or the kernel refuses it", got[0])
	}

	// The others keep their order.
	if got[1].IP.String() != "fd00:10:10::1" || got[2].IP.String() != "10.10.0.1" {
		t.Errorf("specific portals were reordered: %v", got)
	}

	// The input is the caller's, and stays as it was.
	if in[0].IP.String() != "fd00:10:10::1" {
		t.Errorf("portalApplyOrder mutated its input: %v", in)
	}

	// Without a wildcard nothing moves.
	plain := mk("[fd00:10:10::1]:3260", "10.10.0.1:3260")
	out := portalApplyOrder(plain)
	for i := range plain {
		if out[i].key() != plain[i].key() {
			t.Errorf("a set with no wildcard was reordered: %v -> %v", plain, out)
			break
		}
	}
}

// TestPortalPruneClearsTheWayForAWildcard: a desired wildcard that is not live
// yet can't be made while another portal has its port (see wildcardPrecludes),
// even one that is itself desired. Once both are live, neither goes.
func TestPortalPruneClearsTheWayForAWildcard(t *testing.T) {
	mk := func(s string) Portal {
		p, ok := ParsePortal(s)
		if !ok {
			t.Fatalf("ParsePortal(%q) failed", s)
		}
		return p
	}
	v6 := mk("[fd00:10:10::1]:3260")
	any4 := mk("0.0.0.0:3260")
	v4 := mk("10.10.0.1:3260")
	other := mk("10.10.0.1:9260") // different port: never involved

	// The wildcard is not live yet, so the other must go although it is
	// desired.
	if !portalConflictsWithAny(v6, []Portal{v6, any4}, []Portal{v6}) {
		t.Error("did not prune a live portal blocking a desired wildcard, " +
			"which then cannot bind")
	}

	// Both are live and desired, so nothing goes.
	if portalConflictsWithAny(v6, []Portal{v6, any4}, []Portal{v6, any4}) {
		t.Error("pruned a portal in the steady state; this flaps on every reconcile")
	}
	if portalConflictsWithAny(any4, []Portal{v6, any4}, []Portal{v6, any4}) {
		t.Error("pruned the wildcard itself")
	}

	// A live wildcard is not in its own way.
	if portalConflictsWithAny(any4, []Portal{any4}, []Portal{any4}) {
		t.Error("the wildcard was treated as blocking itself")
	}

	// Another port is not affected.
	if portalConflictsWithAny(other, []Portal{other, any4}, []Portal{other}) {
		t.Error("pruned a portal on an unrelated port")
	}

	// The IPv4-mapped form is the same wildcard.
	mapped := Portal{IP: netip.MustParseAddr("::ffff:0.0.0.0"), Port: 3260}
	if !portalConflictsWithAny(v6, []Portal{v6, mapped}, []Portal{v6}) ||
		!portalConflictsWithAny(v4, []Portal{mapped}, []Portal{v4}) {
		t.Error("::ffff:0.0.0.0 was not treated as the wildcard it is created as")
	}
	if got := portalApplyOrder([]Portal{v6, mapped}); got[0] != mapped {
		t.Errorf("apply order = %v, want the mapped wildcard first", got)
	}

	// A live wildcard is in the way of a desired address.
	if !portalConflictsWithAny(any4, []Portal{v4}, []Portal{any4}) {
		t.Error("a live wildcard no longer conflicts with a desired specific address")
	}

	// A live portal that is merely not desired is in nobody's way. The later
	// prune removes it.
	if portalConflictsWithAny(v4, []Portal{v6}, []Portal{v4, v6}) {
		t.Error("an unrelated undesired portal was treated as a conflict")
	}
}

// TestConfigfsZeroValueIsRefused: without a root, paths would be relative to
// the working directory.
func TestConfigfsZeroValueIsRefused(t *testing.T) {
	m := New(&configfs.FS{})
	if _, err := m.Discover(); err == nil {
		t.Error("Discover on a zero-value FS returned no error")
	}
	t.Chdir(t.TempDir())
	if err := (&configfs.FS{}).Symlink("/target", "link"); err == nil {
		t.Error("Symlink on a zero-value FS returned no error")
	}
	// With a root it works.
	if _, err := New(configfs.New(t.TempDir())).Discover(); err != nil {
		t.Errorf("a properly constructed FS was refused: %v", err)
	}
}

// TestPoisonBackstoreNamesAreRejected: "." and ".." have only valid characters,
// but can't name a directory.
func TestPoisonBackstoreNamesAreRejected(t *testing.T) {
	for _, name := range []string{".", ".."} {
		cfg := Config{Backstores: []Backstore{{Type: FileIO, Name: name, Dev: "/tmp/x", Size: 1 << 20, WWN: testWWN}}}
		if err := cfg.Validate(); err == nil {
			t.Errorf("backstore name %q was accepted", name)
		}
	}
	ok := Config{Backstores: []Backstore{{Type: FileIO, Name: "vol0", Dev: "/tmp/x", Size: 1 << 20, WWN: testWWN}}}
	if err := ok.Validate(); err != nil {
		t.Errorf("a normal name was rejected: %v", err)
	}
}
