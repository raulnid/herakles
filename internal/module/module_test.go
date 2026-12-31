package module

import (
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestDecode(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(`{url: "http://h/a?b=c#d: e", timeout: 2s, n: 3}`), &doc); err != nil {
		t.Fatal(err)
	}
	var c struct {
		URL     string        `yaml:"url"`
		Timeout time.Duration `yaml:"timeout"`
		N       int           `yaml:"n"`
	}
	if err := Decode(doc.Content[0], &c); err != nil {
		t.Fatal(err)
	}
	if c.URL != "http://h/a?b=c#d: e" || c.Timeout != 2*time.Second || c.N != 3 {
		t.Errorf("decoded %+v", c)
	}

	var strict struct {
		URL string `yaml:"url"`
	}
	if err := Decode(doc.Content[0], &strict); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("unknown fields must be rejected, err = %v", err)
	}
}

func TestRegisterDuplicatePanics(t *testing.T) {
	defer delete(registry, "dup-test")
	Register("dup-test", nil)
	defer func() {
		if recover() == nil {
			t.Error("expected panic")
		}
	}()
	Register("dup-test", nil)
}

func TestTransferRate(t *testing.T) {
	if r := (Transfer{Bytes: 10 << 20, Duration: 2 * time.Second}).BytesPerSecond(); r != 5<<20 {
		t.Errorf("rate = %v", r)
	}
	if r := (Transfer{Bytes: 1}).BytesPerSecond(); r != 0 {
		t.Errorf("zero duration rate = %v", r)
	}
}

func TestCheckHost(t *testing.T) {
	if err := (&Env{}).CheckHost("anything.example"); err != nil {
		t.Errorf("empty allowlist must allow all hosts: %v", err)
	}
	env := &Env{AllowedHosts: []string{"api.example.com", "*.storage.example.com", "127.0.0.1", "::1"}}
	for _, ok := range []string{"api.example.com", "API.EXAMPLE.COM.", "eu.storage.example.com", "a.b.storage.example.com", "127.0.0.1", "::ffff:127.0.0.1", "::1"} {
		if err := env.CheckHost(ok); err != nil {
			t.Errorf("CheckHost(%q) failed unexpectedly: %v", ok, err)
		}
	}
	for _, bad := range []string{"storage.example.com", "evilstorage.example.com", "other.example.com", "169.254.169.254"} {
		if err := env.CheckHost(bad); err == nil {
			t.Errorf("CheckHost(%q) succeeded, want rejection", bad)
		}
	}
}

func TestCheckHostRejectsOtherSpellings(t *testing.T) {
	env := &Env{AllowedHosts: []string{"api.example.com", "*.cdn.example.com", "192.0.2.1"}}
	for _, bad := range []string{
		"", ".", "example.com", "xapi.example.com", "api.example.com.evil.test", "api.example.com\x00.evil.test", "cdn.example.com", ".cdn.example.com",
		"192.0.2.10", "3221225985", "0xc0000201", "0300.0.2.1", "192.0.2.1%eth0", "64:ff9b::192.0.2.1", "api\u3002example.com",
	} {
		if err := env.CheckHost(bad); err == nil {
			t.Errorf("CheckHost(%q) succeeded, want rejection", bad)
		}
	}
}
