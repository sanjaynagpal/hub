package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTestCert writes a self-signed pair with the given serial, and stamps the
// files with a distinct mtime so a rewrite is always detected.
func writeTestCert(t *testing.T, certFile, keyFile string, serial int64) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1_700_000_000+serial, 0)
	for name, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: der},
		keyFile:  {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(name, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func servedSerial(t *testing.T, cr *certReloader) int64 {
	t.Helper()
	cert, err := cr.getCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.SerialNumber.Int64()
}

func TestCertReload(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	cr := &certReloader{certFile: certFile, keyFile: keyFile} // interval 0: check every handshake

	if _, err := cr.getCertificate(nil); err == nil {
		t.Fatal("expected an error before any certificate exists")
	}
	writeTestCert(t, certFile, keyFile, 1)
	if got := servedSerial(t, cr); got != 1 {
		t.Fatalf("serial = %d, want 1", got)
	}
	writeTestCert(t, certFile, keyFile, 2)
	if got := servedSerial(t, cr); got != 2 {
		t.Fatalf("after renewal serial = %d, want 2", got)
	}
	// A half-finished renewal must not take the listener down.
	if err := os.WriteFile(keyFile, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := servedSerial(t, cr); got != 2 {
		t.Fatalf("after bad key serial = %d, want the previous 2", got)
	}
}

func TestPlainHandler(t *testing.T) {
	webroot := t.TempDir()
	challengeDir := filepath.Join(webroot, ".well-known", "acme-challenge")
	if err := os.MkdirAll(challengeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(challengeDir, "tok_en-1"), []byte("key.auth"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webroot, "secret"), []byte("no"), 0o644); err != nil {
		t.Fatal(err)
	}

	get := func(tlsAddr, host, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://placeholder"+path, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		newPlainHandler(tlsAddr, webroot).ServeHTTP(rec, req)
		return rec
	}

	if rec := get(":443", "repo.test", acmeChallengePrefix+"tok_en-1"); rec.Code != 200 || rec.Body.String() != "key.auth" {
		t.Fatalf("challenge: %d %q", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"", "missing", "..%2F..%2Fsecret", "a/b"} {
		if rec := get(":443", "repo.test", acmeChallengePrefix+path); rec.Code != 404 {
			t.Fatalf("challenge path %q: got %d, want 404", path, rec.Code)
		}
	}
	for _, tc := range []struct{ tlsAddr, host, want string }{
		{":443", "repo.test", "https://repo.test/a/b.jar?x=1"},
		{":443", "repo.test:80", "https://repo.test/a/b.jar?x=1"},
		{":8443", "repo.test:8080", "https://repo.test:8443/a/b.jar?x=1"},
		{":443", "[::1]:80", "https://[::1]/a/b.jar?x=1"},
		{":443", "[::1]", "https://[::1]/a/b.jar?x=1"},
		{":8443", "[::1]", "https://[::1]:8443/a/b.jar?x=1"},
	} {
		rec := get(tc.tlsAddr, tc.host, "/a/b.jar?x=1")
		if got := rec.Header().Get("Location"); rec.Code != 301 || got != tc.want {
			t.Errorf("%s host %s: %d %q, want %q", tc.tlsAddr, tc.host, rec.Code, got, tc.want)
		}
	}
}

func TestServeConfigValidate(t *testing.T) {
	for _, tc := range []struct {
		c  serveConfig
		ok bool
	}{
		{serveConfig{}, true},
		{serveConfig{certFile: "c", keyFile: "k", httpAddr: ":80", acmeWebroot: "w"}, true},
		{serveConfig{certFile: "c"}, false},
		{serveConfig{httpAddr: ":80"}, false},
		{serveConfig{hstsMaxAge: time.Hour}, false},
		{serveConfig{certFile: "c", keyFile: "k", acmeWebroot: "w"}, false},
	} {
		if err := tc.c.validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: err = %v, want ok=%v", tc.c, err, tc.ok)
		}
	}
}

// A client that stops sending mid-upload must be cut off, releasing mu, and
// leave no partial file. Runs behind accessLogMiddleware to prove the deadline
// reaches the connection through statusWriter.
func TestStalledUploadTimesOut(t *testing.T) {
	old := uploadIdleTimeout
	uploadIdleTimeout = 200 * time.Millisecond
	defer func() { uploadIdleTimeout = old }()

	repoRoot = t.TempDir()
	srv := httptest.NewServer(accessLogMiddleware(newHandler("", "", false, false, false)))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "PUT /g/a/1/a-1.jar HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\npartial")
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil || !strings.HasPrefix(string(buf[:n]), "HTTP/1.1 408") {
		t.Fatalf("got %q, %v; want a 408", buf[:n], err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "g", "a", "1", "a-1.jar")); !os.IsNotExist(err) {
		t.Fatalf("partial file left behind: %v", err)
	}
}
