package tcpstep

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/raulnid/herakles/internal/testpki"
)

// serveTLS completes handshakes and keeps the connections open, like a server
// that waits for the client to speak.
func serveTLS(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
			go func() {
				if tls.Server(conn, cfg).Handshake() != nil {
					conn.Close()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// In TLS 1.3 the client's side of the handshake is over before the server has
// looked at the client certificate: the step passed while the server refused it.
func TestRejectedClientCertificate(t *testing.T) {
	ca, other := testpki.NewCA(t), testpki.NewCA(t)
	expiry := time.Now().Add(time.Hour)
	srv, good, bad := ca.Issue(t, 2, expiry).TLS, ca.Issue(t, 3, expiry).TLS, other.Issue(t, 4, expiry).TLS
	expired := ca.Issue(t, 5, time.Now().Add(-time.Minute)).TLS
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		for name, tc := range map[string]struct {
			auth    tls.ClientAuthType
			certs   []tls.Certificate
			tickets bool
			wantErr bool
		}{
			"accepted":                 {tls.RequireAndVerifyClientCert, []tls.Certificate{good}, true, false},
			"accepted, no ticket":      {tls.RequireAndVerifyClientCert, []tls.Certificate{good}, false, false},
			"none sent":                {tls.RequireAndVerifyClientCert, nil, true, true},
			"from another CA":          {tls.RequireAnyClientCert, []tls.Certificate{bad}, true, false},
			"from another CA, checked": {tls.RequireAndVerifyClientCert, []tls.Certificate{bad}, true, true},
			"expired":                  {tls.RequireAndVerifyClientCert, []tls.Certificate{expired}, true, true},
			"optional and none sent":   {tls.VerifyClientCertIfGiven, nil, true, false},
			"not asked for":            {tls.NoClientCert, []tls.Certificate{good}, true, false},
		} {
			t.Run(tls.VersionName(version)+"/"+name, func(t *testing.T) {
				addr := serveTLS(t, &tls.Config{
					Certificates: []tls.Certificate{srv}, ClientCAs: ca.Pool, ClientAuth: tc.auth,
					MaxVersion: version, SessionTicketsDisabled: !tc.tickets,
				})
				start := time.Now()
				res := run(context.Background(), &Config{Addr: addr, TLS: true}, &tls.Config{RootCAs: ca.Pool, Certificates: tc.certs})
				if tc.wantErr != (res.Err != nil) || tc.wantErr && !strings.Contains(res.Err.Error(), "tls: ") {
					t.Errorf("err = %v, want an error = %v", res.Err, tc.wantErr)
				}
				if took := time.Since(start); took > 2*time.Second {
					t.Errorf("took %s", took)
				}
				if res.Err == nil && res.Cert == nil {
					t.Error("no server certificate reported")
				}
			})
		}
	}
}

func TestHandshakeEndsWithTheContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // accepts in the backlog, never answers
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	res := run(ctx, &Config{Addr: ln.Addr().String(), TLS: true}, nil)
	if res.Err == nil {
		t.Error("expected a timeout")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %s", took)
	}
	if _, ok := res.Phases["tls"]; !ok {
		t.Errorf("phases = %v, want the one it hung in", res.Phases)
	}
}

func TestMinimumTLSVersion(t *testing.T) {
	ca := testpki.NewCA(t)
	srv := ca.Issue(t, 2, time.Now().Add(time.Hour)).TLS
	addr := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{srv}, MaxVersion: tls.VersionTLS12})
	if res := run(context.Background(), &Config{Addr: addr, TLS: true}, &tls.Config{RootCAs: ca.Pool, MinVersion: tls.VersionTLS13}); res.Err == nil {
		t.Error("a TLS 1.2 server passed with min_version 1.3")
	}
	if res := run(context.Background(), &Config{Addr: addr, TLS: true, ServerName: "localhost"}, &tls.Config{RootCAs: ca.Pool}); res.Err != nil {
		t.Errorf("TLS 1.2: %v", res.Err)
	}
}

func TestBadAddresses(t *testing.T) {
	for _, addr := range []string{"", "no-port", "127.0.0.1:99999", "127.0.0.1:notaport", ":1", "[::1"} {
		if res := run(context.Background(), &Config{Addr: addr}, nil); res.Err == nil {
			t.Errorf("%q: expected an error", addr)
		}
	}
}
