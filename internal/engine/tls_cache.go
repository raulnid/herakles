package engine

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"os"
	"sync"
)

const (
	maxCAFileBytes   = 4 << 20
	maxCertFileBytes = 1 << 20
)

type cachedPool struct {
	sum  [sha256.Size]byte
	pool *x509.CertPool
}

type certCacheKey struct {
	certFile, keyFile string
}

type cachedCert struct {
	sum  [sha256.Size]byte
	cert tls.Certificate
}

// tlsCache avoids re-parsing the OS CA store and X.509 key pairs on every cycle
// while still picking up rotated files immediately via content hashing.
type tlsCache struct {
	mu    sync.RWMutex
	pools map[string]cachedPool
	certs map[certCacheKey]cachedCert
}

func newTLSCache() *tlsCache {
	return &tlsCache{
		pools: map[string]cachedPool{},
		certs: map[certCacheKey]cachedCert{},
	}
}

func readTLSFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: exceeds %d byte limit", path, limit)
	}
	return b, nil
}

func (c *tlsCache) pool(caFile string) (*x509.CertPool, error) {
	pemBytes, err := readTLSFile(caFile, maxCAFileBytes)
	if err != nil {
		return nil, fmt.Errorf("tls ca_file: %w", err)
	}
	sum := sha256.Sum256(pemBytes)
	if c != nil {
		c.mu.RLock()
		ent, ok := c.pools[caFile]
		c.mu.RUnlock()
		if ok && ent.sum == sum {
			return ent.pool, nil
		}
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("tls ca_file %s: no PEM certificates found", caFile)
	}
	if c != nil {
		c.mu.Lock()
		c.pools[caFile] = cachedPool{sum: sum, pool: pool}
		c.mu.Unlock()
	}
	return pool, nil
}

func (c *tlsCache) cert(certFile, keyFile string) (tls.Certificate, error) {
	certPEM, err := readTLSFile(certFile, maxCertFileBytes)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("tls cert_file %s, key_file %s: %w", certFile, keyFile, err)
	}
	keyPEM, err := readTLSFile(keyFile, maxCertFileBytes)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("tls cert_file %s, key_file %s: %w", certFile, keyFile, err)
	}
	defer clear(keyPEM) // wipe raw private key PEM bytes once hashed and parsed
	h := sha256.New()
	h.Write(certPEM)
	h.Write([]byte{0})
	h.Write(keyPEM)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])

	k := certCacheKey{certFile: certFile, keyFile: keyFile}
	if c != nil {
		c.mu.RLock()
		ent, ok := c.certs[k]
		c.mu.RUnlock()
		if ok && ent.sum == sum {
			return ent.cert, nil
		}
	}
	// The error names the files only: crypto/tls never quotes key material.
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("tls cert_file %s, key_file %s: %w", certFile, keyFile, err)
	}
	if c != nil {
		c.mu.Lock()
		c.certs[k] = cachedCert{sum: sum, cert: cert}
		c.mu.Unlock()
	}
	return cert, nil
}
