package schema

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/engine"
	_ "github.com/raulnid/herakles/internal/modules/dnsstep"
	_ "github.com/raulnid/herakles/internal/modules/httpstep"
	_ "github.com/raulnid/herakles/internal/modules/tcpstep"
)

func load(src string) error {
	cfg, err := config.Parse([]byte(src))
	if err != nil {
		return err
	}
	return engine.Validate(cfg)
}

// The editor and herakles must agree: what the schema accepts loads, and what
// it rejects does not. Left out are rules a schema cannot express, and the
// payload kind: a build with its own kinds uses the same schema.
func TestSchemaAgreesWithTheLoader(t *testing.T) {
	s := compile(t)
	step := func(step string) string {
		return "vars: {v: {value: 1}, ids: {value: [1]}}\ntargets: [{name: dev}]\nlabors: [{name: l, steps: [" + step + "]}]\n"
	}
	http := func(fields string) string { return step(`{name: s, http: {url: "http://h", ` + fields + `}}`) }
	top := func(field string) string { return field + "\n" + step(`{name: s, http: {url: "http://h"}}`) }
	target := func(target string) string {
		return "targets: [" + target + "]\nlabors: [{name: l, steps: [{name: s, http: {url: \"http://h\"}}]}]\n"
	}
	labor := func(labor string) string { return "targets: [{name: dev}]\nlabors: [" + labor + "]\n" }
	const h = `http: {url: "http://h"}`

	for name, tc := range map[string]struct {
		src string
		ok  bool
	}{
		"minimal":              {top(""), true},
		"every top field":      {top("interval: 1m30s\nstep_timeout: 500ms\ntransfer_timeout: 1.5h\nlisten: \":0\"\nuser_agent: x"), true},
		"interval 0":           {top("interval: 0s"), false},
		"step_timeout 0":       {top("step_timeout: 0s"), false},
		"transfer_timeout 0":   {top("transfer_timeout: 0m0s"), false},
		"interval of 0.5s":     {top("interval: 0.5s"), true},
		"negative interval":    {top("interval: -1s"), false},
		"interval as a number": {top("interval: 30"), false},
		"no targets":           {"targets: []\nlabors: [{name: l, steps: [{name: s, " + h + "}]}]", false},
		"no labors":            {"targets: [{name: dev}]\nlabors: []", false},

		"var with value null":  {target("{name: dev, vars: {a: {value: null}}}"), false},
		"var with value false": {target("{name: dev, vars: {a: {value: false}}}"), true},
		"var with value empty": {target("{name: dev, vars: {a: {value: ''}}}"), true},
		"var with empty file":  {target("{name: dev, vars: {a: {file: ''}}}"), false},
		"var with empty env":   {target("{name: dev, vars: {a: {env: ''}}}"), false},
		"var with two sources": {target("{name: dev, vars: {a: {env: A, file: b}}}"), false},
		"var without a source": {target("{name: dev, vars: {a: {secret: true}}}"), false},
		"var with a bad name":  {target("{name: dev, vars: {a-b: {value: 1}}}"), false},
		"var with a bad field": {target("{name: dev, vars: {a: {value: 1, sekret: true}}}"), false},

		"target without a name": {target("{safe: true}"), false},
		"target, empty name":    {target("{name: ''}"), false},
		"empty allowed host":    {target("{name: dev, allowed_hosts: ['']}"), false},
		"allowed hosts":         {target("{name: dev, allowed_hosts: [h, '*.example.com', 10.0.0.1, '::1']}"), true},
		"allowed host and port": {target("{name: dev, allowed_hosts: ['h:80']}"), false},
		"allowed url":           {target("{name: dev, allowed_hosts: ['http://h/x']}"), false},
		"allowed inner star":    {target("{name: dev, allowed_hosts: ['a.*.com']}"), false},
		"tls min_version 1.1":   {target("{name: dev, tls: {min_version: '1.1'}}"), false},
		"tls cert only":         {target("{name: dev, tls: {cert_file: c}}"), false},

		"labor without a name":  {labor("{steps: [{name: s, " + h + "}]}"), false},
		"labor, empty name":     {labor("{name: '', steps: [{name: s, " + h + "}]}"), false},
		"labor without steps":   {labor("{name: l, steps: []}"), false},
		"labor, empty finally":  {labor("{name: l, steps: [{name: s, " + h + "}], finally: []}"), true},
		"step, empty name":      {step("{name: '', " + h + "}"), false},
		"step without a name":   {step("{" + h + "}"), false},
		"step without a module": {step("{name: s}"), false},
		"step, two modules":     {step("{name: s, " + h + ", tcp: {addr: 'h:1'}}"), false},
		"step, unknown module":  {step("{name: s, grpc: {}}"), false},
		"foreach":               {step("{name: s, foreach: ids, " + h + "}"), true},
		"foreach, bad name":     {step("{name: s, foreach: a.b, " + h + "}"), false},
		"timeout":               {step("{name: s, timeout: 5s, " + h + "}"), true},
		"negative timeout":      {step("{name: s, timeout: -5s, " + h + "}"), false},
		"retry":                 {step("{name: s, retry: {attempts: 100, delay: 0s}, " + h + "}"), true},
		"retry 0":               {step("{name: s, retry: {attempts: 0}, " + h + "}"), false},
		"retry 101":             {step("{name: s, retry: {attempts: 101}, " + h + "}"), false},
		"retry without number":  {step("{name: s, retry: {}, " + h + "}"), false},

		"http without url":         {step("{name: s, http: {method: GET}}"), false},
		"http, empty url":          {step("{name: s, http: {url: ''}}"), false},
		"http, templated":          {step(`{name: s, http: {url: "{{ .vars.v }}", follow_redirects: "{{ .vars.v }}", assert: {size: "{{ .vars.v }}", status: ["{{ .vars.v }}"]}}}`), true},
		"json body null":           {http("body: {json: [1, {a: null}]}"), true},
		"two bodies":               {http("body: {json: 1, text: a}"), false},
		"multipart":                {http("body: {multipart: {a: b, c: {value: d, filename: e, content_type: f}, g: {payload: {kind: zip, size: 1KiB, as: up}}}}"), true},
		"part, value and payload":  {http("body: {multipart: {a: {value: b, payload: {kind: zip, size: 1}}}}"), false},
		"part, unknown field":      {http("body: {multipart: {a: {file: b}}}"), false},
		"payload":                  {http("body: {payload: {kind: png, size: '5 MB'}}"), true},
		"payload, size 0":          {http("body: {payload: {kind: png, size: 0}}"), false},
		"payload, size '0'":        {http("body: {payload: {kind: png, size: '0'}}"), false},
		"payload, size 0KB":        {http("body: {payload: {kind: png, size: 0KB}}"), false},
		"payload over 4GiB":        {http("body: {payload: {kind: png, size: 4294967297}}"), false},
		"payload of 4GiB":          {http("body: {payload: {kind: png, size: 4294967296}}"), true},
		"payload without size":     {http("body: {payload: {kind: png}}"), false},
		"payload without kind":     {http("body: {payload: {size: 1}}"), false},
		"payload, bad unit":        {http("body: {payload: {kind: png, size: 5TB}}"), false},
		"payload, bad as":          {http("body: {payload: {kind: png, size: 1, as: a-b}}"), false},
		"captures":                 {http("capture: {a: {jsonpath: $.a, all: true, secret: true}, b: {header: X}, c: {status: true}}"), true},
		"capture, bad name":        {http("capture: {a-b: {status: true}}"), false},
		"capture nothing":          {http("capture: {a: {secret: true}}"), false},
		"capture, empty jsonpath":  {http("capture: {a: {jsonpath: ''}}"), false},
		"capture, empty header":    {http("capture: {a: {header: ''}}"), false},
		"capture, status false":    {http("capture: {a: {status: false}}"), false},
		"capture, all of status":   {http("capture: {a: {status: true, all: true}}"), false},
		"status 100 and 599":       {http("assert: {status: [100, 599]}"), true},
		"status 600":               {http("assert: {status: [600]}"), false},
		"status as a number":       {http("assert: {status: 200}"), false},
		"header checks":            {http("assert: {headers: {A: b, C: {equals: ''}, D: {present: true}, E: {absent: true}, F: {contains: x, matches: y}}}"), true},
		"header check, empty":      {http("assert: {headers: {A: {}}}"), false},
		"header, empty contains":   {http("assert: {headers: {A: {contains: ''}}}"), false},
		"header, empty matches":    {http("assert: {headers: {A: {matches: ''}}}"), false},
		"header, absent and equal": {http("assert: {headers: {A: {absent: true, equals: b}}}"), false},
		"header, present false":    {http("assert: {headers: {A: {present: false}}}"), false},
		"sha256":                   {http("assert: {sha256: " + strings.Repeat("aB", 32) + "}"), true},
		"sha256, short":            {http("assert: {sha256: " + strings.Repeat("a", 63) + "}"), false},
		"sha256, empty":            {http("assert: {sha256: ''}"), false},
		"size 0":                   {http("assert: {size: 0}"), true},
		"size -1":                  {http("assert: {size: -1}"), false},
		"on_status":                {http("assert: {status: [404], on_status: {404: {jsonpath: {$.a: 1}, contains: b}}}"), true},
		"on_status, size":          {http("assert: {status: [404], on_status: {404: {size: 1}}}"), false},
		"on_status, bad code":      {http("assert: {on_status: {99: {contains: a}}}"), false},

		"tcp":               {step("{name: s, tcp: {addr: 'h:1', tls: true, server_name: x}}"), true},
		"tcp without addr":  {step("{name: s, tcp: {tls: true}}"), false},
		"tcp, empty addr":   {step("{name: s, tcp: {addr: ''}}"), false},
		"tcp, name, no tls": {step("{name: s, tcp: {addr: 'h:1', server_name: x}}"), false},
		"dns":               {step("{name: s, dns: {name: h, type: aaaa, server: 'h:53', capture: {a: {first: true}, b: {all: true, secret: true}}, assert: {min_records: 0, contains: a}}}"), true},
		"dns without name":  {step("{name: s, dns: {type: A}}"), false},
		"dns, empty name":   {step("{name: s, dns: {name: ''}}"), false},
		"dns, unknown type": {step("{name: s, dns: {name: h, type: PTR}}"), false},
		"dns, min_records":  {step("{name: s, dns: {name: h, assert: {min_records: -1}}}"), false},
		"dns, capture both": {step("{name: s, dns: {name: h, capture: {a: {first: true, all: true}}}}"), false},
		"dns, capture none": {step("{name: s, dns: {name: h, capture: {a: {}}}}"), false},
	} {
		t.Run(name, func(t *testing.T) {
			serr, lerr := validate(s, []byte(tc.src)), load(tc.src)
			if (lerr == nil) != tc.ok {
				t.Errorf("loader: %v, want ok = %v", lerr, tc.ok)
			}
			if (serr == nil) != tc.ok {
				t.Errorf("schema: %v, want ok = %v", serr, tc.ok)
			}
		})
	}
}

