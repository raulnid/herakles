package tcpstep

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/testpki"
)

// The transport adds h2 and http/1.1 to the shared TLS config on its first
// request, so a tcp step passed or failed depending on the steps before it.
func TestHandshakeDoesNotOfferHTTPProtocols(t *testing.T) {
	ca := testpki.NewCA(t)
	addr := listen(t, &tls.Config{Certificates: []tls.Certificate{ca.Issue(t, 2, time.Now().Add(time.Hour)).TLS}, NextProtos: []string{"ldap"}})
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: ca.Pool}
	if res := run(context.Background(), &Config{Addr: addr, TLS: true}, tr.TLSClientConfig); res.Err != nil {
		t.Fatalf("before any http step: %v", res.Err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if res := run(context.Background(), &Config{Addr: addr, TLS: true}, tr.TLSClientConfig); res.Err != nil {
		t.Errorf("after an http step: %v", res.Err)
	}
}
