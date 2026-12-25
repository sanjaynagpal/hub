// TLS termination, so Hub can face clients without a reverse proxy: HTTPS on
// -addr with certificate hot reload, and an optional plain-HTTP listener for
// ACME HTTP-01 challenges and the redirect to HTTPS. Used by both standalone
// and proxy mode. With no -tls-cert, Hub serves plain HTTP exactly as before.
package main

import (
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

// serve runs the configured listeners and blocks until one of them fails.
func serve(c serveConfig, handler http.Handler) error {
	if c.certFile == "" {
		return newServer(c.addr, handler).ListenAndServe()
	}

	certs := &certReloader{certFile: c.certFile, keyFile: c.keyFile, interval: certCheckInterval}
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

	errc := make(chan error, 2)
	if c.httpAddr != "" {
		plain := newServer(c.httpAddr, newPlainHandler(c.addr, c.acmeWebroot))
		go func() { errc <- plain.ListenAndServe() }()
	}
	go func() { errc <- srv.ListenAndServeTLS("", "") }()
	return <-errc
}

// certReloader serves the certificate on disk, picking up a renewed one
// without a restart. A failed reload keeps the previous certificate: a
// renewal replaces the key and chain one after the other, so a handshake can
// land in between and see a mismatched pair.
type certReloader struct {
	certFile, keyFile string
	interval          time.Duration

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
	return nil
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
