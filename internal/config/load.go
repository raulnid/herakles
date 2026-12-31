package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// maxConfigBytes caps config file size so a misconfigured path cannot OOM the process.
const maxConfigBytes = 10 << 20

// maxAliasedNodes caps what YAML aliases add: steps are copied with their aliases expanded.
const maxAliasedNodes = 100_000

// VarName is the form of variable names, so they work as {{ .vars.name }}.
var VarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Load reads, decodes and structurally validates a config file.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxConfigBytes {
		return nil, fmt.Errorf("config exceeds %d byte limit", maxConfigBytes)
	}
	return Parse(b)
}

func Parse(b []byte) (*Config, error) {
	c := &Config{
		Interval:        DefaultInterval,
		StepTimeout:     DefaultStepTimeout,
		TransferTimeout: DefaultTransferTimeout,
		Listen:          DefaultListen,
		UserAgent:       DefaultUserAgent,
	}
	if err := checkNodes(b); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// checkNodes covers what the decoder does not see in steps, which decode
// themselves: duplicate keys, where the last one would win, and aliases, whose
// expansion can be endless. It also rejects a second document, which the
// decoder would leave unread.
func checkNodes(b []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for i := 0; ; i++ {
		var doc yaml.Node
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if i > 0 && doc.Content[0].ShortTag() != "!!null" {
			return fmt.Errorf("line %d: only one YAML document is allowed", doc.Content[0].Line)
		}
		aliased := 0
		if err := checkNode(&doc, false, &aliased); err != nil {
			return err
		}
	}
}

func checkNode(n *yaml.Node, inAlias bool, aliased *int) error {
	if n.Kind == yaml.AliasNode {
		return checkNode(n.Alias, true, aliased)
	}
	if inAlias {
		if *aliased++; *aliased > maxAliasedNodes {
			return fmt.Errorf("line %d: aliases expand to more than %d values", n.Line, maxAliasedNodes)
		}
	}
	keys := map[string]int{}
	for i, c := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 && c.Kind == yaml.ScalarNode {
			if line, dup := keys[c.Value]; dup {
				return fmt.Errorf("line %d: mapping key %q already defined at line %d", c.Line, c.Value, line)
			}
			keys[c.Value] = c.Line
		}
		if err := checkNode(c, inAlias, aliased); err != nil {
			return err
		}
	}
	return nil
}

// OnlyTarget drops every target except name.
func (c *Config) OnlyTarget(name string) error {
	for _, t := range c.Targets {
		if t.Name == name {
			c.Targets = []Target{t}
			return nil
		}
	}
	return fmt.Errorf("target %q not found", name)
}

func (c *Config) validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if c.Interval <= 0 {
		add("interval must be > 0")
	}
	if c.StepTimeout <= 0 {
		add("step_timeout must be > 0")
	}
	if c.TransferTimeout <= 0 {
		add("transfer_timeout must be > 0")
	}
	checkVars := func(where string, vs map[string]Var) {
		for name, v := range vs {
			if !VarName.MatchString(name) {
				add("%s: var %q: name must match %s", where, name, VarName)
			}
			n := 0
			for _, set := range []bool{v.Value != nil, v.File != "", v.Env != ""} {
				if set {
					n++
				}
			}
			if n != 1 {
				add("%s: var %q: exactly one of value, file or env is required", where, name)
			}
		}
	}
	checkVars("vars", c.Vars)

	if len(c.Targets) == 0 {
		add("at least one target is required")
	}
	targets := map[string]bool{}
	for i, t := range c.Targets {
		if t.Name == "" {
			add("targets[%d]: name is required", i)
		} else if targets[t.Name] {
			add("target %q: duplicate name", t.Name)
		}
		targets[t.Name] = true
		checkVars("target "+t.Name, t.Vars)
		if (t.TLS.CertFile == "") != (t.TLS.KeyFile == "") {
			add("target %q: tls cert_file and key_file go together", t.Name)
		}
		if t.TLS.MinVersion != "" && t.TLS.MinVersion != "1.2" && t.TLS.MinVersion != "1.3" {
			add("target %q: tls min_version %q must be \"1.2\" or \"1.3\"", t.Name, t.TLS.MinVersion)
		}
		for _, h := range t.AllowedHosts {
			if err := validateAllowedHost(h); err != nil {
				add("target %q: allowed_hosts %q: %v", t.Name, h, err)
			}
		}
	}

	if len(c.Labors) == 0 {
		add("at least one labor is required")
	}
	labors := map[string]bool{}
	for i, l := range c.Labors {
		if l.Name == "" {
			add("labors[%d]: name is required", i)
		} else if labors[l.Name] {
			add("labor %q: duplicate name", l.Name)
		}
		labors[l.Name] = true
		if len(l.Steps) == 0 {
			add("labor %q: at least one step is required", l.Name)
		}
		// steps and finally share the step metric label, so names are unique across both.
		steps := map[string]bool{}
		for j, s := range append(append([]Step{}, l.Steps...), l.Finally...) {
			if s.Name == "" {
				add("labor %q: step %d: name is required", l.Name, j)
			} else if steps[s.Name] {
				add("labor %q: step %q: duplicate name", l.Name, s.Name)
			}
			steps[s.Name] = true
			if s.Timeout < 0 {
				add("labor %q: step %q: timeout must be >= 0", l.Name, s.Name)
			}
			if s.Retry != nil {
				if s.Retry.Attempts < 1 || s.Retry.Attempts > MaxRetryAttempts {
					add("labor %q: step %q: retry attempts must be between 1 and %d", l.Name, s.Name, MaxRetryAttempts)
				}
				delay := DefaultRetryDelay
				if s.Retry.Delay != nil {
					delay = *s.Retry.Delay
				}
				if delay < 0 {
					add("labor %q: step %q: retry delay must be >= 0", l.Name, s.Name)
				}
				if s.Retry.MaxDelay < 0 {
					add("labor %q: step %q: retry max_delay must be >= 0", l.Name, s.Name)
				} else if s.Retry.MaxDelay > 0 && s.Retry.MaxDelay < delay {
					add("labor %q: step %q: retry max_delay (%s) must be >= delay (%s)", l.Name, s.Name, s.Retry.MaxDelay, delay)
				}
			}
		}
	}
	return errors.Join(errs...)
}

func validateAllowedHost(pattern string) error {
	p := strings.TrimSpace(pattern)
	if p == "" || p != pattern {
		return errors.New("must be non-empty without surrounding whitespace")
	}
	if strings.ContainsAny(p, " \t\r\n/@?#") {
		return errors.New("must be a hostname, *.domain wildcard, or IP address")
	}
	if strings.HasPrefix(p, "*.") {
		rest := strings.TrimSuffix(p[2:], ".")
		if rest == "" || strings.Contains(rest, "*") || strings.HasPrefix(rest, ".") || strings.Contains(rest, ":") {
			return errors.New("invalid wildcard pattern, want *.example.com")
		}
		if _, err := netip.ParseAddr(rest); err == nil {
			return errors.New("wildcard cannot match an IP address")
		}
		return nil
	}
	if strings.Contains(p, "*") {
		return errors.New("wildcards are only allowed as a leading *. prefix")
	}
	if _, err := netip.ParseAddr(strings.Trim(p, "[]")); err == nil {
		return nil
	}
	if strings.Contains(p, ":") {
		return errors.New("must not include a port")
	}
	return nil
}
