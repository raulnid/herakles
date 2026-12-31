// Package tcpstep is the tcp module: open a TCP connection, optionally
// complete a TLS handshake, and close it. It is the smallest real module, a
// reference for writing new ones.
package tcpstep

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/raulnid/herakles/internal/module"
)

func init() { module.Register("tcp", Module{}) }

type Config struct {
	Addr       string `yaml:"addr"` // host:port
	TLS        bool   `yaml:"tls"`
	ServerName string `yaml:"server_name"` // SNI and the name verified; default: the host of addr
}

type Module struct{}

func (Module) NewConfig() any { return &Config{} }

func (Module) Validate(cfg any) error {
	c := cfg.(*Config)
	var errs []error
	if c.Addr == "" {
		errs = append(errs, errors.New("addr is required"))
	} else if !module.Templated(c.Addr) {
		if _, _, err := net.SplitHostPort(c.Addr); err != nil {
			errs = append(errs, fmt.Errorf("addr: %w", err))
		}
	}
	if c.ServerName != "" && !c.TLS {
		errs = append(errs, errors.New("server_name needs tls: true"))
	}
	return errors.Join(errs...)
}

// Run times each phase on its own: resolve, then connect to the addresses in
// order, then the handshake with the target's TLS settings.
func (Module) Run(ctx context.Context, cfg any, env *module.Env) module.Result {
	c := cfg.(*Config)
	res := module.Result{Phases: map[string]time.Duration{}}
	start := time.Now()
	host, port, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return fail(&res, start, err)
	}
	if err := env.CheckHost(host); err != nil {
		return fail(&res, start, err)
	}

	t := time.Now()
	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	res.Phases["dns"] = time.Since(t)
	if err != nil {
		return fail(&res, start, err)
	}

	t = time.Now()
	var d net.Dialer
	var conn net.Conn
	for _, ip := range ips {
		if conn, err = d.DialContext(ctx, "tcp", net.JoinHostPort(ip, port)); err == nil {
			break
		}
	}
	res.Phases["connect"] = time.Since(t)
	if err != nil {
		return fail(&res, start, err)
	}
	if conn == nil {
		return fail(&res, start, errors.New("no addresses resolved"))
	}
	defer func() { _ = conn.Close() }()

	if c.TLS {
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if env.TLSConfig != nil {
			tc = env.TLSConfig.Clone() // shared by the cycle: never modify it
			if tc.MinVersion == 0 {
				tc.MinVersion = tls.VersionTLS12
			}
		}
		tc.ServerName = cmp.Or(c.ServerName, host)
		tc.NextProtos = nil // the HTTP transport adds h2 and http/1.1 to the shared config on its first request
		certs, asked := tc.Certificates, false
		tc.GetClientCertificate = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			asked = true
			for i := range certs { // what crypto/tls does by default
				if info.SupportsCertificate(&certs[i]) == nil {
					return &certs[i], nil
				}
			}
			return new(tls.Certificate), nil
		}
		tc.ClientSessionCache = onTicket(func() { _ = conn.SetReadDeadline(time.Now()) })
		t = time.Now()
		tlsConn := tls.Client(conn, tc)
		err := tlsConn.HandshakeContext(ctx)
		res.Phases["tls"] = time.Since(t)
		if err != nil {
			return fail(&res, start, err)
		}
		defer func() { _ = tlsConn.Close() }()
		st := tlsConn.ConnectionState()
		res.Cert = module.FirstToExpire(&st)
		if asked && st.Version == tls.VersionTLS13 {
			if err := awaitVerdict(ctx, tlsConn, 2*res.Phases["tls"]+verdictWait); err != nil {
				return fail(&res, start, fmt.Errorf("client certificate rejected: %w", err))
			}
		}
	}
	res.Phases["total"] = time.Since(start)
	return res
}

// verdictWait is the extra time given to the server to judge the client
// certificate, on top of two handshakes' worth of round trips.
const verdictWait = 250 * time.Millisecond

// awaitVerdict waits for the alert of a server that refuses the client: in
// TLS 1.3 the handshake is over for the client before the server has seen its
// certificate. Silence means accepted; most servers send a session ticket,
// which ends the wait at once.
func awaitVerdict(ctx context.Context, conn *tls.Conn, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)
	_, err := conn.Read(make([]byte, 1))
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// onTicket is a session cache that never resumes and tells when the server
// sends a ticket.
type onTicket func()

func (onTicket) Get(string) (*tls.ClientSessionState, bool) { return nil, false }
func (f onTicket) Put(string, *tls.ClientSessionState)      { f() }

func fail(res *module.Result, start time.Time, err error) module.Result {
	res.Err = err
	res.Phases["total"] = time.Since(start)
	return *res
}
