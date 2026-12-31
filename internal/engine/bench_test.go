package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/module"
	"github.com/raulnid/herakles/internal/modules/httpstep"
	"github.com/raulnid/herakles/internal/modules/tcpstep"
	"github.com/raulnid/herakles/internal/testpki"
	"github.com/raulnid/herakles/internal/vars"
)

// canned modules decode the real http and tcp configs but answer without a
// network, so a cycle costs only what the engine itself does.
type (
	cannedHTTP struct{ httpstep.Module }
	cannedTCP  struct{ tcpstep.Module }
)

func init() {
	module.Register("canned-http", cannedHTTP{})
	module.Register("canned-tcp", cannedTCP{})
}

func (cannedHTTP) Run(_ context.Context, cfg any, _ *module.Env) module.Result {
	c := cfg.(*httpstep.Config)
	res := module.Result{Captured: map[string]vars.Value{}}
	for name, cp := range c.Capture {
		v := vars.Value{Raw: "0123456789abcdef0123456789abcdef", Secret: cp.Secret}
		if cp.All {
			v.Raw = []any{}
		}
		res.Captured[name] = v
	}
	if c.Body != nil {
		for _, p := range c.Body.Multipart {
			if p.Payload != nil {
				res.Captured[p.Payload.As] = vars.Value{Raw: map[string]any{"sha256": "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9", "size": int64(5 << 20)}}
			}
		}
	}
	return res
}

func (cannedTCP) Run(context.Context, any, *module.Env) module.Result { return module.Result{} }

// BenchmarkCycle runs the example journey: dev runs every step, prod is a
// safe target that skips the mutating ones.
func BenchmarkCycle(b *testing.B) {
	cfg, err := config.Load("../../examples/herakles.yaml")
	if err != nil {
		b.Fatal(err)
	}
	cfg.Vars["api_key"] = config.Var{File: "../../examples/demo-api-key"}
	for li := range cfg.Labors {
		l := &cfg.Labors[li]
		for _, steps := range [][]config.Step{l.Steps, l.Finally} {
			for si := range steps {
				steps[si].Module = "canned-" + steps[si].Module
			}
		}
	}
	e := New(cfg, nil)
	for _, t := range cfg.Targets {
		b.Run(t.Name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if !e.cycle(context.Background(), t) {
					b.Fatal("cycle failed")
				}
			}
		})
	}
}

// BenchmarkNewClient builds the HTTP client of one cycle of an mTLS target
// whose files did not change.
func BenchmarkNewClient(b *testing.B) {
	ca := testpki.NewCA(b)
	pair := ca.Issue(b, 1, time.Now().Add(time.Hour))
	dir := b.TempDir()
	c := config.TLS{CAFile: filepath.Join(dir, "ca.pem"), CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key")}
	for name, data := range map[string][]byte{c.CAFile: ca.PEM, c.CertFile: pair.CertPEM, c.KeyFile: pair.KeyPEM} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	for name, tc := range map[string]config.TLS{"plain": {}, "mtls": c} {
		b.Run(name, func(b *testing.B) {
			cache := newTLSCache()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := newClientWithCache(tc, cache); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
