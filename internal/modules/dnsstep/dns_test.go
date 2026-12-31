package dnsstep

import (
	"context"
	"encoding/binary"
	"net"
	"reflect"
	"strings"
	"testing"

	"github.com/raulnid/herakles/internal/module"
)

// fakeDNS runs a minimal in-process RFC 1035 UDP DNS responder on 127.0.0.1:0
// so tests exercise Go's pure-Go DNS resolver completely offline.
func fakeDNS(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })

	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if resp := buildDNSReply(buf[:n]); resp != nil {
				_, _ = pc.WriteTo(resp, addr)
			}
		}
	}()
	return pc.LocalAddr().String()
}

func buildDNSReply(req []byte) []byte {
	if len(req) < 12 {
		return nil
	}
	qname, off := decodeQName(req, 12)
	if off+4 > len(req) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(req[off : off+2])
	qend := off + 4

	var answers [][]byte
	rcode := byte(0) // NOERROR
	switch strings.ToLower(strings.TrimSuffix(qname, ".")) {
	case "api.example.test":
		switch qtype {
		case 1: // A
			answers = append(answers,
				dnsRR(1, net.IPv4(10, 0, 0, 2).To4()),
				dnsRR(1, net.IPv4(10, 0, 0, 1).To4()),
			)
		case 28: // AAAA
			answers = append(answers, dnsRR(28, net.ParseIP("2001:db8::1").To16()))
		case 16: // TXT
			txt := "v=spf1 include:_spf.example.test -all"
			rdata := append([]byte{byte(len(txt))}, []byte(txt)...)
			answers = append(answers, dnsRR(16, rdata))
		case 15: // MX
			rdata := make([]byte, 2)
			binary.BigEndian.PutUint16(rdata, 10)
			rdata = append(rdata, encodeDNSName("mail.example.test")...)
			answers = append(answers, dnsRR(15, rdata))
		}
	case "alias.example.test":
		if qtype == 5 { // CNAME
			answers = append(answers, dnsRR(5, encodeDNSName("api.example.test")))
		}
	case "_https._tcp.example.test":
		if qtype == 33 { // SRV
			rdata := make([]byte, 6)
			binary.BigEndian.PutUint16(rdata[0:2], 10)
			binary.BigEndian.PutUint16(rdata[2:4], 20)
			binary.BigEndian.PutUint16(rdata[4:6], 443)
			rdata = append(rdata, encodeDNSName("api.example.test")...)
			answers = append(answers, dnsRR(33, rdata))
		}
	case "nx.example.test":
		rcode = 3 // NXDOMAIN
	}

	resp := make([]byte, 12)
	copy(resp[0:2], req[0:2])                // ID
	resp[2] = 0x81                           // QR=1, RD=1
	resp[3] = 0x80 | rcode                   // RA=1, RCODE
	binary.BigEndian.PutUint16(resp[4:6], 1) // QDCOUNT
	binary.BigEndian.PutUint16(resp[6:8], uint16(len(answers)))
	resp = append(resp, req[12:qend]...)
	for _, rr := range answers {
		resp = append(resp, rr...)
	}
	return resp
}

func dnsRR(qtype uint16, rdata []byte) []byte {
	rr := []byte{0xc0, 0x0c} // pointer to question name at offset 12
	hdr := make([]byte, 10)
	binary.BigEndian.PutUint16(hdr[0:2], qtype)
	binary.BigEndian.PutUint16(hdr[2:4], 1) // IN
	binary.BigEndian.PutUint32(hdr[4:8], 60)
	binary.BigEndian.PutUint16(hdr[8:10], uint16(len(rdata)))
	rr = append(rr, hdr...)
	return append(rr, rdata...)
}

func decodeQName(msg []byte, off int) (string, int) {
	var parts []string
	for off < len(msg) {
		n := int(msg[off])
		off++
		if n == 0 {
			break
		}
		if off+n > len(msg) {
			return "", len(msg)
		}
		parts = append(parts, string(msg[off:off+n]))
		off += n
	}
	return strings.Join(parts, "."), off
}

func encodeDNSName(name string) []byte {
	var out []byte
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		out = append(out, byte(len(label)))
		out = append(out, []byte(label)...)
	}
	return append(out, 0)
}

