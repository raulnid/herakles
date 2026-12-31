// Package dnsstep is the dns module: resolve DNS records (A, AAAA, CNAME, TXT,
// MX, SRV), assert expected answers, and capture records for later steps (such
// as fanning out with foreach to probe every backend IP behind a hostname).
package dnsstep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/vars"
)

func init() { module.Register("dns", Module{}) }

var validTypes = map[string]bool{
	"A":     true,
	"AAAA":  true,
	"CNAME": true,
	"TXT":   true,
	"MX":    true,
	"SRV":   true,
}

type Config struct {
	Name    string             `yaml:"name"`   // hostname to query
	Type    string             `yaml:"type"`   // A (default), AAAA, CNAME, TXT, MX, SRV
	Server  string             `yaml:"server"` // optional custom DNS server (host:port)
	Capture map[string]Capture `yaml:"capture"`
	Assert  Assert             `yaml:"assert"`
}

// Capture stores resolved records in a variable. Exactly one of First or All
// must be true.
type Capture struct {
	First  bool `yaml:"first"` // first sorted record as a string
	All    bool `yaml:"all"`   // every sorted record as a list, for foreach
	Secret bool `yaml:"secret"`
}

type Assert struct {
	MinRecords *int            `yaml:"min_records"` // default 1
	Equals     module.NonEmpty `yaml:"equals"`      // at least one record equals this value
	Contains   module.NonEmpty `yaml:"contains"`    // at least one record contains this substring
	Matches    module.NonEmpty `yaml:"matches"`     // at least one record matches this RE2 regexp
}

type Module struct{}

func (Module) NewConfig() any { return &Config{} }

func (Module) Outputs(cfg any) []string {
	c := cfg.(*Config)
	out := make([]string, 0, len(c.Capture))
	for name := range c.Capture {
		out = append(out, name)
	}
	return out
}

func (Module) Validate(cfg any) error {
	c := cfg.(*Config)
	var errs []error
	if c.Name == "" {
		errs = append(errs, errors.New("name is required"))
	}
	if c.Type != "" && !module.Templated(c.Type) {
		if !validTypes[strings.ToUpper(c.Type)] {
			errs = append(errs, fmt.Errorf("type %q: want one of A, AAAA, CNAME, TXT, MX, SRV", c.Type))
		}
	}
	if c.Server != "" && !module.Templated(c.Server) {
		if _, _, err := net.SplitHostPort(c.Server); err != nil {
			errs = append(errs, fmt.Errorf("server: %w", err))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Capture)) {
		cp := c.Capture[name]
		if cp.First == cp.All {
			errs = append(errs, fmt.Errorf("capture %q: set exactly one of first or all", name))
		}
	}
	if c.Assert.MinRecords != nil && *c.Assert.MinRecords < 0 {
		errs = append(errs, errors.New("assert min_records must be >= 0"))
	}
	if c.Assert.Matches != "" && !module.Templated(string(c.Assert.Matches)) {
		if _, err := compileRegex(string(c.Assert.Matches)); err != nil {
			errs = append(errs, fmt.Errorf("assert matches %q: %w", c.Assert.Matches, err))
		}
	}
	return errors.Join(errs...)
}

func (Module) Run(ctx context.Context, cfg any, env *module.Env) module.Result {
	c := cfg.(*Config)
	res := module.Result{Phases: map[string]time.Duration{}}
	start := time.Now()
	if c.Name == "" {
		return fail(&res, start, errors.New("name is required"))
	}
	if err := env.CheckHost(c.Name); err != nil {
		return fail(&res, start, err)
	}
	qtype := strings.ToUpper(cmp.Or(c.Type, "A"))
	if !validTypes[qtype] {
		return fail(&res, start, fmt.Errorf("type %q: want one of A, AAAA, CNAME, TXT, MX, SRV", c.Type))
	}

	resolver := net.DefaultResolver
	var asked atomic.Bool
	if c.Server != "" {
		host, _, err := net.SplitHostPort(c.Server)
		if err == nil {
			err = env.CheckHost(host)
		}
		if err != nil {
			return fail(&res, start, fmt.Errorf("server: %w", err))
		}
		server := c.Server
		resolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				asked.Store(true)
				var d net.Dialer
				return d.DialContext(ctx, network, server)
			},
		}
	}

	t := time.Now()
	records, err := lookup(ctx, resolver, qtype, c.Name)
	res.Phases["dns"] = time.Since(t)
	if err == nil && c.Server != "" && !asked.Load() {
		err = fmt.Errorf("%s is an IP address or in this machine's hosts file: server %s was not asked", c.Name, c.Server)
	}
	if err != nil {
		// Allow NXDOMAIN / no-such-host when min_records is explicitly 0 and no content assertions exist.
		var dnsErr *net.DNSError
		if c.Assert.MinRecords != nil && *c.Assert.MinRecords == 0 && errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			records = nil
		} else {
			return fail(&res, start, err)
		}
	}

	// Errors list the records, and a secret capture may be one of them.
	var secret []any
	for _, cp := range c.Capture {
		if cp.Secret {
			secret = append(secret, toAny(records)...)
			break
		}
	}
	mask := env.Vars.With(secret...)

	minRecs := 1
	if c.Assert.MinRecords != nil {
		minRecs = *c.Assert.MinRecords
	}
	if len(records) < minRecs {
		return fail(&res, start, fmt.Errorf("dns %s %s returned %d records, want at least %d", qtype, c.Name, len(records), minRecs))
	}
	if c.Assert.Equals != "" && !slices.Contains(records, string(c.Assert.Equals)) {
		return fail(&res, start, errors.New(mask.RedactError(fmt.Sprintf("dns %s %s returned %v, none equals %q", qtype, c.Name, records, c.Assert.Equals))))
	}
	if c.Assert.Contains != "" && !slices.ContainsFunc(records, func(r string) bool { return strings.Contains(r, string(c.Assert.Contains)) }) {
		return fail(&res, start, errors.New(mask.RedactError(fmt.Sprintf("dns %s %s returned %v, none contains %q", qtype, c.Name, records, c.Assert.Contains))))
	}
	if c.Assert.Matches != "" {
		re, err := compileRegex(string(c.Assert.Matches))
		if err != nil {
			return fail(&res, start, fmt.Errorf("assert matches %q: %w", c.Assert.Matches, err))
		}
		if !slices.ContainsFunc(records, re.MatchString) {
			return fail(&res, start, errors.New(mask.RedactError(fmt.Sprintf("dns %s %s returned %v, none matches %q", qtype, c.Name, records, c.Assert.Matches))))
		}
	}

	captured := map[string]vars.Value{}
	for _, name := range slices.Sorted(maps.Keys(c.Capture)) {
		cp := c.Capture[name]
		if cp.All {
			captured[name] = vars.Value{Raw: toAny(records), Secret: cp.Secret}
			continue
		}
		if len(records) == 0 {
			return fail(&res, start, fmt.Errorf("capture %q: dns %s %s returned no records", name, qtype, c.Name))
		}
		captured[name] = vars.Value{Raw: records[0], Secret: cp.Secret}
	}
	res.Captured = captured
	res.Phases["total"] = time.Since(start)
	return res
}

