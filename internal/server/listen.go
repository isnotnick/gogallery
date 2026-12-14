package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/isnotnick/gogallery/internal/config"
)

// Listeners holds the bound HTTP and HTTPS sockets. Binding happens before
// serving so that a port that's already in use stops startup with a clear error.
type Listeners struct {
	HTTP  net.Listener // nil when plain HTTP is disabled
	HTTPS net.Listener // nil when HTTPS is disabled
	certs *certReloader
}

// Listen binds the configured addresses and loads the TLS certificate.
func Listen(cfg config.Config) (*Listeners, error) {
	l := &Listeners{}
	if cfg.HTTPS.Enabled {
		certs, err := newCertReloader(cfg.HTTPS.CertFile, cfg.HTTPS.KeyFile)
		if err != nil {
			return nil, err
		}
		l.certs = certs
	}
	if cfg.Listen != "" {
		ln, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			return nil, fmt.Errorf("http: %w", err)
		}
		l.HTTP = ln
	}
	if cfg.HTTPS.Enabled {
		ln, err := net.Listen("tcp", cfg.HTTPS.Listen)
		if err != nil {
			l.Close()
			return nil, fmt.Errorf("https: %w", err)
		}
		l.HTTPS = ln
	}
	return l, nil
}

// Close releases the sockets without serving.
func (l *Listeners) Close() {
	for _, ln := range []net.Listener{l.HTTP, l.HTTPS} {
		if ln != nil {
			ln.Close()
		}
	}
}

// URLs describes where the server can be reached, for the startup log.
func (l *Listeners) URLs() []string {
	var out []string
	if l.HTTP != nil {
		out = append(out, "http://"+displayAddr(l.HTTP.Addr()))
	}
	if l.HTTPS != nil {
		out = append(out, "https://"+displayAddr(l.HTTPS.Addr()))
	}
	return out
}

func displayAddr(a net.Addr) string {
	host, port, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}

func newHTTPServer(h http.Handler) *http.Server {
	// No read or write timeouts: video streams run for as long as someone watches.
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          log.New(tlsNoiseFilter{}, "", log.LstdFlags),
	}
}

// Serve runs the servers until ctx is cancelled or one of them fails, then
// shuts them all down.
func (l *Listeners) Serve(ctx context.Context, h http.Handler) error {
	var servers []*http.Server
	errc := make(chan error, 2)
	if l.HTTP != nil {
		srv := newHTTPServer(h)
		servers = append(servers, srv)
		go func() { errc <- srv.Serve(l.HTTP) }()
	}
	if l.HTTPS != nil {
		srv := newHTTPServer(h)
		srv.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: l.certs.GetCertificate,
		}
		servers = append(servers, srv)
		go func() { errc <- srv.ServeTLS(l.HTTPS, "", "") }()
	}

	var err error
	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		srv.Shutdown(sctx)
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// tlsNoiseFilter drops the log line Go writes for every failed TLS handshake
// (port scanners, browsers rejecting a self-signed certificate) and passes
// everything else to the standard logger.
type tlsNoiseFilter struct{}

func (tlsNoiseFilter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "TLS handshake error") {
		return len(p), nil
	}
	return log.Writer().Write(p)
}

// certReloadInterval is how often the certificate files are checked for changes.
const certReloadInterval = 30 * time.Second

// certReloader serves a certificate from disk and picks up a renewed one
// without a restart: at most every certReloadInterval, during a handshake, it
// checks the files' modification times and loads them again if they changed.
// A pair that fails to load (for example the certificate has been replaced but
// the key not yet) is ignored until the next check, and the old one stays in use.
type certReloader struct {
	certFile, keyFile string
	interval          time.Duration

	mu       sync.Mutex
	cert     *tls.Certificate
	certMod  time.Time
	keyMod   time.Time
	lastSeen time.Time
}

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile, interval: certReloadInterval}
	if err := r.load(); err != nil {
		return nil, err
	}
	return r, nil
}

func modTime(file string) time.Time {
	if st, err := os.Stat(file); err == nil {
		return st.ModTime()
	}
	return time.Time{}
}

// load reads the pair from disk. The caller holds r.mu, or r is not yet shared.
func (r *certReloader) load() error {
	certMod, keyMod := modTime(r.certFile), modTime(r.keyFile)
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("https: load certificate: %w", err)
	}
	r.cert, r.certMod, r.keyMod = &cert, certMod, keyMod
	r.lastSeen = time.Now()
	if leaf := cert.Leaf; leaf != nil {
		names := strings.Join(leaf.DNSNames, ", ")
		if names == "" {
			names = leaf.Subject.CommonName
		}
		log.Printf("https: loaded certificate for %s, valid until %s", names, leaf.NotAfter.Format("2006-01-02"))
		if time.Now().After(leaf.NotAfter) {
			log.Printf("https: warning: the certificate expired on %s", leaf.NotAfter.Format("2006-01-02"))
		}
	}
	return nil
}

// GetCertificate is the tls.Config callback.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.lastSeen) >= r.interval {
		r.lastSeen = time.Now()
		if !modTime(r.certFile).Equal(r.certMod) || !modTime(r.keyFile).Equal(r.keyMod) {
			if err := r.load(); err != nil {
				log.Printf("%v (still using the previous certificate)", err)
			}
		}
	}
	return r.cert, nil
}
