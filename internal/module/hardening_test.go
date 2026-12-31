package module

import (
	"net/netip"
	"testing"
)

func TestRedirectGuardIPv6FormsOfBlockedAddresses(t *testing.T) {
	for _, a := range []string{
		"::ffff:169.254.169.254", "::ffff:169.254.169.254%eth0", "fe80::1%eth0", "::1", "::1%lo", "::", // already blocked
		"64:ff9b::169.254.169.254", "64:ff9b::127.0.0.1", // NAT64
		"2002:a9fe:a9fe::1", "2002:7f00:1::", // 6to4
		"::169.254.169.254", "::127.0.0.1", // IPv4-compatible
		"fd00:ec2::254", "fd20:ce::254", // AWS and Google Cloud metadata over IPv6
	} {
		if err := CheckRedirectAddr(netip.MustParseAddr(a), RedirectPolicy{}); err == nil {
			t.Errorf("redirect to %s allowed", a)
		}
		if err := CheckRedirectAddr(netip.MustParseAddr(a), RedirectPolicy{AllowLoopback: true, AllowLinkLocal: true}); err != nil {
			t.Errorf("policy that allows both: %v", err)
		}
	}
	for _, a := range []string{"10.0.0.1", "93.184.216.34", "2001:db8::1", "64:ff9b::10.0.0.1", "2002:0a00:1::1", "fd00:ec2::253"} {
		if err := CheckRedirectAddr(netip.MustParseAddr(a), RedirectPolicy{}); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
}
