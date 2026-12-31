package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// withSteps is a minimal config around the given steps, in flow style.
func withSteps(steps string) string {
	return "targets: [{name: dev}]\nlabors: [{name: l, steps: [" + steps + "]}]\n"
}

func mustParse(t *testing.T, src string) *Config {
	t.Helper()
	c, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, src)
	}
	return c
}

// A key written twice is a mistake everywhere else in the file. In a step it
// used to be resolved silently, last one wins.
func TestDuplicateKeysRejected(t *testing.T) {
	for name, src := range map[string]string{
		"step name":      withSteps("{name: a, name: b, http: {}}"),
		"step timeout":   withSteps("{name: a, timeout: 1s, timeout: 2s, http: {}}"),
		"step mutating":  withSteps("{name: a, mutating: true, mutating: false, http: {}}"),
		"step module":    withSteps("{name: a, http: {}, http: {}}"),
		"retry attempts": withSteps("{name: a, retry: {attempts: 1, attempts: 9}, http: {}}"),
		"var value":      withSteps("{name: a, http: {}}") + "vars: {x: {value: 1, value: 2}}\n",
		"target name":    "targets: [{name: dev, name: x}]\nlabors: [{name: l, steps: [{name: s, http: {}}]}]\n",
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "already defined") {
			t.Errorf("%s: err = %v, want a duplicate key error", name, err)
		}
	}
}

// Anchors, aliases and merge keys are plain YAML: they work in targets, so
// they must work in steps, retries and variables too.
func TestAnchorsAndMergeKeys(t *testing.T) {
	c := mustParse(t, `
vars:
  a: &v {value: x, secret: true}
  b: {<<: *v, value: y}
targets: [{name: dev}]
labors:
  - name: l
    steps:
      - &base {name: a, optional: true, timeout: 3s, retry: &r {attempts: 3, delay: 1s}, http: {url: "http://x", headers: &h {A: b}}}
      - {<<: *base, name: b, optional: false}
      - {name: c, retry: {<<: *r, attempts: 5}, http: {url: "http://y", headers: *h}}
`)
	if v := c.Vars["b"]; v.Value != "y" || !v.Secret {
		t.Errorf("merged var = %+v", v)
	}
	b := c.Labors[0].Steps[1]
	if b.Name != "b" || b.Optional || b.Timeout != 3*time.Second || b.Module != "http" || b.Retry == nil || b.Retry.Attempts != 3 {
		t.Errorf("merged step = %+v", b)
	}
	third := c.Labors[0].Steps[2]
	if third.Retry.Attempts != 5 || *third.Retry.Delay != time.Second {
		t.Errorf("merged retry = %+v", third.Retry)
	}
	var cfg struct {
		Headers map[string]string `yaml:"headers"`
	}
	if err := third.Config.Decode(&cfg); err != nil || cfg.Headers["A"] != "b" {
		t.Errorf("aliased headers = %v, %v", cfg.Headers, err)
	}
}

// The alias of an anchor inside its own value has no finite expansion.
func TestSelfReferencingAnchorRejected(t *testing.T) {
	for name, src := range map[string]string{
		"module config": withSteps("{name: a, http: &a {headers: *a}}"),
		"nested":        withSteps("{name: a, http: {body: &b {json: [1, *b]}}}"),
		"step":          withSteps("&s {name: a, http: {url: *s}}"),
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "contains itself") {
			t.Errorf("%s: err = %v, want a self reference error", name, err)
		}
	}
}