func TestLookupTypesAssertAndCapture(t *testing.T) {
	srv := fakeDNS(t)

	// A records: sorted, deduplicated, captured as first and all.
	res := Module{}.Run(context.Background(), &Config{
		Name:   "api.example.test",
		Server: srv,
		Capture: map[string]Capture{
			"ip":  {First: true},
			"ips": {All: true},
		},
		Assert: Assert{Equals: "10.0.0.2", Matches: `^10\.0\.0\.1$`},
	}, &module.Env{})
	if res.Err != nil {
		t.Fatalf("A lookup failed: %v", res.Err)
	}
	if res.Captured["ip"].Raw != "10.0.0.1" {
		t.Errorf("first ip = %v, want 10.0.0.1", res.Captured["ip"].Raw)
	}
	if !reflect.DeepEqual(res.Captured["ips"].Raw, []any{"10.0.0.1", "10.0.0.2"}) {
		t.Errorf("all ips = %#v", res.Captured["ips"].Raw)
	}
	if _, ok := res.Phases["dns"]; !ok {
		t.Errorf("dns phase missing: %v", res.Phases)
	}

	// AAAA, CNAME, TXT, MX, SRV
	cases := []struct {
		typ, name string
		assert    Assert
		want      string
	}{
		{"AAAA", "api.example.test", Assert{Equals: "2001:db8::1"}, "2001:db8::1"},
		{"CNAME", "alias.example.test", Assert{Equals: "api.example.test"}, "api.example.test"},
		{"TXT", "api.example.test", Assert{Contains: "v=spf1", Matches: `-all$`}, "v=spf1 include:_spf.example.test -all"},
		{"MX", "api.example.test", Assert{Equals: "10 mail.example.test"}, "10 mail.example.test"},
		{"SRV", "_https._tcp.example.test", Assert{Equals: "10 20 443 api.example.test"}, "10 20 443 api.example.test"},
	}
	for _, tc := range cases {
		t.Run(tc.typ, func(t *testing.T) {
			r := Module{}.Run(context.Background(), &Config{
				Name:    tc.name,
				Type:    tc.typ,
				Server:  srv,
				Capture: map[string]Capture{"v": {First: true}},
				Assert:  tc.assert,
			}, &module.Env{})
			if r.Err != nil {
				t.Fatalf("%s failed: %v", tc.typ, r.Err)
			}
			if r.Captured["v"].Raw != tc.want {
				t.Errorf("%s got %q, want %q", tc.typ, r.Captured["v"].Raw, tc.want)
			}
		})
	}
}

func TestDNSAssertionsFailAndNXDomain(t *testing.T) {
	srv := fakeDNS(t)

	// Assertion mismatches
	for name, a := range map[string]Assert{
		"equals":      {Equals: "192.0.2.1"},
		"contains":    {Contains: "nope"},
		"matches":     {Matches: `^192\.`},
		"min_records": {MinRecords: new(3)},
	} {
		t.Run(name, func(t *testing.T) {
			res := Module{}.Run(context.Background(), &Config{Name: "api.example.test", Server: srv, Assert: a}, &module.Env{})
			if res.Err == nil {
				t.Errorf("%s: expected failure", name)
			}
		})
	}

	// NXDOMAIN fails by default, passes when min_records: 0.
	if res := (Module{}).Run(context.Background(), &Config{Name: "nx.example.test", Server: srv}, &module.Env{}); res.Err == nil {
		t.Error("NXDOMAIN must fail by default")
	}
	zero := 0
	res := Module{}.Run(context.Background(), &Config{
		Name:    "nx.example.test",
		Server:  srv,
		Capture: map[string]Capture{"ips": {All: true}},
		Assert:  Assert{MinRecords: &zero},
	}, &module.Env{})
	if res.Err != nil {
		t.Fatalf("NXDOMAIN with min_records=0 failed: %v", res.Err)
	}
	if !reflect.DeepEqual(res.Captured["ips"].Raw, []any{}) {
		t.Errorf("empty capture = %#v, want []any{}", res.Captured["ips"].Raw)
	}
}

func TestDNSAllowedHosts(t *testing.T) {
	srv := fakeDNS(t)
	res := Module{}.Run(context.Background(), &Config{Name: "api.example.test", Server: srv}, &module.Env{AllowedHosts: []string{"other.test"}})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "allowed_hosts") {
		t.Errorf("err = %v, want allowed_hosts error", res.Err)
	}
	res = Module{}.Run(context.Background(), &Config{Name: "api.example.test", Server: srv}, &module.Env{AllowedHosts: []string{"*.example.test", "127.0.0.1"}})
	if res.Err != nil {
		t.Errorf("allowed wildcard failed: %v", res.Err)
	}
}

func TestDNSValidateAndOutputs(t *testing.T) {
	neg := -1
	err := Module{}.Validate(&Config{
		Type:    "BOGUS",
		Server:  "noport",
		Capture: map[string]Capture{"both": {First: true, All: true}, "none": {}},
		Assert:  Assert{MinRecords: &neg, Matches: "[bad"},
	})
	for _, want := range []string{"name is required", `type "BOGUS"`, "server:", `capture "both"`, `capture "none"`, "min_records", `assert matches "[bad"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate err %v missing %q", err, want)
		}
	}
	valid := &Config{Name: "api.example.com", Type: "AAAA", Server: "10.96.0.10:53", Capture: map[string]Capture{"ip": {First: true}}}
	if err := (Module{}).Validate(valid); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
	if outs := (Module{}).Outputs(valid); !reflect.DeepEqual(outs, []string{"ip"}) {
		t.Errorf("Outputs = %v", outs)
	}
}
