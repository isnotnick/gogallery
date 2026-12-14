package server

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
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/isnotnick/gogallery/internal/config"
)

// writeCert writes a self-signed certificate for 127.0.0.1 named cn, and its
// key, to certFile and keyFile. It returns the certificate.
func writeCert(t *testing.T, certFile, keyFile, cn string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		DNSNames:              []string{cn},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600)
	cert, _ := x509.ParseCertificate(der)
	return cert
}

// touch moves a file's modification time forward so a change is always seen,
// however coarse the filesystem's timestamps are.
func touch(t *testing.T, files ...string) {
	t.Helper()
	future := time.Now().Add(time.Duration(len(files)) * time.Minute)
	for _, f := range files {
		if err := os.Chtimes(f, future, future); err != nil {
			t.Fatal(err)
		}
	}
}

func TestServeHTTPAndHTTPS(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	cert := writeCert(t, certFile, keyFile, "gallery.test")

	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.HTTPS = config.HTTPS{Enabled: true, Listen: "127.0.0.1:0", CertFile: certFile, KeyFile: keyFile}
	l, err := Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- l.Serve(ctx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil {
				io.WriteString(w, "secure "+r.Proto)
			} else {
				io.WriteString(w, "plain")
			}
		}))
	}()

	get := func(c *http.Client, url string) string {
		t.Helper()
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if got := get(http.DefaultClient, "http://"+l.HTTP.Addr().String()+"/"); got != "plain" {
		t.Errorf("http: got %q", got)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, ForceAttemptHTTP2: true}
	defer tr.CloseIdleConnections()
	if got := get(&http.Client{Transport: tr}, "https://"+l.HTTPS.Addr().String()+"/"); got != "secure HTTP/2.0" {
		t.Errorf("https: got %q", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestHTTPSOnly(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeCert(t, certFile, keyFile, "gallery.test")
	cfg := config.Default()
	cfg.Listen = ""
	cfg.HTTPS = config.HTTPS{Enabled: true, Listen: "127.0.0.1:0", CertFile: certFile, KeyFile: keyFile}
	l, err := Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.HTTP != nil || l.HTTPS == nil || len(l.URLs()) != 1 {
		t.Fatalf("listeners: %+v %v", l, l.URLs())
	}
}

func TestListenBadCertificate(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	os.WriteFile(certFile, []byte("not a certificate"), 0o600)
	os.WriteFile(keyFile, []byte("not a key"), 0o600)
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.HTTPS = config.HTTPS{Enabled: true, Listen: "127.0.0.1:0", CertFile: certFile, KeyFile: keyFile}
	if l, err := Listen(cfg); err == nil {
		l.Close()
		t.Fatal("expected an error for an invalid certificate")
	}
}

func TestCertReload(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeCert(t, certFile, keyFile, "old.test")
	r, err := newCertReloader(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	name := func() string {
		t.Helper()
		c, err := r.GetCertificate(nil)
		if err != nil {
			t.Fatal(err)
		}
		return c.Leaf.Subject.CommonName
	}

	// Within the check interval a renewed certificate isn't noticed yet.
	writeCert(t, certFile, keyFile, "new.test")
	touch(t, certFile, keyFile)
	if got := name(); got != "old.test" {
		t.Fatalf("before the interval: got %s", got)
	}
	r.interval = 0
	if got := name(); got != "new.test" {
		t.Fatalf("after renewal: got %s", got)
	}

	// A half-written renewal (bad certificate) keeps the previous one in use.
	os.WriteFile(certFile, []byte("garbage"), 0o600)
	touch(t, certFile)
	if got := name(); got != "new.test" {
		t.Fatalf("after a broken renewal: got %s", got)
	}
	// Once the files are valid again, they're picked up.
	writeCert(t, certFile, keyFile, "newer.test")
	touch(t, certFile, keyFile, certFile)
	if got := name(); got != "newer.test" {
		t.Fatalf("after recovery: got %s", got)
	}
}
