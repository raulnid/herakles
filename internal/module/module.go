// Package module is the contract between the herakles core and step modules.
//
// A module is compiled into the binary and registers itself from init:
//
//	func init() { module.Register("http", httpModule{}) }
//
// The core renders templates in the step config, decodes it into the value
// returned by NewConfig and calls Run with a context that carries the step
// timeout. Modules never see templates, metrics or logs.
package module

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/raulnid/herakles/internal/tmpl"
	"github.com/raulnid/herakles/internal/vars"
	"go.yaml.in/yaml/v3"
)

type Module interface {
	// NewConfig returns a pointer to a zero config struct with yaml tags.
	NewConfig() any
	Run(ctx context.Context, cfg any, env *Env) Result
}

// Optional interfaces a module may implement.
type (
	// Validator checks a config statically. Templated fields are zero values.
	Validator interface{ Validate(cfg any) error }
	// Outputs names the variables a step will set, so validate can check
	// references and the runner can skip steps whose inputs were skipped.
	Outputs interface{ Outputs(cfg any) []string }
	// BulkTransfer reports steps that move bulk data and get transfer_timeout.
	BulkTransfer interface{ IsTransfer(cfg any) bool }
)

// Env is what the core hands to a step. Vars is read-only for modules: new
// values go back through Result.Captured.
type Env struct {
	Target string
	// TraceParent is a W3C traceparent value for this step: one trace per
	// labor run, one span id per step. Modules that speak HTTP send it.
	TraceParent string
	Vars        *vars.Vars
	HTTPClient  *http.Client
	// TLSConfig holds the target's TLS settings (CA, client cert,
	// insecure_skip_verify), the same the HTTP client uses. Shared by the
	// cycle: Clone it before changing anything.
	TLSConfig *tls.Config
	UserAgent string
	// AllowedHosts, when non-empty, restricts the hosts this target may reach.
	AllowedHosts []string
}

// CheckHost verifies that host (without port) is permitted by AllowedHosts.
// When AllowedHosts is empty, every host is allowed.
func (e *Env) CheckHost(host string) error {
	if e == nil || len(e.AllowedHosts) == 0 {
		return nil
	}
	h := normHost(host)
	hAddr, hIsIP := netip.ParseAddr(h)
	if hIsIP == nil {
		hAddr = hAddr.Unmap()
	}
	for _, pat := range e.AllowedHosts {
		p := normHost(pat)
		if strings.HasPrefix(p, "*.") {
			suffix := p[1:] // ".example.com"
			if hIsIP != nil && strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return nil
			}
			continue
		}
		if pAddr, err := netip.ParseAddr(p); err == nil {
			if hIsIP == nil && hAddr == pAddr.Unmap() {
				return nil
			}
			continue
		}
		if h == p {
			return nil
		}
	}
	return fmt.Errorf("host %q is not in target allowed_hosts", host)
}

// normHost lowercases ASCII only: strings.ToLower turns U+0130 into "i", but
// the HTTP client dials the punycode name, which is another domain.
func normHost(host string) string {
	h := strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, strings.Trim(strings.TrimSpace(host), "[]"))
	return strings.TrimSuffix(h, ".")
}

type Result struct {
	Err error
	// Captured values. With Err set, those of a mutating step reach the cleanup
	// steps only: fill in what is needed to undo what the step did.
	Captured map[string]vars.Value
	// Phases of the last network request, e.g. dns, connect, tls, wait, transfer, total.
	Phases    map[string]time.Duration
	Transfers []Transfer
	// Cert is the certificate of the server's chain that expires first, nil
	// when the step did not talk TLS. See FirstToExpire.
	Cert *x509.Certificate
}

// FirstToExpire returns the certificate of the peer chain of a TLS connection
// with the earliest NotAfter, or nil. Connection state is kept on reused
// connections too, so it does not depend on a fresh handshake.
func FirstToExpire(cs *tls.ConnectionState) *x509.Certificate {
	if cs == nil {
		return nil
	}
	var first *x509.Certificate
	for _, c := range cs.PeerCertificates {
		if first == nil || c.NotAfter.Before(first.NotAfter) {
			first = c
		}
	}
	return first
}

type Transfer struct {
	Direction string // "upload" or "download"
	Bytes     int64
	Duration  time.Duration
}

func (t Transfer) BytesPerSecond() float64 {
	if t.Duration <= 0 {
		return 0
	}
	return float64(t.Bytes) / t.Duration.Seconds()
}

var (
	mu       sync.RWMutex
	registry = map[string]Module{}
)

// Register makes a module available under name. It panics on duplicates,
// which can only happen at init time.
func Register(name string, m Module) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := registry[name]; dup {
		panic(fmt.Sprintf("module %q registered twice", name))
	}
	registry[name] = m
}

func Get(name string) (Module, bool) {
	mu.RLock()
	defer mu.RUnlock()
	m, ok := registry[name]
	return m, ok
}

