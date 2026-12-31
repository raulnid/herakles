package module

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestCheckRedirectAddr(t *testing.T) {
	const loopback, linkLocal = 1, 2 // what the policy has to allow
	for addr, needs := range map[string]int{
		"10.0.0.1": 0, "192.168.1.1": 0, "8.8.8.8": 0, "2001:db8::1": 0, "fd00::1": 0,
		"127.0.0.1": loopback, "127.255.255.254": loopback, "::1": loopback, "0.0.0.0": loopback, "::": loopback, "::ffff:127.0.0.1": loopback,
		"169.254.169.254": linkLocal, "fe80::1": linkLocal, "::ffff:169.254.169.254": linkLocal, "224.0.0.1": linkLocal, "ff02::1": linkLocal,
	} {
		for allowed := range 4 {
			err := CheckRedirectAddr(netip.MustParseAddr(addr), RedirectPolicy{AllowLoopback: allowed&loopback != 0, AllowLinkLocal: allowed&linkLocal != 0})
			if want := needs&^allowed != 0; (err != nil) != want {
				t.Errorf("%s with policy %02b: err = %v, want blocked = %v", addr, allowed, err, want)
			}
		}
	}
}

func TestLocalHostNames(t *testing.T) {
	for host, want := range map[string][2]bool{ // loopback, link-local
		"localhost": {true, false}, "LOCALHOST.": {true, false}, "api.localhost": {true, false}, "127.0.0.2": {true, false}, "::1": {true, false}, "0.0.0.0": {true, false}, "::ffff:127.0.0.1": {true, false},
		"169.254.169.254": {false, true}, "fe80::1": {false, true}, "::ffff:169.254.0.1": {false, true},
		"example.com": {}, "notlocalhost": {}, "localhost.example.com": {}, "10.0.0.1": {}, "": {},
	} {
		if got := [2]bool{IsLoopbackHost(host), IsLinkLocalHost(host)}; got != want {
			t.Errorf("%q: loopback, link-local = %v, want %v", host, got, want)
		}
	}
}

func TestRedirectPolicyTravelsInTheContext(t *testing.T) {
	if _, ok := RedirectPolicyFrom(context.Background()); ok {
		t.Error("a policy out of nowhere")
	}
	want := RedirectPolicy{AllowLoopback: true}
	if got, ok := RedirectPolicyFrom(WithRedirectPolicy(context.Background(), want)); !ok || got != want {
		t.Errorf("got %+v, %v", got, ok)
	}
}

func TestFirstToExpire(t *testing.T) {
	now := time.Now()
	cert := func(d time.Duration) *x509.Certificate { return &x509.Certificate{NotAfter: now.Add(d)} }
	leaf, intermediate, root := cert(2*time.Hour), cert(time.Hour), cert(3*time.Hour)
	for name, tc := range map[string]struct {
		cs   *tls.ConnectionState
		want *x509.Certificate
	}{
		"no TLS":               {nil, nil},
		"no certificate":       {&tls.ConnectionState{}, nil},
		"only a leaf":          {&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}, leaf},
		"the intermediate":     {&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf, intermediate, root}}, intermediate},
		"a tie keeps the leaf": {&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf, cert(2 * time.Hour)}}, leaf},
	} {
		if got := FirstToExpire(tc.cs); got != tc.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestRegistry(t *testing.T) {
	defer delete(registry, "zz-test")
	defer delete(registry, "aa-test")
	Register("zz-test", nil)
	Register("aa-test", nil)
	if _, ok := Get("aa-test"); !ok {
		t.Error("a registered module is not found")
	}
	if _, ok := Get("AA-test"); ok {
		t.Error("names are case-sensitive")
	}
	if names := Names(); !slices.IsSorted(names) || !slices.Contains(names, "zz-test") {
		t.Errorf("Names = %v", names)
	}
}

func TestDecodeStatic(t *testing.T) {
	type cfg struct {
		N    int            `yaml:"n"`
		D    time.Duration  `yaml:"d"`
		B    *bool          `yaml:"b"`
		S    string         `yaml:"s"`
		List []int          `yaml:"list"`
		M    map[string]int `yaml:"m"`
	}
	for src, want := range map[string]string{
		`{n: "{{ .vars.n }}", d: "{{ .vars.d }}", b: "{{ .vars.b }}", s: "{{ .vars.s }}", list: ["{{ .vars.x }}", 2], m: {a: "{{ .vars.x }}"}}`: "",
		`{n: many}`:                     "many",
		`{n: "{{ .vars.n }}", d: soon}`: "soon", // the template does not hide the real mistake
		`{n: "{{ .vars.n }}", nope: 1}`: "nope not found",
		`{list: "x{{ .vars.n }}"}`:      "cannot unmarshal", // a template cannot become a list
		`null`:                          "",
	} {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
			t.Fatal(err)
		}
		var c cfg
		err := DecodeStatic(doc.Content[0], &c)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: err = %v, want %q", src, err, want)
		}
	}
}

func TestCheckHostOddities(t *testing.T) {
	env := &Env{AllowedHosts: []string{"*.example.com", "[2001:db8::1]", "Api.Internal."}}
	for host, ok := range map[string]bool{
		"a.example.com": true, "A.EXAMPLE.COM.": true, "[2001:db8::1]": true, "2001:DB8:0::1": true, "api.internal": true,
		".example.com": false, "example.com": false, "a.example.com.evil.org": false, "2001:db8::2": false, "": false,
	} {
		if err := env.CheckHost(host); (err == nil) != ok {
			t.Errorf("CheckHost(%q) = %v, want allowed = %v", host, err, ok)
		}
	}
	if err := (*Env)(nil).CheckHost("x"); err != nil {
		t.Errorf("no env: %v", err)
	}
}
