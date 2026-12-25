// TLS termination, so Hub can face clients without a reverse proxy: HTTPS on
// -addr with certificate hot reload, and an optional plain-HTTP listener for
// ACME HTTP-01 challenges and the redirect to HTTPS. Used by both standalone
// and proxy mode. With no -tls-cert, Hub serves plain HTTP exactly as before.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// certCheckInterval bounds how often a handshake stats the certificate files.
const certCheckInterval = 10 * time.Second

// serveConfig is the listener setup shared by standalone and proxy mode.
type serveConfig struct {
	addr        string        // main listener: HTTPS when certFile is set, else HTTP
	certFile    string        // PEM chain
	keyFile     string        // PEM private key
	httpAddr    string        // optional plain-HTTP listener (redirect + ACME)
	acmeWebroot string        // holds .well-known/acme-challenge/<token>
	hstsMaxAge  time.Duration // 0 = no Strict-Transport-Security header

	certWarn        time.Duration // warn when the certificate has this long left; 0 = never
	shutdownTimeout time.Duration // grace period for requests in progress
}

func (c serveConfig) validate() error {
	if (c.certFile == "") != (c.keyFile == "") {
		return errors.New("-tls-cert and -tls-key must be set together")
	}
	if c.certFile == "" && (c.httpAddr != "" || c.acmeWebroot != "" || c.hstsMaxAge != 0) {
		return errors.New("-http-addr, -acme-webroot and -hsts-max-age require -tls-cert/-tls-key")
	}
	if c.acmeWebroot != "" && c.httpAddr == "" {
		return errors.New("-acme-webroot requires -http-addr")
	}
	return nil
}

// newServer applies the server settings every listener shares.
func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:    addr,
		Handler: handler,
		// ReadHeaderTimeout guards against slowloris-style connections that
		// trickle headers in to hold a connection open indefinitely.
		// ReadTimeout/WriteTimeout are deliberately left unset: they'd bound
		// the *entire* request/response duration, which would cap large
		// artifact uploads/downloads on a slow connection well below
		// -max-upload-size's actual byte limit. Stalled uploads are bounded
		// separately, per read, by uploadIdleTimeout.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// serve runs the configured listeners and blocks until one of them fails, or
// until ctx is done and the servers have shut down (returning nil).
// onShutdown runs first, to end long-lived requests.
func serve(ctx context.Context, c serveConfig, handler http.Handler, onShutdown func()) error {
	if c.certFile == "" {
		srv := newServer(c.addr, handler)
		return run(ctx, c.shutdownTimeout, onShutdown, []*http.Server{srv}, srv.ListenAndServe)
	}

	certs := &certReloader{certFile: c.certFile, keyFile: c.keyFile, interval: certCheckInterval, warn: c.certWarn}
	if err := certs.load(); err != nil {
		// On a new host, the certificate can't be issued until the challenge
		// listener below is up, so under -acme-webroot a missing file isn't
		// fatal: handshakes fail until it appears.
		if c.acmeWebroot == "" || !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("loading TLS certificate: %w", err)
		}
		log.Printf("no TLS certificate yet (%v) -- HTTPS handshakes will fail until one is issued", err)
	}

	if c.hstsMaxAge > 0 {
		handler = hstsMiddleware(handler, c.hstsMaxAge)
	}
	srv := newServer(c.addr, handler)
	srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.getCertificate}

	servers := []*http.Server{srv}
	listeners := []func() error{func() error { return srv.ListenAndServeTLS("", "") }}
	if c.httpAddr != "" {
		plain := newServer(c.httpAddr, newPlainHandler(c.addr, c.acmeWebroot))
		servers = append(servers, plain)
		listeners = append(listeners, plain.ListenAndServe)
	}
	go certs.watch(ctx)
	return run(ctx, c.shutdownTimeout, onShutdown, servers, listeners...)
}

// run starts listeners and waits for a failure or for ctx. On ctx it stops
// accepting connections and gives requests in progress up to timeout.
func run(ctx context.Context, timeout time.Duration, onShutdown func(), servers []*http.Server, listeners ...func() error) error {
	errc := make(chan error, len(listeners))
	for _, listen := range listeners {
		go func() { errc <- listen() }()
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	onShutdown()
	deadline, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Go(func() {
			if err := srv.Shutdown(deadline); err != nil {
				log.Printf("shutdown: cutting off unfinished requests: %v", err)
				srv.Close()
			}
		})
	}
	wg.Wait()
	// Don't exit before a cut-off upload has removed its temp file, or while
	// metadata is being written.
	uploadsInProgress.Lock()
	defer uploadsInProgress.Unlock()
	mu.Lock()
	defer mu.Unlock()
	return nil
}

