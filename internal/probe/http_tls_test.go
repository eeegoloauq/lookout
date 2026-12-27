package probe

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func tlsServer(t *testing.T, notAfter time.Time) *httptest.Server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		DNSNames:     []string{"127.0.0.1", "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTPSProbeCapturesCertificate(t *testing.T) {
	notAfter := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	srv := tlsServer(t, notAfter)
	p := NewHTTPWithClient(srv.Client())
	res := p.Probe(context.Background(), checkFor(t, srv.URL, ""))
	if res.Outcome != "up" {
		t.Fatalf("outcome = %q (%s)", res.Outcome, res.Reason())
	}
	if res.CertNotAfter.IsZero() {
		t.Fatal("https probe did not capture the leaf certificate")
	}
	if !res.CertNotAfter.Equal(notAfter) {
		t.Errorf("CertNotAfter = %s, want %s", res.CertNotAfter, notAfter)
	}
}

func TestHTTPSProbeCapturesExpiredCertificate(t *testing.T) {
	notAfter := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	srv := tlsServer(t, notAfter)
	p := NewHTTPWithClient(srv.Client())
	res := p.Probe(context.Background(), checkFor(t, srv.URL, ""))
	if res.Outcome != "down" {
		t.Fatalf("expired cert must fail the probe, got %q", res.Outcome)
	}
	if res.CertNotAfter.IsZero() {
		t.Fatal("expired handshake still has to expose NotAfter, or the expiry alert is silent")
	}
	if !res.CertNotAfter.Equal(notAfter) {
		t.Errorf("CertNotAfter = %s, want %s", res.CertNotAfter, notAfter)
	}
}

func TestHTTPProbeHasNoCertificate(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	res := NewHTTP().Probe(context.Background(), checkFor(t, srv.URL, ""))
	if !res.CertNotAfter.IsZero() {
		t.Errorf("plain http must not invent a certificate: %s", res.CertNotAfter)
	}
}

func tlsServerForHost(t *testing.T, dnsName string, notAfter time.Time, h http.Handler) (*httptest.Server, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		DNSNames:     []string{dnsName},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, leaf
}

func TestHTTPSCrossHostRedirectVerifiesEachHop(t *testing.T) {
	notAfterA := time.Now().Add(20 * 24 * time.Hour).UTC().Truncate(time.Second)
	notAfterB := time.Now().Add(45 * 24 * time.Hour).UTC().Truncate(time.Second)

	srvB, certB := tlsServerForHost(t, "dest.example", notAfterB, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srvA, certA := tlsServerForHost(t, "origin.example", notAfterA, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://dest.example/final", http.StatusFound)
	}))

	roots := x509.NewCertPool()
	roots.AddCert(certA)
	roots.AddCert(certB)

	dialer := &net.Dialer{}
	tr := Transport()
	tr.TLSClientConfig = &tls.Config{RootCAs: roots}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "origin.example:443":
			return dialer.DialContext(ctx, network, srvA.Listener.Addr().String())
		case "dest.example:443":
			return dialer.DialContext(ctx, network, srvB.Listener.Addr().String())
		default:
			return dialer.DialContext(ctx, network, addr)
		}
	}

	p := NewHTTPWithClient(&http.Client{Transport: tr})
	res := p.Probe(context.Background(), checkFor(t, "https://origin.example/start", ""))
	if res.Outcome != "up" {
		t.Fatalf("cross-host https redirect failed: outcome=%q reason=%q", res.Outcome, res.Reason())
	}
	if !res.CertNotAfter.Equal(notAfterB) {
		t.Errorf("CertNotAfter = %s, want target cert %s", res.CertNotAfter, notAfterB)
	}
}

func TestHTTPSCrossHostRedirectRejectsMismatchedTargetCert(t *testing.T) {
	notAfterA := time.Now().Add(20 * 24 * time.Hour).UTC().Truncate(time.Second)
	notAfterBad := time.Now().Add(45 * 24 * time.Hour).UTC().Truncate(time.Second)

	// Target server presents a cert for wrong.example instead of dest.example.
	srvB, certB := tlsServerForHost(t, "wrong.example", notAfterBad, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srvA, certA := tlsServerForHost(t, "origin.example", notAfterA, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://dest.example/final", http.StatusFound)
	}))

	roots := x509.NewCertPool()
	roots.AddCert(certA)
	roots.AddCert(certB)

	dialer := &net.Dialer{}
	tr := Transport()
	tr.TLSClientConfig = &tls.Config{RootCAs: roots}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "origin.example:443":
			return dialer.DialContext(ctx, network, srvA.Listener.Addr().String())
		case "dest.example:443":
			return dialer.DialContext(ctx, network, srvB.Listener.Addr().String())
		default:
			return dialer.DialContext(ctx, network, addr)
		}
	}

	p := NewHTTPWithClient(&http.Client{Transport: tr})
	res := p.Probe(context.Background(), checkFor(t, "https://origin.example/start", ""))
	if res.Outcome != "down" {
		t.Fatalf("mismatched redirect target cert must fail, got %q", res.Outcome)
	}
	if !res.CertNotAfter.Equal(notAfterBad) {
		t.Errorf("CertNotAfter = %s, want %s", res.CertNotAfter, notAfterBad)
	}
}
