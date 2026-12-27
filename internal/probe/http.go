// Package probe executes checks against their targets.
package probe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/eeegoloauq/lookout/internal/check"
	"github.com/eeegoloauq/lookout/internal/config"
)

const (
	// maxBody caps what a probe reads. Bodies are only ever inspected by JSON
	// paths and substring matches; a monitor must not be made to allocate a
	// gigabyte by a target that misbehaves.
	maxBody = 512 << 10
	// sampleBytes is how much of the body an alert carries.
	sampleBytes = 200
)

// HTTP probes checks of type http.
type HTTP struct {
	client *http.Client
}

// NewHTTP returns a prober using a transport tuned for monitoring rather than
// for throughput.
func NewHTTP() *HTTP {
	return NewHTTPWithClient(&http.Client{Transport: Transport()})
}

// NewHTTPWithClient returns a prober using the given client, for tests and for
// callers that need a custom transport. Per-probe deadlines come from the
// check's timeout, so the client's own Timeout is left alone.
func NewHTTPWithClient(c *http.Client) *HTTP {
	return &HTTP{client: c}
}

// Transport is the probe transport. Keep-alives are disabled on purpose: a
// reused connection skips DNS resolution, the TCP handshake and the TLS
// handshake, so every probe after the first would silently stop covering the
// layers the check is supposed to cover — and the certificate expiry that a
// later release reads out of the handshake would never be observed again.
func Transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	// Probes ignore HTTP_PROXY and friends. The set of hosts lookout talks to
	// is closed and explicit; an inherited proxy variable would
	// silently reroute every probe and make a green check meaningless.
	t.Proxy = nil
	return t
}

// Probe runs one HTTP check. It never returns an error: a failed probe is a
// result, not an exception.
func (p *HTTP) Probe(ctx context.Context, c config.Check) check.Result {
	res := check.Result{Name: c.Name, At: time.Now()}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, c.Method, c.URL, nil)
	if err != nil {
		res.Outcome = check.OutcomeDown
		res.Err = "request could not be built: " + redact(err)
		res.Duration = time.Since(res.At)
		return res
	}
	for name, value := range c.Headers {
		req.Header.Set(name, value)
	}

	client, slot, closeIdle := p.clientFor(req)
	if closeIdle != nil {
		defer closeIdle()
	}
	// The address is taken from the connection rather than resolved again:
	// a second lookup could answer differently from the one that was used.
	var remote string
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				remote = info.Conn.RemoteAddr().String()
			}
		},
	}))
	start := time.Now()
	resp, err := client.Do(req)
	res.RemoteAddr = remote
	if slot != nil {
		if cert := slot.get(); cert != nil {
			res.CertNotAfter = cert.NotAfter.UTC()
		}
	}
	if err != nil {
		res.Duration = time.Since(start)
		res.Outcome = check.OutcomeDown
		res.Err = transportError(err, c.Timeout)
		return res
	}
	res.RemoteAddr = remote
	defer resp.Body.Close()
	if res.CertNotAfter.IsZero() && resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		res.CertNotAfter = resp.TLS.PeerCertificates[0].NotAfter.UTC()
	}

	limited := io.LimitReader(resp.Body, maxBody+1)
	body, readErr := io.ReadAll(limited)
	res.Duration = time.Since(start)
	res.StatusCode = resp.StatusCode
	if readErr != nil {
		res.Outcome = check.OutcomeDown
		res.Err = "response body could not be read: " + transportError(readErr, c.Timeout)
		return res
	}

	truncated := false
	if len(body) > maxBody {
		body = body[:maxBody]
		truncated = true
	}
	res.BodySample = check.Sample(body, sampleBytes)

	outcome, failures := check.Evaluate(c.Expect, check.Response{
		StatusCode: resp.StatusCode,
		Body:       body,
		Duration:   res.Duration,
		Truncated:  truncated,
	})
	res.Outcome = outcome
	res.Failures = failures
	return res
}

// clientFor returns a client that captures the leaf certificate of an
// https handshake before verification runs. An expired or mismatched
// cert still fails the probe, but NotAfter is preserved so certificate
// expiry alerts are never silenced by a failing handshake.
func (p *HTTP) clientFor(req *http.Request) (*http.Client, *certSlot, func()) {
	if req.URL == nil || req.URL.Scheme != "https" {
		return p.client, nil, nil
	}
	base, _ := p.client.Transport.(*http.Transport)
	if base == nil {
		base = Transport()
	}
	transport := base.Clone()
	cfg := &tls.Config{}
	if transport.TLSClientConfig != nil {
		cfg = transport.TLSClientConfig.Clone()
	}
	fallbackHost := cfg.ServerName
	if fallbackHost == "" {
		fallbackHost = req.URL.Hostname()
	}
	slot := &certSlot{hopHost: fallbackHost}
	skip := cfg.InsecureSkipVerify
	roots := cfg.RootCAs
	cfg.InsecureSkipVerify = true
	cfg.VerifyPeerCertificate = nil
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("tls: peer didn't provide a certificate")
		}
		leaf := cs.PeerCertificates[0]
		slot.set(leaf)
		if skip {
			return nil
		}
		intermediates := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			intermediates.AddCert(c)
		}
		// cs.ServerName carries the per-hop SNI hostname set by net/http,
		// so cross-host HTTPS redirects verify each hop against its own
		// name. IP literals are omitted from SNI per RFC 6066, so fall
		// back to the current hop's host for IP SAN verification.
		serverName := cs.ServerName
		if serverName == "" {
			serverName = slot.host()
		}
		_, err := leaf.Verify(x509.VerifyOptions{
			DNSName:       serverName,
			Intermediates: intermediates,
			Roots:         roots,
		})
		return err
	}
	transport.TLSClientConfig = cfg
	checkRedirect := func(next *http.Request, via []*http.Request) error {
		if p.client.CheckRedirect != nil {
			if err := p.client.CheckRedirect(next, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		slot.setHost(next.URL.Hostname())
		return nil
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: checkRedirect,
		Jar:           p.client.Jar,
		Timeout:       p.client.Timeout,
	}, slot, transport.CloseIdleConnections
}

type certSlot struct {
	mu      sync.Mutex
	leaf    *x509.Certificate
	hopHost string
}

func (s *certSlot) set(c *x509.Certificate) {
	s.mu.Lock()
	s.leaf = c
	s.mu.Unlock()
}

func (s *certSlot) get() *x509.Certificate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leaf
}

func (s *certSlot) setHost(h string) {
	s.mu.Lock()
	s.hopHost = h
	s.mu.Unlock()
}

func (s *certSlot) host() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hopHost
}

// transportError turns a client error into a short, secret-free sentence.
func transportError(err error, timeout time.Duration) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out after " + timeout.String()
	case errors.Is(err, context.Canceled):
		return "probe cancelled"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "name " + dns.Name + " could not be resolved: " + dns.Err
	}
	return redact(err)
}

// redact strips credentials that Go embeds in *url.Error messages, so that a
// URL carrying a token never reaches a log line or an alert.
func redact(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		if u, perr := url.Parse(uerr.URL); perr == nil && u.User != nil {
			safe := *u
			safe.User = url.User("redacted")
			return strings.ReplaceAll(uerr.Err.Error(), uerr.URL, safe.String())
		}
		return uerr.Op + " " + uerr.URL + ": " + uerr.Err.Error()
	}
	return err.Error()
}