// certReloader serves the certificate on disk, picking up a renewed one
// without a restart. A failed reload keeps the previous certificate: a
// renewal replaces the key and chain one after the other, so a handshake can
// land in between and see a mismatched pair.
type certReloader struct {
	certFile, keyFile string
	interval          time.Duration
	warn              time.Duration // see serveConfig.certWarn

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   string // identifies the on-disk files cert was loaded from
	checked time.Time
}

// load (re)reads the key pair if the files changed since the last success.
// Callers other than startup must hold mu.
func (cr *certReloader) load() error {
	cr.checked = time.Now()
	var stamp string
	for _, name := range []string{cr.certFile, cr.keyFile} {
		info, err := os.Stat(name)
		if err != nil {
			return err
		}
		stamp += fmt.Sprintf("%d/%d;", info.ModTime().UnixNano(), info.Size())
	}
	if stamp == cr.stamp {
		return nil
	}
	cert, err := tls.LoadX509KeyPair(cr.certFile, cr.keyFile)
	if err != nil {
		return err
	}
	if cr.cert != nil {
		log.Printf("reloaded TLS certificate from %s", cr.certFile)
	}
	cr.cert, cr.stamp = &cert, stamp
	certNotAfter.Store(cert.Leaf.NotAfter.Unix())
	cr.warnIfExpiring()
	return nil
}

// certNotAfter is the served certificate's expiry (Unix seconds, 0 without
// TLS), for the health endpoint.
var certNotAfter atomic.Int64

// warnIfExpiring logs if the certificate is near or past expiry. Callers hold
// mu, or are still in startup.
func (cr *certReloader) warnIfExpiring() {
	if cr.cert == nil {
		return
	}
	if msg := expiryWarning(cr.cert.Leaf.NotAfter, time.Now(), cr.warn); msg != "" {
		log.Printf("WARNING: TLS certificate %s %s", cr.certFile, msg)
	}
}

func expiryWarning(notAfter, now time.Time, within time.Duration) string {
	left := notAfter.Sub(now)
	switch {
	case within <= 0 || left > within:
		return ""
	case left <= 0:
		return "EXPIRED " + notAfter.Format(time.RFC3339)
	}
	return fmt.Sprintf("expires %s (in %s)", notAfter.Format(time.RFC3339), left.Round(time.Hour))
}

// watch repeats the expiry warning daily, picking up a renewal first so an
// idle server doesn't warn about a certificate already replaced.
func (cr *certReloader) watch(ctx context.Context) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			cr.mu.Lock()
			if err := cr.load(); err != nil {
				log.Printf("reloading TLS certificate: %v", err)
			}
			cr.warnIfExpiring()
			cr.mu.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

func (cr *certReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	if time.Since(cr.checked) >= cr.interval {
		if err := cr.load(); err != nil && cr.cert != nil {
			log.Printf("keeping the previous TLS certificate, reload failed: %v", err)
		}
	}
	if cr.cert == nil {
		return nil, errors.New("no TLS certificate available yet")
	}
	return cr.cert, nil
}

func hstsMiddleware(next http.Handler, maxAge time.Duration) http.Handler {
	value := "max-age=" + strconv.FormatInt(int64(maxAge/time.Second), 10) + "; includeSubDomains"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", value)
		next.ServeHTTP(w, r)
	})
}

const acmeChallengePrefix = "/.well-known/acme-challenge/"

// acmeToken is the base64url alphabet RFC 8555 §8.3 allows. It admits no dot
// or separator, so a matching token can't leave the challenge directory.
var acmeToken = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// newPlainHandler serves the plain-HTTP listener: ACME HTTP-01 challenges
// (which must not require TLS) and a redirect to HTTPS for everything else.
// It never touches the repository.
func newPlainHandler(tlsAddr, acmeWebroot string) http.Handler {
	_, tlsPort, _ := net.SplitHostPort(tlsAddr)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := cutChallengePath(r.URL.Path); ok {
			if acmeWebroot == "" || !acmeToken.MatchString(token) {
				http.NotFound(w, r)
				return
			}
			http.ServeFile(w, r, filepath.Join(acmeWebroot, ".well-known", "acme-challenge", token))
			return
		}

		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		} else if len(host) > 1 && host[0] == '[' && host[len(host)-1] == ']' {
			host = host[1 : len(host)-1] // bare IPv6 literal, no port
		}
		if tlsPort != "" && tlsPort != "443" && tlsPort != "https" {
			host = net.JoinHostPort(host, tlsPort)
		} else if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
			host = "[" + host + "]"
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusMovedPermanently)
	})
}

func cutChallengePath(path string) (string, bool) {
	if len(path) < len(acmeChallengePrefix) || path[:len(acmeChallengePrefix)] != acmeChallengePrefix {
		return "", false
	}
	return path[len(acmeChallengePrefix):], true
}
