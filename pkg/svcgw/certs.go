package svcgw

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// KeyPairReloader serves a certificate and key from files and re-reads them
// when they change on disk: the kubelet rotates
// kubelet-client-current.pem by replacing a symlink, and the kubelet updates
// mounted Secrets the same way. CertFile and KeyFile may be the same file
// holding both PEM blocks.
type KeyPairReloader struct {
	CertFile, KeyFile string

	mu       sync.Mutex
	cert     *tls.Certificate
	certStat fileStamp
	keyStat  fileStamp
}

type fileStamp struct {
	mod  time.Time
	size int64
}

func stamp(path string) (fileStamp, error) {
	fi, err := os.Stat(path) // follows symlinks
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{fi.ModTime(), fi.Size()}, nil
}

// Get returns the current key pair, reloading it if either file changed. If
// a reload fails after a successful load, the previous pair is returned, so a
// rotation caught half-written does not break new connections.
func (k *KeyPairReloader) Get() (*tls.Certificate, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	cs, cerr := stamp(k.CertFile)
	ks, kerr := stamp(k.KeyFile)
	if err := errors.Join(cerr, kerr); err != nil {
		if k.cert != nil {
			return k.cert, nil
		}
		return nil, err
	}
	if k.cert != nil && cs == k.certStat && ks == k.keyStat {
		return k.cert, nil
	}
	certPEM, err := os.ReadFile(k.CertFile)
	if err != nil {
		return k.fallback(err)
	}
	keyPEM := certPEM
	if k.KeyFile != k.CertFile {
		if keyPEM, err = os.ReadFile(k.KeyFile); err != nil {
			return k.fallback(err)
		}
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return k.fallback(fmt.Errorf("loading %s: %w", k.CertFile, err))
	}
	k.cert, k.certStat, k.keyStat = &pair, cs, ks
	return k.cert, nil
}

func (k *KeyPairReloader) fallback(err error) (*tls.Certificate, error) {
	if k.cert != nil {
		return k.cert, nil
	}
	return nil, err
}

// CABundle holds a CA certificate pool that can be replaced at any time.
type CABundle struct {
	pool atomic.Pointer[x509.CertPool]
	mu   sync.Mutex
	pem  []byte
}

// Pool returns the current pool, or nil if none has been loaded.
func (b *CABundle) Pool() *x509.CertPool { return b.pool.Load() }

// SetPEM replaces the pool with the certificates in data. It reports whether
// the bundle changed.
func (b *CABundle) SetPEM(data []byte) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pool.Load() != nil && bytes.Equal(data, b.pem) {
		return false, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return false, errors.New("no certificates in CA bundle")
	}
	b.pem = bytes.Clone(data)
	b.pool.Store(pool)
	return true, nil
}
