package dnsstep

import (
	"context"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/raulnid/herakles/internal/module"
)

func TestDNSServerMustBeAllowed(t *testing.T) {
	srv := fakeDNS(t)
	c := &Config{Name: "api.example.test", Server: srv}
	res := Module{}.Run(context.Background(), c, &module.Env{AllowedHosts: []string{"api.example.test"}})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "allowed_hosts") {
		t.Errorf("sent a query to %s, which is not in allowed_hosts (err %v)", srv, res.Err)
	}
	res = Module{}.Run(context.Background(), c, &module.Env{AllowedHosts: []string{"api.example.test", "127.0.0.1"}})
	if res.Err != nil {
		t.Errorf("listed server: %v", res.Err)
	}
}

func TestSecretRecordsMaskedInErrors(t *testing.T) {
	srv := fakeDNS(t)
	for name, c := range map[string]*Config{
		"assert": {Assert: Assert{Contains: "nope"}},
		"count":  {Assert: Assert{Matches: "^nope"}},
	} {
		c.Name, c.Type, c.Server = "api.example.test", "TXT", srv
		c.Capture = map[string]Capture{"key": {First: true, Secret: true}}
		if res := (Module{}).Run(context.Background(), c, &module.Env{}); res.Err == nil || strings.Contains(res.Err.Error(), "_spf.example") {
			t.Errorf("%s: err = %v", name, res.Err)
		}
	}
}

func TestAssertionRenderedEmptyFails(t *testing.T) {
	for _, field := range []string{"equals", "contains", "matches"} {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(`{name: api.example.test, assert: {`+field+`: ""}}`), &doc); err != nil {
			t.Fatal(err)
		}
		if err := doc.Content[0].Decode(&Config{}); err == nil {
			t.Errorf("assert %s rendered to nothing: the check is silently off", field)
		}
	}
}
