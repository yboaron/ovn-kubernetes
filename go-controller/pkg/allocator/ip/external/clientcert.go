// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// certFileName and keyFileName are the names Kubernetes gives the two
	// entries of a kubernetes.io/tls Secret, which is how the certificate
	// reaches the cert dir.
	certFileName = "tls.crt"
	keyFileName  = "tls.key"
)

// clientCertReloader holds this cluster's client certificate and reloads it
// when the files on disk change.
//
// The certificate is read through a callback rather than once at startup
// because an issuer rotates it well before expiry, and the alternative to
// picking that up live is restarting cluster-manager -- which is the one
// component whose restart this feature is otherwise careful to make cheap.
type clientCertReloader struct {
	certFile string
	keyFile  string

	mu      sync.RWMutex
	cert    *tls.Certificate
	modCert time.Time
	modKey  time.Time
}

func newClientCertReloader(dir string) (*clientCertReloader, error) {
	r := &clientCertReloader{
		certFile: filepath.Join(dir, certFileName),
		keyFile:  filepath.Join(dir, keyFileName),
	}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *clientCertReloader) reload() error {
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("load external IPAM client key pair from %s and %s: %w",
			r.certFile, r.keyFile, err)
	}
	// Parse once here so every later reader gets the leaf without
	// re-parsing, and so a certificate that cannot be parsed is rejected at
	// load rather than at handshake time.
	if cert.Leaf == nil && len(cert.Certificate) > 0 {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return fmt.Errorf("parse external IPAM client certificate %s: %w", r.certFile, err)
		}
		cert.Leaf = leaf
	}

	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		return fmt.Errorf("stat %s: %w", r.certFile, err)
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return fmt.Errorf("stat %s: %w", r.keyFile, err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.cert = &cert
	r.modCert = certInfo.ModTime()
	r.modKey = keyInfo.ModTime()
	return nil
}

// stale reports whether either file changed since the last successful load.
func (r *clientCertReloader) stale() bool {
	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		return false
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return !certInfo.ModTime().Equal(r.modCert) || !keyInfo.ModTime().Equal(r.modKey)
}

// get returns the certificate to present, reloading first if the files
// changed.
//
// A failed reload keeps the certificate already in memory. An issuer that
// writes cert and key non-atomically leaves them briefly inconsistent, and
// turning that window into failed allocations would be worse than presenting
// the previous, still-valid certificate.
func (r *clientCertReloader) get(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	if r.stale() {
		_ = r.reload()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cert, nil
}

// commonName returns the Common Name of the currently loaded certificate.
func (r *clientCertReloader) commonName() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cert == nil || r.cert.Leaf == nil {
		return ""
	}
	return r.cert.Leaf.Subject.CommonName
}

// loadClientCertificate builds the client certificate source for a cert dir and
// checks that it actually names this cluster.
//
// The plugin derives the caller's identity from this certificate's Common Name
// and rejects a {cluster} path value that disagrees with it. Checking here
// turns a misprovisioned cluster into one clear error at startup instead of a
// 403 on every pod, which surfaces as pods stuck pending with no obvious
// cause.
func loadClientCertificate(dir, clusterName string) (*clientCertReloader, error) {
	reloader, err := newClientCertReloader(dir)
	if err != nil {
		return nil, err
	}
	cn := reloader.commonName()
	if cn != clusterName {
		return nil, fmt.Errorf(
			"external IPAM client certificate in %s has Common Name %q but --cluster-name is %q; "+
				"the plugin would reject every request with 403",
			dir, cn, clusterName)
	}
	return reloader, nil
}