// Every YAML block of the docs is a config, a part of one, or a mistake.
func TestDocumentedConfigsAreValid(t *testing.T) {
	s := compile(t)
	block := regexp.MustCompile("(?ms)^```yaml\n(.*?)^```")
	src, err := os.ReadFile("../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	// What the snippets leave open.
	fill := strings.NewReplacer("http: {...}", `http: {url: "http://h"}`, "steps: [...]", `steps: [{name: only, http: {url: "http://h"}}]`)
	const vars = "vars: {base_url: {value: \"http://h\"}, token: {value: t}, upload: {value: {sha256: x, size: 1}}, ips: {value: []}, item: {value: 1}}\n"
	n := 0
	for _, m := range block.FindAllStringSubmatch(string(src), -1) {
		b := fill.Replace(m[1])
		switch first, _, _ := strings.Cut(b, "\n"); {
		case strings.HasPrefix(strings.TrimSpace(first), "- name:"): // steps
			b = "targets: [{name: dev}]\nlabors:\n  - name: l\n    steps:\n" + indent(b, 6-(len(first)-len(strings.TrimLeft(first, " "))))
		case first == "http:":
			// The reference block shows the alternatives next to each other.
			b = strings.NewReplacer("    text: \"plain text\"\n", "", "    payload: {kind: zip, size: 5MiB, as: upload}     # generated file as the raw body\n", "", `    json: {name: "synthetic-{{ .cycle.id }}"}`+"\n", "").Replace(b)
			b = "targets: [{name: dev}]\nlabors:\n  - name: l\n    steps:\n      - name: s\n" + indent(b, 8)
		case strings.HasPrefix(first, "#"):
			continue // the editor hint
		case strings.Contains(b, "targets:"):
			b += "labors: [{name: l, steps: [{name: s, http: {url: \"http://h\"}}]}]\n"
		default:
			b = "targets: [{name: dev}]\n" + b
		}
		if !strings.HasPrefix(b, "vars:") {
			b = vars + b
		}
		n++
		if err := validate(s, []byte(b)); err != nil {
			t.Errorf("schema: %v\n%s", err, b)
		}
		if err := load(b); err != nil {
			t.Errorf("loader: %v\n%s", err, b)
		}
	}
	if n < 5 {
		t.Errorf("only %d snippets found, did the docs move?", n)
	}
}

func indent(s string, n int) string {
	return strings.ReplaceAll(strings.Repeat(" ", n)+strings.TrimSuffix(s, "\n"), "\n", "\n"+strings.Repeat(" ", n)) + "\n"
}
