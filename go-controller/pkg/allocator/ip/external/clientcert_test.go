// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type certAuthority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCertAuthority(t *testing.T, name string) *certAuthority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &certAuthority{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (ca *certAuthority) issue(t *testing.T, cn string, serverAuth bool) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	usage := x509.ExtKeyUsageClientAuth
	if serverAuth {
		usage = x509.ExtKeyUsageServerAuth
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if serverAuth {
		tmpl.DNSNames = []string{"localhost"}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// certDirFor writes a tls.crt/tls.key pair, the way a mounted
// kubernetes.io/tls Secret presents them.
func certDirFor(t *testing.T, ca *certAuthority, cn string) string {
	t.Helper()
	dir := t.TempDir()
	certPEM, keyPEM := ca.issue(t, cn, false)
	if err := os.WriteFile(filepath.Join(dir, certFileName), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyFileName), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestClientCertificateMustNameThisCluster is the misprovisioning guard: the
// plugin would 403 every request, which surfaces as pods stuck pending with no
// obvious cause, so the disagreement has to be caught once at startup.
func TestClientCertificateMustNameThisCluster(t *testing.T) {
	ca := newCertAuthority(t, "client-ca")
	dir := certDirFor(t, ca, "some-other-cluster")

	_, err := NewClient(ClientConfig{
		URL:         "https://ipam.example.net:9500",
		ClusterName: testCluster,
		CertDir:     dir,
	})
	if err == nil {
		t.Fatal("a certificate naming another cluster must be refused")
	}
	for _, want := range []string{"some-other-cluster", testCluster} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should name both identities, missing %q: %v", want, err)
		}
	}
}

func TestClientCertificateDirErrors(t *testing.T) {
	ca := newCertAuthority(t, "client-ca")

	t.Run("missing directory", func(t *testing.T) {
		if _, err := NewClient(ClientConfig{
			URL:         "https://ipam.example.net:9500",
			ClusterName: testCluster,
			CertDir:     filepath.Join(t.TempDir(), "absent"),
		}); err == nil {
			t.Fatal("a missing cert dir must be refused")
		}
	})

	t.Run("unparsable certificate", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, certFileName), []byte("nonsense"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, keyFileName), []byte("nonsense"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewClient(ClientConfig{
			URL:         "https://ipam.example.net:9500",
			ClusterName: testCluster,
			CertDir:     dir,
		}); err == nil {
			t.Fatal("an unparsable key pair must be refused")
		}
	})

	t.Run("a matching certificate is accepted", func(t *testing.T) {
		dir := certDirFor(t, ca, testCluster)
		client, err := NewClient(ClientConfig{
			URL:         "https://ipam.example.net:9500",
			ClusterName: testCluster,
			CertDir:     dir,
		})
		if err != nil {
			t.Fatalf("a certificate naming this cluster must be accepted: %v", err)
		}
		client.Close()
	})
}

// startMTLSPlugin runs a TLS server that requires a client certificate and
// reports the Common Name it saw, so a test can prove the client actually
// presented one.
func startMTLSPlugin(t *testing.T, serverCA, clientCA *certAuthority, sawCN *string) string {
	t.Helper()
	certPEM, keyPEM := serverCA.issue(t, "atlas-ipam", true)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(clientCA.pem)
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
				*sawCN = r.TLS.PeerCertificates[0].Subject.CommonName
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ready":true,"api_version":"v1"}`)
		}),
		TLSConfig:         cfg,
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() { _ = srv.Serve(tls.NewListener(ln, cfg)) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String()
}

// TestClientPresentsItsCertificate closes the loop: the two sides of mTLS are
// configured independently, so only an actual handshake shows the client sends
// the certificate and the plugin reads the expected identity from it.
func TestClientPresentsItsCertificate(t *testing.T) {
	serverCA := newCertAuthority(t, "server-ca")
	clientCA := newCertAuthority(t, "client-ca")

	var sawCN string
	baseURL := startMTLSPlugin(t, serverCA, clientCA, &sawCN)

	client, err := NewClient(ClientConfig{
		URL:         baseURL,
		CABundle:    serverCA.pem,
		ClusterName: testCluster,
		CertDir:     certDirFor(t, clientCA, testCluster),
		Timeout:     5 * time.Second,
		Backoff:     &fastBackoff,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	if _, err := client.Status(context.Background()); err != nil {
		t.Fatalf("Status over mTLS: %v", err)
	}
	if sawCN != testCluster {
		t.Fatalf("plugin saw Common Name %q, want %q", sawCN, testCluster)
	}
}

// TestClientWithoutCertificateIsRefused is the negative half: without a cert
// dir the client must not somehow still get in.
func TestClientWithoutCertificateIsRefused(t *testing.T) {
	serverCA := newCertAuthority(t, "server-ca")
	clientCA := newCertAuthority(t, "client-ca")

	var sawCN string
	baseURL := startMTLSPlugin(t, serverCA, clientCA, &sawCN)

	client, err := NewClient(ClientConfig{
		URL:         baseURL,
		CABundle:    serverCA.pem,
		ClusterName: testCluster,
		Timeout:     5 * time.Second,
		Backoff:     &fastBackoff,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	if _, err := client.Status(context.Background()); err == nil {
		t.Fatal("a client with no certificate must not reach an mTLS plugin")
	}
}

// TestClientCertificateRotation covers why the certificate is served through a
// callback: an issuer rewrites the files, and cluster-manager must pick that
// up without a restart.
func TestClientCertificateRotation(t *testing.T) {
	ca := newCertAuthority(t, "client-ca")
	dir := certDirFor(t, ca, testCluster)

	reloader, err := newClientCertReloader(dir)
	if err != nil {
		t.Fatal(err)
	}
	before, err := reloader.get(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Make the change unambiguous: ModTime resolution is coarse enough on
	// some filesystems that two writes in the same test can tie.
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, certFileName), past, past); err != nil {
		t.Fatal(err)
	}
	if err := reloader.reload(); err != nil {
		t.Fatal(err)
	}

	certPEM, keyPEM := ca.issue(t, testCluster, false)
	if err := os.WriteFile(filepath.Join(dir, certFileName), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyFileName), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	after, err := reloader.get(nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(after.Certificate[0]) == string(before.Certificate[0]) {
		t.Fatal("the rotated certificate was not picked up")
	}
	if cn := reloader.commonName(); cn != testCluster {
		t.Fatalf("Common Name after rotation is %q, want %q", cn, testCluster)
	}
}

// TestRotationKeepsLastGoodCertificate covers the half-written file an issuer
// produces when it writes cert and key non-atomically: turning that window
// into failed allocations would be worse than presenting the previous,
// still-valid certificate.
func TestRotationKeepsLastGoodCertificate(t *testing.T) {
	ca := newCertAuthority(t, "client-ca")
	dir := certDirFor(t, ca, testCluster)

	reloader, err := newClientCertReloader(dir)
	if err != nil {
		t.Fatal(err)
	}
	before, err := reloader.get(nil)
	if err != nil {
		t.Fatal(err)
	}

	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, certFileName), past, past); err != nil {
		t.Fatal(err)
	}
	if err := reloader.reload(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, certFileName),
		[]byte("-----BEGIN CERTIFICATE-----\ntruncated"), 0o600); err != nil {
		t.Fatal(err)
	}

	after, err := reloader.get(nil)
	if err != nil {
		t.Fatalf("a broken rotation must not surface as an error: %v", err)
	}
	if after == nil || string(after.Certificate[0]) != string(before.Certificate[0]) {
		t.Fatal("the previous certificate must keep being presented")
	}
}
