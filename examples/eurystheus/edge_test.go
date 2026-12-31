package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/config"
	"github.com/raulnid/herakles/internal/engine"
)

// call sends one request straight to the handler.
func call(s *server, method, path, token, ctype string, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func login(t *testing.T, s *server) string {
	t.Helper()
	w := call(s, "POST", "/auth/token", "", "", strings.NewReader(`{"api_key":"k"}`))
	var out struct{ Token string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || out.Token == "" {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	return out.Token
}

func upload(s *server, token, name string, data []byte) *httptest.ResponseRecorder {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	_ = mw.WriteField("name", name)
	if data != nil {
		f, _ := mw.CreateFormFile("file", "f.bin")
		_, _ = f.Write(data)
	}
	_ = mw.Close()
	return call(s, "POST", "/projects", token, mw.FormDataContentType(), &b)
}

func TestLoginRejects(t *testing.T) {
	s := newServer("k")
	for _, body := range []string{"", "{", `{"api_key":"K"}`, `{"api_key":""}`, `{"api_key":1}`, `null`, `{"api_key":"` + strings.Repeat("k", 2000) + `"}`} {
		if w := call(s, "POST", "/auth/token", "", "", strings.NewReader(body)); w.Code != http.StatusUnauthorized {
			t.Errorf("body %.30q: %d", body, w.Code)
		}
	}
	for _, auth := range []string{"", "wrong"} {
		for _, path := range []string{"/auth/me", "/projects", "/projects/x", "/projects/x/file"} {
			if w := call(s, "GET", path, auth, "", nil); w.Code != http.StatusUnauthorized {
				t.Errorf("GET %s with token %q: %d", path, auth, w.Code)
			}
		}
	}
	if w := call(s, "GET", "/health", "", "", nil); w.Code != 200 || w.Body.String() != "ok\n" {
		t.Errorf("/health: %d %q", w.Code, w.Body)
	}
}

func TestSessionsExpireAndAreLimited(t *testing.T) {
	s := newServer("k")
	token := login(t, s)
	s.sessions[token] = time.Now().Add(-time.Second)
	if w := call(s, "GET", "/auth/me", token, "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("expired session: %d", w.Code)
	}
	if _, ok := s.sessions[token]; ok {
		t.Error("the expired session is still there")
	}
	for i := range maxSessions {
		s.sessions[strings.Repeat("x", i+1)] = time.Now().Add(time.Hour)
	}
	if w := call(s, "POST", "/auth/token", "", "", strings.NewReader(`{"api_key":"k"}`)); w.Code != http.StatusTooManyRequests {
		t.Errorf("one session over the limit: %d", w.Code)
	}
	s.sessions["x"] = time.Now().Add(-time.Second) // an expired one makes room
	login(t, s)
}

func TestProjectLifecycleAndLimits(t *testing.T) {
	s := newServer("k")
	token := login(t, s)
	w := upload(s, token, "n", []byte("hello world"))
	var p project
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || w.Code != http.StatusCreated || p.Size != 11 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := call(s, "PATCH", "/projects/"+p.ID, token, "", strings.NewReader(`{"name":""}`)); w.Code != http.StatusBadRequest {
		t.Errorf("empty name: %d", w.Code)
	}
	for _, m := range []string{"GET", "PATCH", "DELETE"} {
		if w := call(s, m, "/projects/nope", token, "", strings.NewReader(`{"name":"x"}`)); w.Code != http.StatusNotFound {
			t.Errorf("%s of a missing project: %d", m, w.Code)
		}
	}
	if w := upload(s, token, "no file", nil); w.Code != http.StatusBadRequest {
		t.Errorf("without a file: %d", w.Code)
	}
	if w := call(s, "POST", "/projects", token, "text/plain", strings.NewReader("x")); w.Code != http.StatusBadRequest {
		t.Errorf("not multipart: %d", w.Code)
	}

	s.totalBytes = maxTotalBytes - 5 // pretend, instead of storing 128 MiB
	if w := upload(s, token, "fits", []byte("12345")); w.Code != http.StatusCreated {
		t.Errorf("up to the limit: %d", w.Code)
	}
	if w := upload(s, token, "over", []byte("1")); w.Code != http.StatusInsufficientStorage {
		t.Errorf("one byte over: %d", w.Code)
	}
	s.totalBytes = 11
	if w := call(s, "DELETE", "/projects/"+p.ID, token, "", nil); w.Code != http.StatusNoContent || s.totalBytes != 0 {
		t.Errorf("delete: %d, %d bytes left", w.Code, s.totalBytes)
	}
}

// docs/configuration.md shows each digest format for "hello world".
func TestDocumentedDigests(t *testing.T) {
	s := newServer("k")
	token := login(t, s)
	var p project
	_ = json.Unmarshal(upload(s, token, "n", []byte("hello world")).Body.Bytes(), &p)
	w := call(s, "GET", "/projects/"+p.ID+"/file", token, "", nil)
	sum, _ := hex.DecodeString(p.SHA256)
	docs, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString(sum)
	for _, example := range []string{w.Header().Get("Content-Digest"), "SHA-256=" + b64, "`" + b64 + "`", "`" + p.SHA256 + "`"} {
		if !strings.Contains(string(docs), example) {
			t.Errorf("the docs do not show %s", example)
		}
	}
}

// The ConfigMap runs the same journey as the local example.
func TestKubernetesLaborsMatchTheExample(t *testing.T) {
	load := func(path string) *config.Config {
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	local, k8s := load("../herakles.yaml"), load("../kubernetes/herakles.yaml")
	names := func(cfg *config.Config) (out []string) {
		for _, l := range cfg.Labors {
			for _, s := range append(append([]config.Step{}, l.Steps...), l.Finally...) {
				out = append(out, l.Name+"/"+s.Name+" "+s.Module)
			}
		}
		return out
	}
	if a, b := names(local), names(k8s); !reflect.DeepEqual(a, b) {
		t.Errorf("steps differ:\nlocal      %v\nkubernetes %v", a, b)
	}

	mock := newServer("k")
	srv := httptest.NewServer(mock)
	defer srv.Close()
	k8s.Vars["api_key"] = config.Var{Value: "k", Secret: true}
	for i := range k8s.Targets {
		if k8s.Targets[i].Vars == nil {
			k8s.Targets[i].Vars = map[string]config.Var{}
		}
		k8s.Targets[i].Vars["base_url"] = config.Var{Value: srv.URL}
		k8s.Targets[i].Vars["api_addr"] = config.Var{Value: strings.TrimPrefix(srv.URL, "http://")}
		k8s.Targets[i].AllowedHosts = nil
	}
	if err := engine.Validate(k8s); err != nil {
		t.Fatal(err)
	}
	if ok, log, _ := runOnce(t, k8s); !ok {
		t.Errorf("the cycle failed:\n%s", log)
	}
	if len(mock.projects) != 0 || len(mock.sessions) != 0 {
		t.Errorf("%d projects and %d sessions left behind", len(mock.projects), len(mock.sessions))
	}
}
