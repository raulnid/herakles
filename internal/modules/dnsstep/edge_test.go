package dnsstep

import (
	"context"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/raulnid/herakles/internal/module"
)

func decode(t *testing.T, src string) *Config {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	c := &Config{}
	if err := module.Decode(doc.Content[0], c); err != nil {
		t.Fatal(err)
	}
	return c
}

func run(c *Config) module.Result { return Module{}.Run(context.Background(), c, &module.Env{}) }

// The resolver hands back the name itself when there is no CNAME record.
func TestHostWithoutACNAME(t *testing.T) {
	srv := fakeDNS(t)
	for _, name := range []string{"api.example.test", "API.example.test", "api.example.test."} {
		c := &Config{Name: name, Type: "CNAME", Server: srv, Capture: map[string]Capture{"v": {First: true}}}
		if res := run(c); res.Err == nil || !strings.Contains(res.Err.Error(), "returned 0 records") {
			t.Errorf("%s: captured %v, err = %v, want no records", name, res.Captured, res.Err)
		}
	}
	res := run(decode(t, "{name: api.example.test, type: cname, server: '"+srv+"', capture: {v: {all: true}}, assert: {min_records: 0}}"))
	if res.Err != nil || !reflect.DeepEqual(res.Captured["v"].Raw, []any{}) {
		t.Errorf("min_records 0: %v, %v", res.Captured, res.Err)
	}
}

// With a server, the step says that server answered. /etc/hosts and IP
// literals are answered on this machine, even with the server down.
func TestCustomServerMustBeAsked(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := pc.LocalAddr().String()
	pc.Close()
	for _, name := range []string{"localhost", "127.0.0.1"} {
		if res := run(&Config{Name: name, Server: down}); res.Err == nil || !strings.Contains(res.Err.Error(), down) {
			t.Errorf("%s: err = %v, want a failure that names the server", name, res.Err)
		}
	}
	if res := run(&Config{Name: "localhost"}); res.Err != nil {
		t.Errorf("without a server the system resolver decides: %v", res.Err)
	}
}

// An expected record that renders empty used to skip the check.
func TestEmptyExpectedRecordFails(t *testing.T) {
	srv := fakeDNS(t)
	if err := yaml.Unmarshal([]byte("{name: api.example.test, assert: {equals: ''}}"), &Config{}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Errorf("err = %v", err)
	}
	c := decode(t, "{name: api.example.test, server: '"+srv+"', assert: {equals: 10.0.0.1, contains: '10.', matches: '^10', min_records: 2}}")
	if res := run(c); res.Err != nil {
		t.Errorf("every check met: %v", res.Err)
	}
}

func TestStrictFields(t *testing.T) {
	for src, want := range map[string]string{
		"{name: x, assert: {equal: a}}":                "equal not found",
		"{name: x, assert: {equals: a, equals: b}}":    "already defined",
		"{name: x, capture: {a: {frist: true}}}":       "frist not found",
		"{name: x, assert: {min_records: many}}":       "cannot unmarshal",
		"{name: x, assert: {min_records: '{{ .x }}'}}": "cannot unmarshal", // only the static decoder lets it through
	} {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
			t.Fatal(err)
		}
		if err := module.Decode(doc.Content[0], &Config{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", src, err, want)
		}
	}
	var doc yaml.Node
	_ = yaml.Unmarshal([]byte("{name: x, assert: {min_records: '{{ .x }}', equals: '{{ .y }}'}}"), &doc)
	c := &Config{}
	if err := module.DecodeStatic(doc.Content[0], c); err != nil || (Module{}).Validate(c) != nil {
		t.Errorf("templated fields: %v, %v", err, Module{}.Validate(c))
	}
}

// min_records 0 allows an empty answer, not a server that gives none.
func TestSilentServerFails(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	res := Module{}.Run(ctx, &Config{Name: "api.example.test", Server: pc.LocalAddr().String(), Assert: Assert{MinRecords: new(int)}}, &module.Env{})
	if res.Err == nil {
		t.Error("a server that never answers must fail the step")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %s, the context ended after 50ms", took)
	}
}

func TestEmptyAnswer(t *testing.T) {
	srv := fakeDNS(t)
	// The name exists, but has no record of this type.
	if res := run(&Config{Name: "alias.example.test", Type: "TXT", Server: srv}); res.Err == nil {
		t.Error("no TXT record: expected a failure")
	}
	if res := run(&Config{Name: "alias.example.test", Type: "TXT", Server: srv, Assert: Assert{MinRecords: new(int)}}); res.Err != nil {
		t.Errorf("min_records 0: %v", res.Err)
	}
	if res := run(&Config{Name: "nx.example.test", Server: srv, Capture: map[string]Capture{"ip": {First: true}}, Assert: Assert{MinRecords: new(int)}}); res.Err == nil {
		t.Error("there is no first record to capture")
	}
	if res := run(&Config{Name: "nx.example.test", Server: srv, Assert: Assert{MinRecords: new(int), Equals: "10.0.0.1"}}); res.Err == nil {
		t.Error("no record equals 10.0.0.1")
	}
}
