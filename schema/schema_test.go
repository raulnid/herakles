// Package schema holds the JSON Schema of the config file; this test keeps it
// in sync with the examples.
package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

func compile(t *testing.T) *jsonschema.Schema {
	t.Helper()
	s, err := jsonschema.NewCompiler().Compile("herakles.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stringKeys turns map[any]any, which YAML yields for keys such as 404, into
// JSON objects, as editors do before validating.
func stringKeys(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			v[k] = stringKeys(e)
		}
	case map[any]any:
		m := make(map[string]any, len(v))
		for k, e := range v {
			m[fmt.Sprint(k)] = stringKeys(e)
		}
		return m
	case []any:
		for i, e := range v {
			v[i] = stringKeys(e)
		}
	}
	return v
}

func validate(s *jsonschema.Schema, src []byte) error {
	var doc any
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return err
	}
	j, err := json.Marshal(stringKeys(doc))
	if err != nil {
		return err
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(j))
	if err != nil {
		return err
	}
	return s.Validate(inst)
}

func TestExamplesMatchSchema(t *testing.T) {
	s := compile(t)
	files, _ := filepath.Glob("../examples/*.yaml")
	files = append(files, "../internal/config/testdata/valid.yaml", "../examples/kubernetes/herakles.yaml")
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := validate(s, src); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestSchemaRejects(t *testing.T) {
	s := compile(t)
	base := "targets: [{name: dev}]\nlabors: [{name: l, steps: [STEP]}]\n"
	cases := map[string]string{
		"unknown top field":  "bogus: 1\n" + strings.Replace(base, "STEP", "{name: s, http: {url: x}}", 1),
		"no module":          strings.Replace(base, "STEP", "{name: s}", 1),
		"unknown module":     strings.Replace(base, "STEP", "{name: s, grpc: {}}", 1),
		"two body kinds":     strings.Replace(base, "STEP", "{name: s, http: {url: x, body: {json: {}, text: x}}}", 1),
		"capture two ways":   strings.Replace(base, "STEP", "{name: s, http: {url: x, capture: {a: {jsonpath: $.a, header: X}}}}", 1),
		"bad status":         strings.Replace(base, "STEP", "{name: s, http: {url: x, assert: {status: [99]}}}", 1),
		"bad size":           strings.Replace(base, "STEP", "{name: s, http: {url: x, body: {payload: {kind: zip, size: 5 megs}}}}", 1),
		"var two sources":    "vars: {k: {value: 1, env: K}}\n" + strings.Replace(base, "STEP", "{name: s, http: {url: x}}", 1),
		"bad duration":       "interval: soon\n" + strings.Replace(base, "STEP", "{name: s, http: {url: x}}", 1),
		"tcp without addr":   strings.Replace(base, "STEP", "{name: s, tcp: {tls: true}}", 1),
		"tcp sni no tls":     strings.Replace(base, "STEP", "{name: s, tcp: {addr: \"h:1\", server_name: h}}", 1),
		"http and tcp":       strings.Replace(base, "STEP", "{name: s, http: {url: x}, tcp: {addr: \"h:1\"}}", 1),
		"cert without key":   strings.Replace(strings.Replace(base, "STEP", "{name: s, http: {url: x}}", 1), "{name: dev}", "{name: dev, tls: {cert_file: c.pem}}", 1),
		"on_status bad code": strings.Replace(base, "STEP", "{name: s, http: {url: x, assert: {on_status: {abc: {jsonpath: {$.a: 1}}}}}}", 1),
		"on_status size":     strings.Replace(base, "STEP", "{name: s, http: {url: x, assert: {on_status: {404: {size: 1}}}}}", 1),
		"foreach bad name":   strings.Replace(base, "STEP", "{name: s, foreach: \"a b\", http: {url: x}}", 1),
		"all without path":   strings.Replace(base, "STEP", "{name: s, http: {url: x, capture: {a: {header: X, all: true}}}}", 1),
		"key without cert":   strings.Replace(strings.Replace(base, "STEP", "{name: s, http: {url: x}}", 1), "{name: dev}", "{name: dev, tls: {key_file: k.pem}}", 1),
		"bad tls min_ver":    strings.Replace(strings.Replace(base, "STEP", "{name: s, http: {url: x}}", 1), "{name: dev}", `{name: dev, tls: {min_version: "1.1"}}`, 1),
		"empty hdr assert":   strings.Replace(base, "STEP", "{name: s, http: {url: x, assert: {headers: {X: {}}}}}", 1),
		"bad hdr assert key": strings.Replace(base, "STEP", "{name: s, http: {url: x, assert: {headers: {X: {bogus: 1}}}}}", 1),
		"retry zero":         strings.Replace(base, "STEP", "{name: s, retry: {attempts: 0}, http: {url: x}}", 1),
		"retry no attempts":  strings.Replace(base, "STEP", "{name: s, retry: {delay: 1s}, http: {url: x}}", 1),
		"dns no name":        strings.Replace(base, "STEP", "{name: s, dns: {type: A}}", 1),
		"dns bad type":       strings.Replace(base, "STEP", "{name: s, dns: {name: a.example, type: PTR}}", 1),
		"empty contains":     strings.Replace(base, "STEP", "{name: s, http: {assert: {contains: \"\"}}}", 1),
		"dns empty equals":   strings.Replace(base, "STEP", "{name: s, dns: {name: a.example, assert: {equals: \"\"}}}", 1),
		"dns cap both":       strings.Replace(base, "STEP", "{name: s, dns: {name: a.example, capture: {x: {first: true, all: true}}}}", 1),
	}
	for name, src := range cases {
		if err := validate(s, []byte(src)); err == nil {
			t.Errorf("%s: schema accepted invalid config", name)
		}
	}
	if err := validate(s, []byte(strings.Replace(base, "STEP", `{name: s, dns: {name: api.example.com, type: A, server: "10.96.0.10:53", capture: {ips: {all: true}}, assert: {min_records: 1, matches: "^10\\."}}}`, 1))); err != nil {
		t.Errorf("dns step rejected: %v", err)
	}
	if err := validate(s, []byte(strings.Replace(base, "STEP", `{name: s, timeout: 30s, retry: {attempts: 3, delay: 500ms, max_delay: 2s}, http: {url: x, assert: {status: ["{{ .vars.code }}"], size: "{{ .vars.up.size }}"}}}`, 1))); err != nil {
		t.Errorf("templated/retry fields rejected: %v", err)
	}
	if err := validate(s, []byte(strings.Replace(base, "STEP", "{name: s, http: {url: x, follow_redirects: false, assert: {status: [200, 301, 404], headers: {X-CTO: nosniff, Location: {matches: \"^https://\"}, X-Powered-By: {absent: true}}, contains: ok, matches: \"^ok\", on_status: {404: {jsonpath: {$.m: x}, headers: {X-Err: {present: true}}, contains: nope}}}}}", 1))); err != nil {
		t.Errorf("http assertions rejected: %v", err)
	}
	if err := validate(s, []byte(strings.Replace(base, "STEP", "{name: s, foreach: ids, http: {url: \"{{ .item }}\", capture: {ids: {jsonpath: $.a, all: true}}}}", 1))); err != nil {
		t.Errorf("foreach rejected: %v", err)
	}
	mtls := strings.Replace(strings.Replace(base, "STEP", "{name: s, http: {url: x}}", 1), "{name: dev}", `{name: dev, allowed_hosts: [api.example.com, "*.s3.example.com"], tls: {ca_file: ca.pem, min_version: "1.3", cert_file: c.pem, key_file: k.pem}}`, 1)
	if err := validate(s, []byte(mtls)); err != nil {
		t.Errorf("mTLS target rejected: %v", err)
	}
}
