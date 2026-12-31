// Package config defines the herakles YAML file and its structural validation.
package config

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	DefaultInterval        = 60 * time.Second
	DefaultStepTimeout     = 10 * time.Second
	DefaultTransferTimeout = 120 * time.Second
	DefaultListen          = ":9090"
	DefaultRetryDelay      = time.Second
	MaxRetryAttempts       = 100
)

// DefaultUserAgent identifies the traffic as synthetic; main sets the version.
var DefaultUserAgent = "herakles/dev (synthetic probe)"

type Config struct {
	Interval        time.Duration  `yaml:"interval"`
	StepTimeout     time.Duration  `yaml:"step_timeout"`
	TransferTimeout time.Duration  `yaml:"transfer_timeout"`
	Listen          string         `yaml:"listen"`
	UserAgent       string         `yaml:"user_agent"`
	Vars            map[string]Var `yaml:"vars"`
	Targets         []Target       `yaml:"targets"`
	Labors          []Labor        `yaml:"labors"`
}

// Var is a variable source. Exactly one of Value, File or Env must be set.
type Var struct {
	Value  any    `yaml:"value"`
	File   string `yaml:"file"`
	Env    string `yaml:"env"`
	Secret bool   `yaml:"secret"`
}

func (v *Var) UnmarshalYAML(n *yaml.Node) error {
	var value yaml.Node
	if err := DecodeFields(n, "var", map[string]any{"value": &value, "file": &v.File, "env": &v.Env, "secret": &v.Secret}); err != nil || value.Kind == 0 {
		return err
	}
	c, err := inline(&value)
	if err != nil {
		return err
	}
	return c.Decode(&v.Value)
}

type Target struct {
	Name         string         `yaml:"name"`
	Safe         bool           `yaml:"safe"`
	AllowedHosts []string       `yaml:"allowed_hosts"` // optional egress allowlist (hosts, *.domain, or IPs)
	Vars         map[string]Var `yaml:"vars"`
	TLS          TLS            `yaml:"tls"`
}

type TLS struct {
	CAFile             string `yaml:"ca_file"` // added to the system roots, re-read every cycle
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	MinVersion         string `yaml:"min_version"` // "1.2" (default) or "1.3"
	// Client certificate for mTLS, both or neither. Re-read every cycle, so
	// short-lived certs rotated on disk are picked up without a restart.
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

type Labor struct {
	Name      string `yaml:"name"`
	Finalizer bool   `yaml:"finalizer"`
	Steps     []Step `yaml:"steps"`
	Finally   []Step `yaml:"finally"`
}

// Retry configures step-level retries for eventual consistency or polling.
type Retry struct {
	Attempts int            `yaml:"attempts"`  // total attempts (1..100)
	Delay    *time.Duration `yaml:"delay"`     // wait between attempts; default 1s
	MaxDelay time.Duration  `yaml:"max_delay"` // optional cap for exponential backoff
}

func (r *Retry) UnmarshalYAML(n *yaml.Node) error {
	return DecodeFields(n, "retry", map[string]any{"attempts": &r.Attempts, "delay": &r.Delay, "max_delay": &r.MaxDelay})
}

// Step holds the core fields; the single remaining key names the module and
// its raw config, decoded by the module after template rendering.
type Step struct {
	Name        string
	Description string // what the step does, shown when it starts
	Optional    bool
	Mutating    bool
	Foreach     string        // a list variable: the step runs once per item, seen as .item
	Timeout     time.Duration // overrides global step_timeout / transfer_timeout when > 0
	Retry       *Retry        // optional retry policy for eventual consistency / polling
	Module      string
	Config      yaml.Node
}

func (s *Step) UnmarshalYAML(n *yaml.Node) error {
	m, err := mapping(n, "step")
	if err != nil {
		return err
	}
	core := map[string]any{
		"name": &s.Name, "description": &s.Description, "optional": &s.Optional, "mutating": &s.Mutating,
		"foreach": &s.Foreach, "timeout": &s.Timeout, "retry": &s.Retry,
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if core[k] != nil {
			continue
		}
		v := m[k]
		if s.Module != "" {
			return fmt.Errorf("line %d: step has more than one module key (%q and %q)", v.Line, s.Module, k)
		}
		cfg, err := inline(&v)
		if err != nil {
			return err
		}
		s.Module, s.Config = k, *cfg
		delete(m, k)
	}
	if err := decodeFields(m, "step", core); err != nil {
		return err
	}
	if s.Module == "" {
		return fmt.Errorf("line %d: step %q has no module key", n.Line, s.Name)
	}
	return nil
}