// Names lists registered modules, sorted.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Decode decodes a step config node into cfg, rejecting unknown fields.
func Decode(n *yaml.Node, cfg any) error {
	// yaml.Node.Decode has no strict mode, so round-trip through the encoder.
	b, err := yaml.Marshal(tmpl.Clone(n)) // an alias may point into another step
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// NonEmpty is the value of an assertion. It may be left out but not be empty:
// a template that renders to nothing would silently turn the check off.
type NonEmpty string

func (s *NonEmpty) UnmarshalYAML(n *yaml.Node) error {
	if err := n.Decode((*string)(s)); err != nil {
		return err
	}
	if *s == "" {
		return fmt.Errorf("line %d: the value of an assertion must not be empty", n.Line)
	}
	return nil
}

// Templated reports whether a config string still holds a template. During
// static validation templated fields keep their source text: they are set,
// but their value is unknown, so validators skip format checks on them.
func Templated(s string) bool { return strings.Contains(s, "{{") }

// DecodeStatic decodes an unrendered step config for validation. Templated
// strings stay as text; a template in a typed field (an int, a duration)
// leaves that field zero instead of failing.
func DecodeStatic(n *yaml.Node, cfg any) error {
	err := Decode(n, cfg)
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	var real []string
	for _, msg := range te.Errors {
		if !strings.Contains(msg, "`{{") { // yaml quotes the offending value in backticks
			real = append(real, msg)
		}
	}
	if len(real) == 0 {
		return nil
	}
	return &yaml.TypeError{Errors: real}
}

type redirectOriginKey struct{}

// RedirectPolicy records whether a cross-host HTTP redirect may reach
// loopback or link-local (e.g. cloud IMDS) addresses, based on the origin.
type RedirectPolicy struct {
	URL            *url.URL // where the redirect goes, to tell its host from a proxy in front of it
	AllowLoopback  bool
	AllowLinkLocal bool
}

// WithRedirectPolicy attaches a cross-host redirect IP policy to ctx so the
// transport's DialContext enforces it on resolved IPs (preventing DNS rebinding).
func WithRedirectPolicy(ctx context.Context, p RedirectPolicy) context.Context {
	return context.WithValue(ctx, redirectOriginKey{}, p)
}

// RedirectPolicyFrom returns the redirect IP policy attached to ctx, if any.
func RedirectPolicyFrom(ctx context.Context) (RedirectPolicy, bool) {
	p, ok := ctx.Value(redirectOriginKey{}).(RedirectPolicy)
	return p, ok
}

// Prefixes of IPv6 addresses that carry an IPv4 one: NAT64 and the deprecated
// IPv4-compatible form in the last 32 bits, 6to4 after its 16-bit prefix.
var (
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	v4Compat   = netip.MustParsePrefix("::/96")
	sixToFour  = netip.MustParsePrefix("2002::/16")
	metadataV6 = []netip.Addr{ // IPv6 endpoints of the metadata services, outside the link-local range
		netip.MustParseAddr("fd00:ec2::254"), // AWS
		netip.MustParseAddr("fd20:ce::254"),  // Google Cloud
	}
)

// embeddedV4 returns the IPv4 address a network may deliver addr to, or addr.
func embeddedV4(addr netip.Addr) netip.Addr {
	b := addr.As16()
	switch {
	case nat64.Contains(addr), v4Compat.Contains(addr):
		return netip.AddrFrom4([4]byte(b[12:]))
	case sixToFour.Contains(addr):
		return netip.AddrFrom4([4]byte(b[2:6]))
	}
	return addr
}

// CheckRedirectAddr rejects loopback, unspecified, or link-local and cloud
// metadata addresses (such as 169.254.169.254), also in their IPv6 forms,
// unless permitted by p.
func CheckRedirectAddr(addr netip.Addr, p RedirectPolicy) error {
	addr = addr.Unmap().WithZone("")
	for _, a := range []netip.Addr{addr, embeddedV4(addr)} {
		if (a.IsLoopback() || a.IsUnspecified()) && !p.AllowLoopback {
			return fmt.Errorf("redirect to loopback address %s blocked", addr)
		}
		if (a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || slices.Contains(metadataV6, a)) && !p.AllowLinkLocal {
			return fmt.Errorf("redirect to link-local address %s blocked", addr)
		}
	}
	return nil
}

// IsLoopbackHost reports whether host (without port) is localhost, *.localhost,
// or a loopback/unspecified IP literal.
func IsLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		return addr.IsLoopback() || addr.IsUnspecified()
	}
	return false
}

// IsLinkLocalHost reports whether host (without port) is a link-local IP literal.
func IsLinkLocalHost(host string) bool {
	if addr, err := netip.ParseAddr(strings.TrimSpace(host)); err == nil {
		addr = addr.Unmap()
		return addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast()
	}
	return false
}