// Each level repeats the one below nine times, so a few lines could fill the memory.
func TestNestedAliasesAreLimited(t *testing.T) {
	nested := func(levels int) string {
		var b strings.Builder
		b.WriteString("a0: &a0 [x, x, x, x, x, x, x, x, x]")
		for i := 1; i <= levels; i++ {
			fmt.Fprintf(&b, ", a%d: &a%d [%s]", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*a%d, ", i-1), 9), ", "))
		}
		return b.String()
	}
	for where, format := range map[string]string{
		"step": "targets: [{name: t}]\nlabors: [{name: l, steps: [{name: s, http: {url: 'http://h', body: {json: {%s}}}}]}]\n",
		"var":  "vars: {v: {value: {%s}}}\ntargets: [{name: t}]\nlabors: [{name: l, steps: [{name: s, http: {url: 'http://h'}}]}]\n",
	} {
		if _, err := Parse([]byte(fmt.Sprintf(format, nested(4)))); err != nil {
			t.Errorf("%s: 4 levels: %v", where, err)
		}
		if _, err := Parse([]byte(fmt.Sprintf(format, nested(5)))); err == nil || !strings.Contains(err.Error(), "aliases expand to more than") {
			t.Errorf("%s: 5 levels: err = %v, want a limit", where, err)
		}
	}
}

// JSON has no date type and a variable is a literal: an unquoted date must
// stay the text the operator wrote, not become a time.Time.
func TestDatesStayText(t *testing.T) {
	c := mustParse(t, withSteps("{name: a, http: {body: {json: {day: 2024-01-31, at: 2024-01-31T10:00:00Z}}}}")+
		"vars: {day: {value: 2024-01-31}, days: {value: [2024-01-31, 2024-02-01]}}\n")
	if got := c.Vars["day"].Value; got != "2024-01-31" {
		t.Errorf("day = %#v, want the text", got)
	}
	if got := c.Vars["days"].Value; !reflect.DeepEqual(got, []any{"2024-01-31", "2024-02-01"}) {
		t.Errorf("days = %#v, want the texts", got)
	}
	var cfg struct {
		Body struct {
			JSON map[string]any `yaml:"json"`
		} `yaml:"body"`
	}
	if err := c.Labors[0].Steps[0].Config.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"day": "2024-01-31", "at": "2024-01-31T10:00:00Z"}); !reflect.DeepEqual(cfg.Body.JSON, want) {
		t.Errorf("json body = %#v, want %#v", cfg.Body.JSON, want)
	}
}

