package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func authed(method, path string, body *bytes.Buffer) *http.Request {
	r := httptest.NewRequest(method, path, body)
	r.Header.Set("Authorization", "Bearer tok")
	return r
}

func uploadRequest(files ...string) *http.Request {
	b := &bytes.Buffer{}
	mw := multipart.NewWriter(b)
	_ = mw.WriteField("name", "original")
	for _, f := range files {
		w, _ := mw.CreateFormFile("file", "f")
		_, _ = w.Write([]byte(f))
	}
	mw.Close()
	r := authed("POST", "/projects", b)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func loggedIn() *server {
	s := newServer("k")
	s.sessions["tok"] = time.Now().Add(time.Hour)
	return s
}

func TestChecksumIsOfTheStoredFile(t *testing.T) {
	w := httptest.NewRecorder()
	loggedIn().ServeHTTP(w, uploadRequest("first", "second"))
	var p project
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if sum := sha256.Sum256([]byte("second")); p.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 %s does not match the %d stored bytes", p.SHA256, p.Size)
	}
}

// slowWriter is a client that has not read its response yet.
type slowWriter struct {
	*httptest.ResponseRecorder
	during func()
}

func (s *slowWriter) WriteHeader(c int) { s.during(); s.ResponseRecorder.WriteHeader(c) }

func TestSlowClientBlocksNobody(t *testing.T) {
	s := loggedIn()
	for _, path := range []string{"/projects", "/projects/unknown"} {
		s.ServeHTTP(&slowWriter{httptest.NewRecorder(), func() {
			done := make(chan struct{})
			go func() {
				s.ServeHTTP(httptest.NewRecorder(), authed("GET", "/auth/me", &bytes.Buffer{}))
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Errorf("GET %s holds the lock while it writes: every other request waits", path)
			}
		}}, authed("GET", path, &bytes.Buffer{}))
	}
}

func TestCreateReplyDoesNotRaceWithRename(t *testing.T) {
	s := loggedIn()
	w := &slowWriter{httptest.NewRecorder(), func() {
		go func() {
			lw := httptest.NewRecorder()
			s.ServeHTTP(lw, authed("GET", "/projects", &bytes.Buffer{}))
			var ps []project
			_ = json.Unmarshal(lw.Body.Bytes(), &ps)
			s.ServeHTTP(httptest.NewRecorder(), authed("PATCH", "/projects/"+ps[0].ID, bytes.NewBufferString(`{"name":"renamed"}`)))
		}()
		time.Sleep(200 * time.Millisecond) // no synchronization on purpose: -race must see the two accesses
	}}
	s.ServeHTTP(w, uploadRequest("data"))
	if !strings.Contains(w.Body.String(), "original") {
		t.Errorf("the reply to the upload shows a later rename: %s", w.Body.String())
	}
}