func toAny(records []string) []any {
	list := make([]any, len(records))
	for i, r := range records {
		list[i] = r
	}
	return list
}

func lookup(ctx context.Context, r *net.Resolver, qtype, name string) ([]string, error) {
	switch qtype {
	case "A":
		ips, err := r.LookupNetIP(ctx, "ip4", name)
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(ips))
		for _, ip := range ips {
			out = append(out, ip.Unmap().String())
		}
		slices.Sort(out)
		return slices.Compact(out), nil
	case "AAAA":
		ips, err := r.LookupNetIP(ctx, "ip6", name)
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(ips))
		for _, ip := range ips {
			out = append(out, ip.String())
		}
		slices.Sort(out)
		return slices.Compact(out), nil
	case "CNAME":
		cname, err := r.LookupCNAME(ctx, name)
		if err != nil {
			return nil, err
		}
		cname = strings.TrimSuffix(cname, ".")
		if cname == "" || strings.EqualFold(cname, strings.TrimSuffix(name, ".")) {
			return nil, nil // without a CNAME the resolver returns the name itself
		}
		return []string{cname}, nil
	case "TXT":
		txts, err := r.LookupTXT(ctx, name)
		if err != nil {
			return nil, err
		}
		out := slices.Clone(txts)
		slices.Sort(out)
		return out, nil
	case "MX":
		mxs, err := r.LookupMX(ctx, name)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(mxs, func(a, b *net.MX) int {
			if c := cmp.Compare(a.Pref, b.Pref); c != 0 {
				return c
			}
			return cmp.Compare(a.Host, b.Host)
		})
		out := make([]string, 0, len(mxs))
		for _, mx := range mxs {
			out = append(out, fmt.Sprintf("%d %s", mx.Pref, strings.TrimSuffix(mx.Host, ".")))
		}
		return out, nil
	case "SRV":
		_, srvs, err := r.LookupSRV(ctx, "", "", name)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(srvs, func(a, b *net.SRV) int {
			if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
				return c
			}
			if c := cmp.Compare(a.Weight, b.Weight); c != 0 {
				return c
			}
			if c := cmp.Compare(a.Port, b.Port); c != 0 {
				return c
			}
			return cmp.Compare(a.Target, b.Target)
		})
		out := make([]string, 0, len(srvs))
		for _, s := range srvs {
			out = append(out, fmt.Sprintf("%d %d %d %s", s.Priority, s.Weight, s.Port, strings.TrimSuffix(s.Target, ".")))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported record type %q", qtype)
	}
}

func fail(res *module.Result, start time.Time, err error) module.Result {
	res.Err = err
	res.Phases["total"] = time.Since(start)
	return *res
}

const maxCachedRegex = 1024

var (
	regexMu sync.RWMutex
	regexes = map[string]*regexp.Regexp{}
)

func compileRegex(expr string) (*regexp.Regexp, error) {
	regexMu.RLock()
	re, ok := regexes[expr]
	regexMu.RUnlock()
	if ok {
		return re, nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	regexMu.Lock()
	if len(regexes) >= maxCachedRegex {
		clear(regexes)
	}
	regexes[expr] = re
	regexMu.Unlock()
	return re, nil
}