// Everything after the first document used to be dropped without a word.
func TestSecondDocumentRejected(t *testing.T) {
	ok := withSteps("{name: a, http: {}}")
	for name, src := range map[string]string{
		"more config":  ok + "---\ntargets: [{name: prod}]\n",
		"broken extra": ok + "---\n{\n",
	} {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("%s: accepted, the rest of the file would be ignored", name)
		}
	}
	for name, src := range map[string]string{
		"leading marker":  "---\n" + ok,
		"trailing marker": ok + "---\n",
		"end marker":      ok + "...\n",
		"comment after":   ok + "---\n# nothing here\n",
	} {
		if _, err := Parse([]byte(src)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestStrictFieldErrorsNameTheField(t *testing.T) {
	for name, tc := range map[string]struct{ src, want string }{
		"var":         {withSteps("{name: a, http: {}}") + "vars: {x: {value: 1, scret: true}}\n", "field scret not found"},
		"var scalar":  {withSteps("{name: a, http: {}}") + "vars: {x: 5}\n", "must be a mapping"},
		"retry":       {withSteps("{name: a, retry: {attempts: 2, dely: 1s}, http: {}}"), "field dely not found in retry"},
		"retry list":  {withSteps("{name: a, retry: [1], http: {}}"), "retry must be a mapping"},
		"step scalar": {withSteps("just-text"), "step must be a mapping"},
		"target tls":  {"targets: [{name: dev, tls: {ca: x}}]\nlabors: [{name: l, steps: [{name: s, http: {}}]}]\n", "field ca not found"},
		"labor":       {"targets: [{name: dev}]\nlabors: [{name: l, finals: [], steps: [{name: s, http: {}}]}]\n", "field finals not found"},
		"wrong type":  {withSteps("{name: a, optional: maybe, http: {}}"), "into bool"},
		"int timeout": {withSteps("{name: a, timeout: 30, http: {}}"), "into time.Duration"},
	} {
		if _, err := Parse([]byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestRetryAndTimeoutBounds(t *testing.T) {
	for retry, want := range map[string]string{
		"{attempts: 1}":                               "",
		"{attempts: 100}":                             "",
		"{attempts: -1}":                              "between 1 and 100",
		"{}":                                          "between 1 and 100",
		"{attempts: 2, delay: 0s}":                    "",
		"{attempts: 2, delay: -1ms}":                  "delay must be >= 0",
		"{attempts: 2, max_delay: -1s}":               "max_delay must be >= 0",
		"{attempts: 2, delay: 2s, max_delay: 2s}":     "",
		"{attempts: 2, max_delay: 999ms}":             "must be >= delay (1s)", // against the default delay
		"{attempts: 2, delay: 0s, max_delay: 1ms}":    "",
		"{attempts: 2, delay: 2s, max_delay: 1999ms}": "max_delay (1.999s) must be >= delay (2s)",
	} {
		_, err := Parse([]byte(withSteps("{name: a, retry: " + retry + ", http: {}}")))
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("retry %s: err = %v, want %q", retry, err, want)
		}
	}
	for _, key := range []string{"interval", "step_timeout", "transfer_timeout"} {
		for value, ok := range map[string]bool{"1ns": true, "1h30m": true, "0s": false, "-1s": false} {
			if _, err := Parse([]byte(withSteps("{name: a, http: {}}") + key + ": " + value + "\n")); (err == nil) != ok {
				t.Errorf("%s: %s: err = %v, want accepted = %v", key, value, err, ok)
			}
		}
	}
}

func TestAllowedHostPatterns(t *testing.T) {
	for host, ok := range map[string]bool{
		"localhost": true, "API.example.com": true, "bücher.example": true, "*.example.com": true, "*.example.com.": true,
		"10.0.0.1": true, "[::1]": true, "::ffff:10.0.0.1": true, "fe80::1%eth0": true,
		"*": false, "*.": false, "*..example.com": false, "**.example.com": false, "*.*.example.com": false, "api.*": false,
		"*.10.0.0.1": false, "*.::1": false, "10.0.0.0/8": false, "https://example.com": false, "user@example.com": false,
		"example.com:443": false, "[::1]:443": false, " example.com": false, "example.com ": false, "a b": false, "a\tb": false,
	} {
		src := "targets: [{name: dev, allowed_hosts: ['" + host + "']}]\nlabors: [{name: l, steps: [{name: s, http: {}}]}]\n"
		if _, err := Parse([]byte(src)); (err == nil) != ok {
			t.Errorf("allowed_hosts %q: err = %v, want accepted = %v", host, err, ok)
		}
	}
}

// Every mistake is reported at once, so one run of validate is enough.
func TestAllMistakesReportedTogether(t *testing.T) {
	_, err := Parse([]byte(`
step_timeout: 0s
vars: {1x: {value: 1}, both: {file: a, env: B}}
targets: [{}, {name: dev, tls: {key_file: k}}, {name: dev}]
labors:
  - steps: [{name: s, http: {}}]
  - {name: l, steps: [{http: {}}, {name: s, timeout: -1s, http: {}}, {name: s, http: {}}]}
`))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"step_timeout must be > 0", `var "1x": name must match`, `var "both": exactly one`,
		"targets[0]: name is required", `target "dev": tls cert_file and key_file`, `target "dev": duplicate`,
		"labors[0]: name is required", `labor "l": step 0: name is required`, "timeout must be >= 0", `step "s": duplicate`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
}

func TestVarValuesKeepTheirType(t *testing.T) {
	c := mustParse(t, withSteps("{name: a, http: {}}")+`
vars:
  empty: {value: ""}
  no: {value: false}
  zero: {value: 0}
  text: {value: "0123"}
  big: {value: 18446744073709551615}
  list: {value: []}
  map: {value: {a: {b: 1}}}
`)
	want := map[string]any{"empty": "", "no": false, "zero": 0, "text": "0123", "big": uint64(1<<64 - 1), "list": []any{},
		"map": map[string]any{"a": map[string]any{"b": 1}}}
	for name, w := range want {
		if got := c.Vars[name].Value; !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %#v, want %#v", name, got, w)
		}
	}
}

func TestLoadFileErrors(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	valid := []byte(withSteps("{name: a, http: {}}"))
	pad := func(size int) []byte {
		b := append([]byte{}, valid...)
		return append(b, bytes.Repeat([]byte("\n"), size-len(valid))...)
	}
	if _, err := Load(write("max.yaml", pad(maxConfigBytes))); err != nil {
		t.Errorf("a file of exactly the limit: %v", err)
	}
	if _, err := Load(write("over.yaml", pad(maxConfigBytes+1))); err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("one byte over the limit: err = %v", err)
	}
	if _, err := Load(write("empty.yaml", nil)); err == nil {
		t.Error("empty file accepted")
	}
	if _, err := Load(dir); err == nil {
		t.Error("a directory accepted as config")
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); !os.IsNotExist(err) {
		t.Errorf("missing file: err = %v", err)
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{base, withSteps("&a {name: a, retry: {attempts: 2}, http: {b: *a}}"), withSteps("{<<: {name: x}, http: 2024-01-01}"), "vars: {a: {value: [1, {b: c}]}}", "---\n---\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		c, err := Parse([]byte(src))
		if err != nil {
			return
		}
		// What validate promises the rest of the program.
		if len(c.Targets) == 0 || len(c.Labors) == 0 || c.Interval <= 0 || c.StepTimeout <= 0 || c.TransferTimeout <= 0 {
			t.Fatalf("accepted an unusable config: %+v", c)
		}
		for _, l := range c.Labors {
			for _, s := range append(append([]Step{}, l.Steps...), l.Finally...) {
				if s.Name == "" || s.Module == "" || s.Timeout < 0 {
					t.Fatalf("accepted an unusable step: %+v", s)
				}
			}
		}
	})
}
