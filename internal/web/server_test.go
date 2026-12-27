package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eeegoloauq/lookout/internal/check"
	"github.com/eeegoloauq/lookout/internal/config"
	"github.com/eeegoloauq/lookout/internal/history"
	"github.com/eeegoloauq/lookout/internal/monitor"
	"github.com/eeegoloauq/lookout/internal/state"
)

const twoChecks = `
checks:
  - name: Photos
    group: Services
    type: http
    url: http://photos.invalid/ping
  - name: Router
    group: Core
    type: http
    url: http://router.invalid/
    interval: 30s
    timeout: 3s
`

// localPost builds a request that looks like it came from the host
// running lookout: mutating endpoints refuse anything else.
func localPost(target, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:54321"
	return req
}

func testMonitor(t *testing.T, src string) *monitor.Monitor {
	t.Helper()
	cfg, err := config.Load("config.yaml", []byte(src))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	dir := t.TempDir()
	cfg.StateFile = filepath.Join(dir, "state.json")
	cfg.HistoryFile = filepath.Join(dir, "history.jsonl")
	cfg.SamplesFile = filepath.Join(dir, "samples.jsonl")
	return monitor.New(cfg, nil, monitor.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	h.ServeHTTP(rec, req)
	return rec
}

func feed(t *testing.T, m *monitor.Monitor, name string, pattern string, start time.Time, dur time.Duration, code int) {
	t.Helper()
	var c config.Check
	for _, ch := range m.Config().Checks {
		if ch.Name == name {
			c = ch
			break
		}
	}
	if c.Name == "" {
		t.Fatalf("no check named %q", name)
	}
	for i, r := range pattern {
		outcome := check.OutcomeUp
		status := code
		if r == 'D' {
			outcome = check.OutcomeDown
			if status == 0 {
				status = 500
			}
		} else if r == 'M' {
			outcome = check.OutcomeMalformed
		} else {
			status = 200
		}
		at := start.Add(time.Duration(i) * c.Interval)
		res := check.Result{Name: name, At: at, Outcome: outcome, Duration: dur, StatusCode: status}
		m.Machine().Observe(c, res)
		m.History().Record(res)
	}
}

func TestStatusAPIContract(t *testing.T) {
	m := testMonitor(t, twoChecks)
	now := time.Now()
	feed(t, m, "Photos", "UU", now.Add(-2*time.Minute), 42*time.Millisecond, 200)
	feed(t, m, "Router", "DDD", now.Add(-time.Hour), 1500*time.Millisecond, 502)

	h := New(m, "abc1234", "")
	rec := get(t, h, "/api/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}

	var doc StatusDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("json: %v\n%s", err, rec.Body.Bytes())
	}
	if doc.Version != APIVersion {
		t.Errorf("version = %d, want %d", doc.Version, APIVersion)
	}
	if doc.Build != "abc1234" {
		t.Errorf("build = %q", doc.Build)
	}
	if len(doc.Checks) != 2 {
		t.Fatalf("checks = %d, want 2", len(doc.Checks))
	}

	photos, router := doc.Checks[0], doc.Checks[1]
	if photos.Name != "Photos" || photos.Group != "Services" || photos.Type != "http" {
		t.Errorf("photos identity = %+v", photos)
	}
	if photos.Status != "up" || photos.Unstable {
		t.Errorf("photos state = %s unstable=%v", photos.Status, photos.Unstable)
	}
	if photos.LastProbe == nil || photos.LastProbe.Outcome != "up" || photos.LastProbe.DurationMS != 42 {
		t.Errorf("photos last_probe = %+v", photos.LastProbe)
	}
	if photos.Uptime24h == nil || photos.Uptime24h.Samples != 2 || photos.Uptime24h.Ratio != 1 {
		t.Errorf("photos uptime = %+v", photos.Uptime24h)
	}
	if photos.Incident != nil {
		t.Errorf("photos must not have an incident: %+v", photos.Incident)
	}

	if router.Status != "down" {
		t.Errorf("router status = %q", router.Status)
	}
	if router.LastProbe == nil || router.LastProbe.StatusCode != 502 {
		t.Errorf("router last_probe = %+v", router.LastProbe)
	}
	if router.Incident == nil {
		t.Fatal("router incident is null, want the current outage")
	}
	if router.Incident.DurationMS < int64((59 * time.Minute).Milliseconds()) {
		t.Errorf("incident duration_ms = %d, want about an hour", router.Incident.DurationMS)
	}
	if router.Uptime24h == nil || router.Uptime24h.Ratio != 0 {
		t.Errorf("router uptime = %+v, want 0 over the failed probes", router.Uptime24h)
	}
}

func TestStatusOmitsUptimeWhenThereAreNoSamples(t *testing.T) {
	m := testMonitor(t, twoChecks)
	h := New(m, "test", "")
	rec := get(t, h, "/api/status")
	var doc StatusDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, c := range doc.Checks {
		if c.Status != "unknown" {
			t.Errorf("%s status = %q, want unknown before any probe", c.Name, c.Status)
		}
		if c.LastProbe != nil {
			t.Errorf("%s last_probe = %+v, want null", c.Name, c.LastProbe)
		}
		if c.Uptime24h != nil {
			t.Errorf("%s uptime_24h = %+v, want null (no data, not 0%%)", c.Name, c.Uptime24h)
		}
	}
}

func TestCheckHistory(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UDU", time.Now().Add(-3*time.Minute), 10*time.Millisecond, 200)
	h := New(m, "test", "")

	rec := get(t, h, "/api/checks/Photos")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.Bytes())
	}
	var doc HistoryDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != APIVersion || doc.Name != "Photos" || doc.Group != "Services" {
		t.Errorf("header = %+v", doc)
	}
	if len(doc.Points) != 3 {
		t.Fatalf("points = %d, want 3", len(doc.Points))
	}
	if !doc.Points[0].OK || doc.Points[1].OK || !doc.Points[2].OK {
		t.Errorf("ok flags = %v, %v, %v", doc.Points[0].OK, doc.Points[1].OK, doc.Points[2].OK)
	}
	if doc.Points[1].Outcome != "down" {
		t.Errorf("point[1].outcome = %q", doc.Points[1].Outcome)
	}

	missing := get(t, h, "/api/checks/DoesNotExist")
	if missing.Code != http.StatusNotFound {
		t.Errorf("missing check: %d, want 404", missing.Code)
	}
}

func TestAPIDoesNotLeakSecrets(t *testing.T) {
	const src = `
checks:
  - name: Private
    group: Services
    type: http
    url: https://user:super-secret-password@private.invalid/v1
    headers:
      Authorization: "Bearer super-secret-header-value"
      X-Token: "another-secret-token"
`
	m := testMonitor(t, src)
	feed(t, m, "Private", "U", time.Now(), 5*time.Millisecond, 200)
	h := New(m, "test", "")

	leaks := []string{
		"super-secret-password",
		"super-secret-header-value",
		"another-secret-token",
		"Bearer super-secret",
		"user:super-secret",
	}
	paths := []string{"/api/status", "/api/checks/Private", "/", "/metrics", "/healthz"}
	for _, path := range paths {
		rec := get(t, h, path)
		body := rec.Body.String()
		for _, leak := range leaks {
			if strings.Contains(body, leak) {
				t.Errorf("%s leaked %q:\n%s", path, leak, body)
			}
		}
		if strings.Contains(body, "Authorization") && path != "/" {
			// The page CSS/HTML must not mention it either; skip only if
			// a future copy change uses the word. Headers themselves
			// must never be serialized.
			if strings.Contains(body, `"Authorization"`) || strings.Contains(body, "Bearer ") {
				t.Errorf("%s serialized an authorization header: %s", path, body)
			}
		}
	}

	status := get(t, h, "/api/status")
	var doc StatusDocument
	if err := json.Unmarshal(status.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Checks) != 1 {
		t.Fatal(doc.Checks)
	}
	u := doc.Checks[0].URL
	if !strings.Contains(u, "xxxxx") {
		t.Errorf("url = %q, want userinfo masked", u)
	}
	if !strings.Contains(u, "private.invalid") {
		t.Errorf("url = %q, want the host to remain so the check is identifiable", u)
	}

	// Metrics must not carry the target URL at all: a label is a leak
	// surface even after masking.
	metrics := get(t, h, "/metrics").Body.String()
	if strings.Contains(metrics, "private.invalid") {
		t.Errorf("metrics include the target host:\n%s", metrics)
	}
}

func TestMetricsCanonicalNames(t *testing.T) {
	m := testMonitor(t, twoChecks)
	now := time.Now()
	feed(t, m, "Photos", "UU", now.Add(-time.Minute), 42*time.Millisecond, 200)
	feed(t, m, "Router", "DDD", now.Add(-time.Hour), time.Second, 500)

	body := get(t, New(m, "test", ""), "/metrics").Body.String()
	for _, want := range []string{
		"# TYPE lookout_up gauge",
		"# TYPE lookout_probe_success gauge",
		"# TYPE lookout_probe_duration_seconds gauge",
		"# TYPE lookout_uptime_ratio gauge",
		"# TYPE lookout_undelivered_alert_age_seconds gauge",
		`lookout_up{check="Photos",group="Services"} 1`,
		`lookout_up{check="Router",group="Core"} 0`,
		`lookout_probe_success{check="Photos",group="Services"} 1`,
		`lookout_probe_success{check="Router",group="Core"} 0`,
		`lookout_probe_duration_seconds{check="Photos",group="Services"} 0.042`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q\n%s", want, body)
		}
	}
	for _, leak := range []string{
		"probe_ssl_earliest_cert_expiry",
	} {
		if strings.Contains(body, leak) {
			t.Errorf("metrics contain %q", leak)
		}
	}
	// No certificate or domain has been observed on these HTTP checks,
	// so the gauges must be absent — 0 would page as "expired".
	if strings.Contains(body, "lookout_cert_days_left{") {
		t.Errorf("cert gauge present without a certificate:\n%s", body)
	}
	if strings.Contains(body, "lookout_domain_days_left{") {
		t.Errorf("domain gauge present without a registry lookup:\n%s", body)
	}
}

func TestStatusAndMetricsExposeExpiry(t *testing.T) {
	const src = `
checks:
  - name: Photos
    group: Services
    type: http
    url: https://photos.invalid/
  - name: Registration
    group: Public
    type: domain
    domain: service.example
`
	m := testMonitor(t, src)
	now := time.Now()
	httpCheck := m.Config().Checks[0]
	domCheck := m.Config().Checks[1]
	notAfter := now.Add(14 * 24 * time.Hour)
	expires := now.Add(45 * 24 * time.Hour)
	m.Machine().Observe(httpCheck, check.Result{
		Name: httpCheck.Name, At: now, Outcome: check.OutcomeUp, Duration: time.Millisecond, StatusCode: 200,
		CertNotAfter: notAfter,
	})
	m.History().Record(check.Result{Name: httpCheck.Name, At: now, Outcome: check.OutcomeUp, Duration: time.Millisecond})
	m.Machine().Observe(domCheck, check.Result{
		Name: domCheck.Name, At: now, Outcome: check.OutcomeUp,
		DomainExpiresAt: expires, DomainSource: "rdap",
	})

	h := New(m, "test", "")
	var doc StatusDocument
	if err := json.Unmarshal(get(t, h, "/api/status").Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Checks[0].CertDaysLeft == nil || *doc.Checks[0].CertDaysLeft < 13 || *doc.Checks[0].CertDaysLeft > 14 {
		t.Errorf("cert_days_left = %v", doc.Checks[0].CertDaysLeft)
	}
	if doc.Checks[1].DomainDaysLeft == nil || *doc.Checks[1].DomainDaysLeft < 44 || *doc.Checks[1].DomainDaysLeft > 45 {
		t.Errorf("domain_days_left = %v", doc.Checks[1].DomainDaysLeft)
	}

	body := get(t, h, "/metrics").Body.String()
	if !strings.Contains(body, `lookout_cert_days_left{check="Photos",group="Services"}`) {
		t.Errorf("metrics missing cert gauge:\n%s", body)
	}
	if !strings.Contains(body, `lookout_domain_days_left{check="Registration",group="Public"}`) {
		t.Errorf("metrics missing domain gauge:\n%s", body)
	}

	// A certificate expiry lives in the HTTP row's detail panel, spelled
	// out; a registration is the domain row's headline number.
	page := get(t, h, "/").Body.String()
	// The days are set in their own box so a group of domains lines up, so
	// the headline is "expires" and "44 days" with markup between them.
	if !strings.Contains(page, "certificate in ") ||
		!strings.Contains(page, "expires <span class=\"daysleft\">44 days</span>") {
		t.Errorf("status page missing expiry:\n%s", page)
	}
}

func TestMetricsOmitUnknownAndEmptyUptime(t *testing.T) {
	m := testMonitor(t, twoChecks)
	body := get(t, New(m, "test", ""), "/metrics").Body.String()
	if strings.Contains(body, `lookout_up{`) {
		t.Errorf("lookout_up must be absent while state is unknown:\n%s", body)
	}
	if strings.Contains(body, "lookout_uptime_ratio{") {
		t.Errorf("lookout_uptime_ratio must be absent with no samples:\n%s", body)
	}
	if !strings.Contains(body, "lookout_undelivered_alerts 0") {
		t.Errorf("outbox depth missing:\n%s", body)
	}
}

func TestHealthzOKByDefault(t *testing.T) {
	m := testMonitor(t, twoChecks)
	rec := get(t, New(m, "test", ""), "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.Bytes())
	}
	var doc HealthDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Status != "ok" {
		t.Errorf("status = %q", doc.Status)
	}
}

func TestHealthzDegradedWhenOutboxIsStuck(t *testing.T) {
	m := testMonitor(t, twoChecks)
	box := state.Outbox{
		Attempts: degradedAfterAttempts,
		Items: []state.OutboxItem{{
			ID:       1,
			Enqueued: time.Now().Add(-2 * time.Minute),
			Event:    state.Event{Kind: state.EventDown, Check: "Photos", Alert: true},
		}},
	}
	if err := state.NewStore(m.Config().StateFile).Save(state.Snapshot{Checks: map[string]state.CheckState{}, Outbox: box}); err != nil {
		t.Fatal(err)
	}
	m.Restore()

	rec := get(t, New(m, "test", ""), "/healthz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: %s", rec.Code, rec.Body.Bytes())
	}
	var doc HealthDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Status != "degraded" {
		t.Errorf("status = %q", doc.Status)
	}
	if !strings.Contains(doc.Reason, "failed") {
		t.Errorf("reason = %q", doc.Reason)
	}

	page := get(t, New(m, "test", ""), "/")
	if !strings.Contains(page.Body.String(), "cannot notify") {
		t.Errorf("status page must show a stuck outbox, got:\n%s", page.Body.String())
	}
}

func TestHealthzStaysOKDuringTheBatchWindow(t *testing.T) {
	m := testMonitor(t, twoChecks)
	box := state.Outbox{
		Attempts: 0,
		Items: []state.OutboxItem{{
			ID:       1,
			Enqueued: time.Now(),
			Event:    state.Event{Kind: state.EventDown, Check: "Photos", Alert: true},
		}},
	}
	if err := state.NewStore(m.Config().StateFile).Save(state.Snapshot{Checks: map[string]state.CheckState{}, Outbox: box}); err != nil {
		t.Fatal(err)
	}
	m.Restore()
	rec := get(t, New(m, "test", ""), "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("queued but not yet retried must not look sick: %d %s", rec.Code, rec.Body.Bytes())
	}
}

type failNotifier struct{ err error }

func (f failNotifier) Notify(context.Context, string) error { return f.err }

type errString string

func (e errString) Error() string { return string(e) }

type scriptedProber struct {
	outcome check.Outcome
}

func (s scriptedProber) Probe(_ context.Context, c config.Check) check.Result {
	code := 200
	if s.outcome.Failed() {
		code = 500
	}
	return check.Result{Name: c.Name, At: time.Now(), Outcome: s.outcome, StatusCode: code, Duration: time.Millisecond}
}

func TestHealthzDegradedAfterFailedDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, err := config.Load("config.yaml", []byte(`
alerting:
  batch_window: 45s
checks:
  - name: Photos
    group: Services
    type: http
    url: http://photos.invalid
`))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		cfg.StateFile = filepath.Join(dir, "state.json")
		cfg.HistoryFile = filepath.Join(dir, "history.jsonl")
		cfg.SamplesFile = filepath.Join(dir, "samples.jsonl")
		m := monitor.New(cfg, scriptedProber{outcome: check.OutcomeDown},
			monitor.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
			monitor.WithNotifier(failNotifier{err: errString("telegram unreachable")}),
		)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- m.Run(ctx) }()
		time.Sleep(10 * time.Minute)
		rec := get(t, New(m, "test", ""), "/healthz")
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("after a stuck channel: %d %s", rec.Code, rec.Body.Bytes())
		}
		if !strings.Contains(rec.Body.String(), `"degraded"`) {
			t.Errorf("body = %s", rec.Body.Bytes())
		}
		if n := len(m.Outbox().Items); n == 0 {
			t.Fatal("outbox is empty; the alert was lost rather than held")
		}
	})
}

func TestStatusPageIsSelfContained(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	feed(t, m, "Router", "DDD", time.Now().Add(-time.Hour), time.Second, 500)
	rec := get(t, New(m, "test", ""), "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`class="row`,
		"Photos",
		"Router",
		"UP",
		"DOWN",
		"prefers-color-scheme: dark",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	// The page must fetch nothing and load nothing. It carries exactly one
	// inline script — a timer that skips a reload while a row is open — and
	// that script must never grow into a client: no fetching, no DOM
	// building, no module of any kind.
	if n := strings.Count(body, "<script"); n != 1 {
		t.Errorf("page has %d scripts, it is allowed exactly one", n)
	}
	for _, forbidden := range []string{
		"fetch(",
		"XMLHttpRequest",
		"import ",
		"innerHTML",
		"<img",
		"<iframe",
		"<link",
		"src=",
		"@import",
		"url(",
		"cdn.",
		"fonts.googleapis",
		"fonts.gstatic",
		"font-awesome",
	} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Errorf("page must not pull %q (no JS, no external assets)", forbidden)
		}
	}
}

func TestMuteAPIAndStatusVisibility(t *testing.T) {
	m := testMonitor(t, twoChecks)
	h := New(m, "test", "")

	body := strings.NewReader(`{"for":"30m","group":"Services"}`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/mute", body)
	req.RemoteAddr = "127.0.0.1:54321"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("mute: %d %s", rec.Code, rec.Body.Bytes())
	}
	var mr MuteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &mr); err != nil {
		t.Fatal(err)
	}
	if !mr.OK || mr.Until == nil {
		t.Fatalf("mute response = %+v", mr)
	}

	docRec := get(t, h, "/api/status")
	var doc StatusDocument
	if err := json.Unmarshal(docRec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Mutes) != 1 || doc.Mutes[0].Group != "Services" {
		t.Fatalf("mutes = %+v", doc.Mutes)
	}
	var photos, router CheckStatus
	for _, c := range doc.Checks {
		switch c.Name {
		case "Photos":
			photos = c
		case "Router":
			router = c
		}
	}
	if !photos.Muted {
		t.Error("Photos is in Services and must show muted")
	}
	if router.Muted {
		t.Error("Router is in Core and must not be muted")
	}

	page := get(t, h, "/").Body.String()
	if !strings.Contains(page, "Alerts muted") || !strings.Contains(page, `class="tag">muted`) {
		t.Errorf("status page must show the mute, got:\n%s", page)
	}
	metrics := get(t, h, "/metrics").Body.String()
	if !strings.Contains(metrics, `lookout_muted{check="Photos",group="Services"} 1`) {
		t.Errorf("metrics missing muted gauge:\n%s", metrics)
	}

	un := httptest.NewRecorder()
	h.ServeHTTP(un, localPost("/api/unmute", `{"group":"Services"}`))
	if un.Code != http.StatusOK {
		t.Fatalf("unmute: %d %s", un.Code, un.Body.Bytes())
	}
	var doc2 StatusDocument
	if err := json.Unmarshal(get(t, h, "/api/status").Body.Bytes(), &doc2); err != nil {
		t.Fatal(err)
	}
	if len(doc2.Mutes) != 0 {
		t.Errorf("mutes after unmute = %+v", doc2.Mutes)
	}
}

func TestMuteRejectsBadDuration(t *testing.T) {
	h := New(testMonitor(t, twoChecks), "test", "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, localPost("/api/mute", `{"for":"nope"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestMuteAndUnmuteRejectOversizedBody(t *testing.T) {
	h := New(testMonitor(t, twoChecks), "test", "")
	big := `{"for":"30m","check":"` + strings.Repeat("a", 5<<10) + `"}`
	for _, path := range []string{"/api/mute", "/api/unmute"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, localPost(path, big))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s oversized body = %d, want %d", path, rec.Code, http.StatusRequestEntityTooLarge)
		}
	}
}

func TestUnknownPathIs404(t *testing.T) {
	rec := get(t, New(testMonitor(t, twoChecks), "test", ""), "/nope")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status %d", rec.Code)
	}
}

func TestFaviconIsSilent(t *testing.T) {
	rec := get(t, New(testMonitor(t, twoChecks), "test", ""), "/favicon.ico")
	if rec.Code != http.StatusNoContent {
		t.Errorf("status %d, want 204 so a browser tab does not log a 404", rec.Code)
	}
}

// Reading the status is open to anyone who can reach the port; silencing
// the monitor is not. The read-only surface is routinely bound to a LAN
// address so a browser can open the page, and that must not hand every
// host on the network a mute switch.
func TestMutingIsRefusedFromTheNetwork(t *testing.T) {
	h := New(testMonitor(t, twoChecks), "test", "")
	for _, path := range []string{"/api/mute", "/api/unmute"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"for":"30m"}`))
		req.RemoteAddr = "192.0.2.10:54321"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s from a remote address = %d, want %d", path, rec.Code, http.StatusForbidden)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/mute", strings.NewReader(`{"for":"30m"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("mute from loopback = %d, want %d", rec.Code, http.StatusOK)
	}
}

// The group is a heading with air around it, not a column repeated on every
// row: the eye should find "Services" once, not twenty-five times.
func TestPageGroupsAreHeadings(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	feed(t, m, "Router", "UU", time.Now(), 20*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	for _, want := range []string{`scope="colgroup">Services`, `scope="colgroup">Core`} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing group heading %q", want)
		}
	}
	if strings.Contains(body, ">group<") {
		t.Error("the group column is supposed to be gone")
	}
	// Two checks, two groups: each heading carries its own tally.
	if n := strings.Count(body, "1 up"); n < 2 {
		t.Errorf("group headings missing their counts:\n%s", body)
	}
}

// A red row has to answer "why" without anyone opening a log: the row opens
// into the target, the last failure, uptime, response times and a 24h bar.
func TestPageRowOpensIntoDetail(t *testing.T) {
	m := testMonitor(t, twoChecks)
	now := time.Now()
	feed(t, m, "Router", "DDD", now.Add(-30*time.Minute), 1500*time.Millisecond, 502)
	body := get(t, New(m, "test", ""), "/").Body.String()
	for _, want := range []string{
		`<label for="t-c-`,
		"watching",
		"down since",
		"last failure",
		"uptime",
		"response",
		`<div class="bar"`,
		"24h ago",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("detail panel missing %q:\n%s", want, body)
		}
	}
	// How long it has been down belongs next to the word DOWN, not in a
	// column that is empty on every healthy row.
	if !strings.Contains(body, "for 30m") {
		t.Errorf("outage duration missing from the row:\n%s", body)
	}
}

func TestTimelineMarksTheFailedSlots(t *testing.T) {
	now := time.Now()
	var points []history.Point
	for i := range 48 {
		at := now.Add(-history.Retention).Add(time.Duration(i) * 30 * time.Minute)
		outcome := check.OutcomeUp
		if i == 10 {
			outcome = check.OutcomeDown
		}
		points = append(points, history.Point{At: at, Outcome: outcome, Duration: 10 * time.Millisecond})
	}
	buckets := timeline(points, now, time.Minute)
	if len(buckets) != timelineBuckets {
		t.Fatalf("got %d buckets, want %d", len(buckets), timelineBuckets)
	}
	bad := 0
	for _, b := range buckets {
		if b.Class == "b" {
			bad++
		}
	}
	if bad != 1 {
		t.Errorf("got %d failed slots, want exactly the one that failed", bad)
	}
}

// The median says what normal feels like; p95 and the worst sample say what
// the tail costs. A single average would hide both.
func TestLatencyPercentiles(t *testing.T) {
	now := time.Now()
	var points []history.Point
	for i := 1; i <= 100; i++ {
		points = append(points, history.Point{
			At: now, Outcome: check.OutcomeUp, Duration: time.Duration(i) * time.Millisecond,
		})
	}
	// A probe that never got an answer would contribute the timeout, which
	// describes the configuration and not the service.
	points = append(points, history.Point{At: now, Outcome: check.OutcomeUnknown, Duration: 30 * time.Second})
	got := latency(points)
	if got == nil {
		t.Fatal("no latency view")
	}
	if got.P50MS != 50 || got.P95MS != 95 || got.MaxMS != 100 || got.Samples != 100 {
		t.Errorf("latency = %+v, want p50 50, p95 95, max 100 over 100 samples", got)
	}
	if latency(nil) != nil {
		t.Error("no samples must produce no view, not zeros")
	}
}

// Why it broke outlives the outage: the answer is still there after the
// check recovers, which is when someone usually gets around to asking.
func TestLastFailureSurvivesRecovery(t *testing.T) {
	m := testMonitor(t, twoChecks)
	now := time.Now()
	feed(t, m, "Photos", "DDDUU", now.Add(-10*time.Minute), 20*time.Millisecond, 503)

	var doc StatusDocument
	if err := json.Unmarshal(get(t, New(m, "test", ""), "/api/status").Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, c := range doc.Checks {
		if c.Name != "Photos" {
			continue
		}
		if c.Status != string(state.StatusUp) {
			t.Fatalf("Photos = %q, expected it to have recovered", c.Status)
		}
		if c.LastFailure == nil {
			t.Fatal("the last failure is gone the moment it recovers")
		}
		if !strings.Contains(c.LastFailure.Reason, "503") {
			t.Errorf("last failure reason = %q, want the status it answered with", c.LastFailure.Reason)
		}
		return
	}
	t.Fatal("Photos missing from the status document")
}

// Three right-hand columns of bare numbers need saying what they are once,
// and a column heading is only a heading to a screen reader if the markup
// says so: a div that looks like a table announces a row as a run of values
// with nothing tying them to their labels.
func TestPageLabelsItsColumns(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	for _, want := range []string{
		"<table", "<thead>", "<caption",
		`scope="col" class="c-nm">check<`,
		`scope="col" class="c-up">uptime<`,
		`scope="col" class="c-ago">checked<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("column header missing %q", want)
		}
	}
	if strings.Contains(body, `role="table"`) || strings.Contains(body, `role="cell"`) {
		t.Error("table semantics are the browser's job, not ARIA's")
	}
}

// The target of a check is the first thing anyone opens when its row goes
// red; retyping it from a status page is silly.
func TestPageLinksTheTarget(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, `<a href="http://photos.invalid/ping" rel="noreferrer noopener"`) {
		t.Errorf("target is not a link:\n%s", body)
	}
}

func TestPageShowsTheOutageLog(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UUDDDUU", time.Now().Add(-3*time.Hour), 20*time.Millisecond, 503)
	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, ">outages<") {
		t.Errorf("no outage log on the page:\n%s", body)
	}
	if !strings.Contains(body, "HTTP 503") {
		t.Errorf("the logged outage lost its reason:\n%s", body)
	}
}

// Machine-readable output stays UTC; the board shows the time on the wall
// of whoever is reading it, and says which wall that is.
func TestPageClockFollowsTheConfiguredZone(t *testing.T) {
	m := testMonitor(t, "timezone: Europe/Moscow\n"+twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, "MSK") {
		t.Errorf("page does not name the zone it is showing:\n%s", body)
	}
	var doc StatusDocument
	if err := json.Unmarshal(get(t, New(m, "test", ""), "/api/status").Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.GeneratedAt.Location() != time.UTC {
		t.Errorf("the API drifted off UTC: %s", doc.GeneratedAt)
	}
}

// The newest half hour is the one someone is staring at. Anchoring the bar
// at a truncated start pushed it past the end of the array, so the failure
// that just happened was the single thing the bar did not draw.
func TestTimelineShowsTheNewestFailure(t *testing.T) {
	now := time.Now()
	var points []history.Point
	for i := 1440; i > 0; i-- {
		at := now.Add(-time.Duration(i) * time.Minute)
		outcome := check.OutcomeUp
		if i <= 5 {
			outcome = check.OutcomeDown
		}
		points = append(points, history.Point{At: at, Outcome: outcome, Duration: 10 * time.Millisecond})
	}
	buckets := timeline(points, now, time.Minute)
	if last := buckets[len(buckets)-1]; last.Class != "b" && last.Class != "p" {
		t.Errorf("the last slot is %q, but the last five minutes failed", last.Class)
	}
}

// A registration is not "up 99.9% of the day with a 48ms response": it is a
// name that runs out on a date. Showing it in the same columns as an HTTP
// check is what made a domain row look like a duplicate of the site row.
func TestDomainRowShowsExpiryInsteadOfLatency(t *testing.T) {
	const src = `
checks:
  - name: Website
    group: Public Sites
    type: http
    url: https://site.invalid
  - name: site.invalid
    group: Domains
    type: domain
    domain: site.invalid
    interval: 24h
    success_threshold: 1
`
	m := testMonitor(t, src)
	now := time.Now()
	var c config.Check
	for _, ch := range m.Config().Checks {
		if ch.Type == config.TypeDomain {
			c = ch
		}
	}
	res := check.Result{
		Name: c.Name, At: now, Outcome: check.OutcomeUp, Duration: 180 * time.Millisecond,
		DomainExpiresAt: now.Add(11*24*time.Hour + time.Hour), DomainState: "REGISTERED, DELEGATED", DomainSource: "rdap",
	}
	m.Machine().Observe(c, res)
	m.History().Record(res)

	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, "expires <span class=\"daysleft\">11 days</span>") {
		t.Errorf("domain row does not lead with the expiry:\n%s", body)
	}
	// The box is what lines the dates of a Domains group up; without the
	// rule the markup is there and the column is ragged again.
	if !strings.Contains(body, ".daysleft {") || !strings.Contains(body, "min-width: 12ch") {
		t.Error("the stylesheet lost the fixed box the days are set in")
	}
	if !strings.Contains(body, `<a href="https://site.invalid"`) {
		t.Errorf("domain row has no link to the name it watches:\n%s", body)
	}
	if !strings.Contains(body, "REGISTERED, DELEGATED (rdap)") {
		t.Errorf("domain row lost the registry state:\n%s", body)
	}
	// One sample a day cannot fill a bar of half-hour slots; drawing 47
	// empty ones would only suggest an outage that never happened.
	rows := strings.Split(body, `<div class="row`)
	for _, row := range rows {
		if strings.Contains(row, `class="nm">site.invalid<`) && strings.Contains(row, `class="bar"`) {
			t.Error("a daily check should not get a 24-hour bar")
		}
	}
}

// Every slot carries its numbers, not only the failing ones: "was it slow
// at four in the morning" is a question about the green part of the bar.
// A healthy slot leads with latency, because a count of successes over a
// green tick only repeats what the colour already said.
func TestTimelineSlotsCarryTheirNumbers(t *testing.T) {
	now := time.Now()
	var points []history.Point
	for i := 60; i > 0; i-- {
		points = append(points, history.Point{
			At: now.Add(-time.Duration(i) * time.Minute), Outcome: check.OutcomeUp,
			Duration: 62 * time.Millisecond,
		})
	}
	buckets := timeline(points, now, time.Minute)
	last := buckets[len(buckets)-1]
	if !strings.Contains(last.Title, "typical 62ms") {
		t.Errorf("healthy slot has no tooltip: %q", last.Title)
	}
	if strings.Contains(last.Title, " ok") {
		t.Errorf("healthy slot counts its successes at the reader: %q", last.Title)
	}
}

// A half hour with a third of its probes missing is not a healthy half
// hour: it is lookout admitting it was not looking. Drawing it green is
// the one thing the bar must not do.
func TestTimelineShowsProbesThatNeverRan(t *testing.T) {
	now := time.Now()
	var points []history.Point
	// An hour of history before the thin slot, so the slot is short
	// against a record that reaches past it and not against its own start.
	for i := 90; i > 30; i-- {
		points = append(points, history.Point{
			At: now.Add(-time.Duration(i) * time.Minute), Outcome: check.OutcomeUp,
			Duration: 5 * time.Millisecond,
		})
	}
	// Ten probes where thirty were due.
	for i := 10; i > 0; i-- {
		points = append(points, history.Point{
			At: now.Add(-time.Duration(i) * time.Minute), Outcome: check.OutcomeUp,
			Duration: 5 * time.Millisecond,
		})
	}
	buckets := timeline(points, now, time.Minute)
	last := buckets[len(buckets)-1]
	if last.Class != "g" {
		t.Errorf("slot class = %q, want the gap class", last.Class)
	}
	if !strings.Contains(last.Title, "of 30 probes ran") {
		t.Errorf("tooltip = %q", last.Title)
	}
	if got := barSummary(buckets); !strings.Contains(got, "probes missing") {
		t.Errorf("bar summary = %q", got)
	}
}

// The oldest slot on the bar is half covered by the record on a monitor
// that has not been up for a full day, and on every monitor once a restart
// has pushed a few off-beat probes through a full ring. Both are the edge
// of what lookout knows, not a half hour it slept through, and marking
// them grey puts a permanent fault on a bar that has none.
func TestTimelineDoesNotCallTheStartOfTheRecordAGap(t *testing.T) {
	now := time.Now()
	slot := history.Retention / timelineBuckets
	start := now.Add(-history.Retention).Add(slot / 2)
	var points []history.Point
	for at := start; at.Before(now); at = at.Add(time.Minute) {
		points = append(points, history.Point{
			At: at, Outcome: check.OutcomeUp, Duration: 5 * time.Millisecond,
		})
	}
	buckets := timeline(points, now, time.Minute)
	if buckets[0].Class != "o" {
		t.Errorf("oldest slot class = %q, want the healthy class: %q", buckets[0].Class, buckets[0].Title)
	}
	if strings.Contains(buckets[0].Title, "probes ran") {
		t.Errorf("oldest slot counts probes against a full slot: %q", buckets[0].Title)
	}
}

// Every clock on the page is in the operator's timezone. A tooltip that
// labels a slot in local time and then times the worst probe inside it in
// UTC reads as a probe from a different afternoon.
func TestTimelineTooltipClocksMatchTheSlot(t *testing.T) {
	loc := time.FixedZone("MSK", 3*60*60)
	now := time.Date(2026, 8, 25, 21, 30, 0, 0, loc)
	var points []history.Point
	for i := 20; i > 0; i-- {
		out, dur := check.OutcomeUp, 5*time.Millisecond
		if i == 5 {
			out, dur = check.OutcomeDown, 900*time.Millisecond
		}
		points = append(points, history.Point{
			At: now.Add(-time.Duration(i) * time.Minute).UTC(), Outcome: out, Duration: dur,
		})
	}
	last := timeline(points, now, time.Minute)[timelineBuckets-1]
	if !strings.Contains(last.Title, "21:00–21:30") {
		t.Fatalf("slot label = %q", last.Title)
	}
	if !strings.Contains(last.Title, "failing 21:25") {
		t.Errorf("failure clock is not the slot's clock: %q", last.Title)
	}
}

// The bar is forty-eight rectangles with mouse-only tooltips. Everything
// it knows has to be sayable in one line, or a phone gets nothing.
func TestBarSummarySaysWhatTheBarShows(t *testing.T) {
	now := time.Now()
	var points []history.Point
	for i := 1440; i > 0; i-- {
		out := check.OutcomeUp
		if i > 700 && i < 720 {
			out = check.OutcomeDown
		}
		points = append(points, history.Point{
			At: now.Add(-time.Duration(i) * time.Minute), Outcome: out, Duration: time.Millisecond,
		})
	}
	got := barSummary(timeline(points, now, time.Minute))
	if !strings.Contains(got, "failures in 1 of 48 half-hours") {
		t.Errorf("summary = %q", got)
	}
}

// A registration with three days left is not an outage, but leaving it
// plain green until the day it dies is how a domain gets lost.
func TestExpiryUrgencyColoursTheDate(t *testing.T) {
	for _, tc := range []struct {
		days int
		want string
	}{{60, ""}, {14, "soon"}, {4, "soon"}, {3, "bad"}, {-1, "bad"}} {
		d := tc.days
		if got := expiryUrgency(&d); got != tc.want {
			t.Errorf("%d days left = %q, want %q", tc.days, got, tc.want)
		}
	}
	if expiryUrgency(nil) != "" {
		t.Error("an unknown expiry must not be coloured")
	}
}

// A site that answers 200 every minute still dies on the day its
// registration lapses. One `type: domain` check for the name is all the
// wiring there is: every check whose URL lives under that name picks it up.
func TestSiteBorrowsItsDomainExpiry(t *testing.T) {
	const src = `
checks:
  - name: Site
    group: Public Sites
    type: http
    url: https://shop.example.invalid/health
  - name: Other
    group: Public Sites
    type: http
    url: https://elsewhere.invalid/
  - name: example.invalid
    group: Domains
    type: domain
    domain: example.invalid
    interval: 24h
    success_threshold: 1
`
	m := testMonitor(t, src)
	now := time.Now()
	for _, c := range m.Config().Checks {
		if c.Type != config.TypeDomain {
			continue
		}
		m.Machine().Observe(c, check.Result{
			Name: c.Name, At: now, Outcome: check.OutcomeUp,
			DomainExpiresAt: now.Add(11*24*time.Hour + time.Hour), DomainState: "REGISTERED, DELEGATED",
		})
	}

	var doc StatusDocument
	if err := json.Unmarshal(get(t, New(m, "test", ""), "/api/status").Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byName := map[string]CheckStatus{}
	for _, c := range doc.Checks {
		byName[c.Name] = c
	}
	if r := byName["Site"].Registration; r == nil || r.DaysLeft != 11 || r.Name != "example.invalid" {
		t.Fatalf("subdomain did not inherit the registration: %+v", byName["Site"].Registration)
	}
	if byName["Other"].Registration != nil {
		t.Error("an unrelated host borrowed someone else's registration")
	}

	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, "domain 11d") {
		t.Errorf("site row carries no warning that its name is running out:\n%s", body)
	}
	if !strings.Contains(body, "registration 11 days") {
		t.Errorf("site panel does not say when the name expires:\n%s", body)
	}
}

// The badge is silent while there is nothing to do about it: a badge that
// is always on the row is furniture, and furniture is not read.
func TestRegistrationBadgeIsQuietUntilItMatters(t *testing.T) {
	no := false
	for _, tc := range []struct {
		days  int
		want  string
		class string
	}{{300, "", ""}, {15, "", ""}, {14, "domain 14d", "soon"}, {2, "domain 2d", "bad"}, {-1, "domain expired", "bad"}} {
		got, class := registrationBadge(CheckStatus{Registration: &RegistrationView{DaysLeft: tc.days}})
		if got != tc.want || class != tc.class {
			t.Errorf("%d days = %q/%q, want %q/%q", tc.days, got, class, tc.want, tc.class)
		}
	}
	// A name that lost its delegation is switched off today, whatever the
	// paid-till date says.
	got, class := registrationBadge(CheckStatus{Registration: &RegistrationView{DaysLeft: 300, Delegated: &no}})
	if got != "not delegated" || class != "bad" {
		t.Errorf("undelegated name = %q/%q", got, class)
	}
}

func TestFailedSlotTooltipSaysWhenAndHowBad(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	var points []history.Point
	for i := 30; i > 0; i-- {
		at := now.Add(-time.Duration(i) * time.Minute)
		p := history.Point{At: at, Outcome: check.OutcomeUp, Duration: 60 * time.Millisecond}
		if i == 8 || i == 7 {
			p.Outcome, p.Duration = check.OutcomeDown, 5*time.Second
		}
		points = append(points, p)
	}
	buckets := timeline(points, now, time.Minute)
	last := buckets[len(buckets)-1]
	for _, want := range []string{"2 of ", "failed", "failing ", "worst 5.0s at "} {
		if !strings.Contains(last.Title, want) {
			t.Errorf("tooltip %q missing %q", last.Title, want)
		}
	}
	if lines := strings.Count(last.Title, "\n"); lines < 3 {
		t.Errorf("tooltip is one line, expected the window, the count and the worst:\n%s", last.Title)
	}
}

// Two annoyances pull against each other: a board that shows stale state,
// and one that closes the panel you are reading. The row is a checkbox, so
// opening it moves nothing on the page (a URL fragment made the browser
// scroll the row to the top on every click), and the reload timer skips its
// turn while any row is open.
func TestOpenRowIsNotClosedByTheReload(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	if strings.Contains(body, "<details") || strings.Contains(body, ":target") {
		t.Error("expansion still moves the page or closes on reload")
	}
	for _, want := range []string{
		`<input class="toggle" type="checkbox" id="t-c-photos">`,
		`<label for="t-c-photos">`,
		".row:has(.toggle:checked) + .detail",
		`.toggle:checked`,
		"location.reload",
		"<noscript><meta http-equiv=\"refresh\"",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	// The row header is the one control. A second label pointing at the
	// same checkbox gave the row two accessible names and read as a button
	// while behaving like nothing.
	if strings.Contains(body, `class="close"`) {
		t.Error("the panel grew a second control for the same checkbox")
	}
}

// The label is the row, not the six characters of its name: a board where
// only the text opens the panel reads as broken, since the rest of the row
// looks equally clickable and does nothing. A <label> cannot wrap table
// cells, so the reach is a positioned pseudo-element and the row is its
// containing block — both halves have to be present or neither works.
// The footer names the build; when the binary knows where that build can be
// read, the name is the way there. A build with no provenance — someone
// else's tarball, a tree with local edits — prints the same text and links
// nowhere, because a link to a commit this binary is not would be a lie.
// A cell that spans every column feeds its own width back into those
// columns: the panel's longest line was widening the name column by a few
// pixels, so the board twitched sideways whenever a row was opened. The
// panel is a block sized by the table, which is what stops that.
func TestOpeningARowDoesNotMoveTheColumns(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, `<div class="panel">`) {
		t.Error("the detail panel is no longer a block of its own")
	}
	if !strings.Contains(body, "width: 0;") || !strings.Contains(body, "min-width: 100%;") {
		t.Error("the panel lost the sizing that keeps it out of the table's column widths")
	}
}

func TestFooterLinksTheBuildOnlyWhenItIsKnown(t *testing.T) {
	m := testMonitor(t, twoChecks)
	const src = "https://github.com/example/lookout/releases/tag/v9.9.9"
	body := get(t, New(m, "v9.9.9 (abc1234)", src), "/").Body.String()
	if !strings.Contains(body, `<a href="`+src+`"`) {
		t.Errorf("footer does not link the build:\n%s", body)
	}

	body = get(t, New(m, "v9.9.9 (abc1234)", ""), "/").Body.String()
	if strings.Contains(body, "releases/tag") || strings.Contains(body, "/commit/") {
		t.Error("footer invented a link for a build with no provenance")
	}
	if !strings.Contains(body, "lookout v9.9.9 (abc1234)") {
		t.Error("footer stopped naming the build")
	}
}

// The board is evidence before it is a dashboard: a value that only confirms
// the norm is dimmed, never dropped, so a screenshot and a screen reader
// still carry the number. Only the row that departs from the norm is printed
// at full strength.
func TestNormalValuesAreQuietButPresent(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", strings.Repeat("U", 20), time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()

	if !strings.Contains(body, "100.0%") {
		t.Error("a full day of uptime stopped being printed")
	}
	if !strings.Contains(body, `class="num up24 quiet"`) {
		t.Errorf("100%% uptime is printed as loudly as an outage:\n%s", body)
	}
	if !strings.Contains(body, `class="num ago quiet"`) {
		t.Error("a probe that landed on schedule is printed as loudly as a stalled one")
	}
	if !strings.Contains(body, ".num.quiet { color:") {
		t.Error("the stylesheet lost the rule that makes a confirmed norm quiet")
	}
	// Opacity here is a trap: it makes the cell a stacking context, which
	// paints it over the transparent label that makes the row clickable,
	// and the dimmed cells stop opening the row.
	if strings.Contains(body, ".num.quiet { opacity") {
		t.Error("the quiet cells are dimmed with opacity and no longer open the row")
	}
}

func TestWholeRowOpensThePanel(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	for _, want := range []string{
		".row { position: relative; }",
		".nm label::after",
		"inset: 0;",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q: the row is clickable only on the name", want)
		}
	}
}

func TestSlugsAreStableAndSafe(t *testing.T) {
	for name, want := range map[string]string{
		"Photos":             "c-photos",
		"RAG (chat backend)": "c-rag-chat-backend",
		"example.ru":         "c-example-ru",
		"Mail / DNS":         "c-mail-dns",
	} {
		if got := slug(name); got != want {
			t.Errorf("slug(%q) = %q, want %q", name, got, want)
		}
	}
}

// After a migration, "the site is up" and "the site is up on the machine I
// thought I switched off" look identical from the outside. The address the
// probe connected to is free — the connection knows it — and tells them
// apart without anyone reaching for dig.
func TestPanelShowsTheAddressItConnectedTo(t *testing.T) {
	m := testMonitor(t, twoChecks)
	now := time.Now()
	var c config.Check
	for _, ch := range m.Config().Checks {
		if ch.Name == "Photos" {
			c = ch
		}
	}
	for i := range 2 {
		m.Machine().Observe(c, check.Result{
			Name: c.Name, At: now.Add(time.Duration(i) * time.Minute), Outcome: check.OutcomeUp,
			Duration: 12 * time.Millisecond, StatusCode: 200, RemoteAddr: "203.0.113.9:443",
		})
	}
	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, "connected") || !strings.Contains(body, "203.0.113.9:443") {
		t.Errorf("panel does not say which address answered:\n%s", body)
	}
}

// With registration_group the derived names come back as their own rows —
// the same board the operator had when the domain checks were written by
// hand, without the blocks to maintain.
func TestRegistrationGroupPutsDerivedChecksOnTheBoard(t *testing.T) {
	const src = `
registration_group: Domains
checks:
  - name: Site
    group: Public Sites
    type: http
    url: https://site.example.com/
`
	m := testMonitor(t, src)
	now := time.Now()
	for _, c := range m.Config().Checks {
		if c.Type != config.TypeDomain {
			continue
		}
		m.Machine().Observe(c, check.Result{
			Name: c.Name, At: now, Outcome: check.OutcomeUp,
			DomainExpiresAt: now.Add(61*24*time.Hour + time.Hour),
		})
	}
	body := get(t, New(m, "test", ""), "/").Body.String()
	if !strings.Contains(body, `scope="colgroup">Domains`) {
		t.Errorf("registration_group did not produce a group:\n%s", body)
	}
	if !strings.Contains(body, "expires <span class=\"daysleft\">61 days</span>") {
		t.Errorf("the derived row does not show its date:\n%s", body)
	}
}

// The row's one control is the label around the check's name. A second one
// pointing at the same checkbox concatenates into its accessible name, which
// is how the row ends up announcing itself as a paragraph; the disclosure
// mark is decoration and has to stay out of the tree entirely.
func TestRowHasOneNamedControl(t *testing.T) {
	m := testMonitor(t, twoChecks)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()

	if n := strings.Count(body, `for="t-c-photos"`); n != 1 {
		t.Errorf("checkbox has %d labels, want exactly 1", n)
	}
	if !strings.Contains(body, `<span class="disc" aria-hidden="true">`) {
		t.Error("the disclosure mark is being read out as content")
	}
	// A detail row that stays in the flow when collapsed is read out even
	// though nobody can see it.
	if !strings.Contains(body, ".detail { display: none; }") {
		t.Error("a collapsed panel is still in the accessibility tree")
	}
}

// Without `groups:` a group sits where its first check happens to be written,
// so inserting a check moved whole sections of the board. The list is what
// makes the order something the operator chose.
func TestPageGroupsFollowTheConfiguredOrder(t *testing.T) {
	src := "groups: [Core, Services]\n" + twoChecks
	m := testMonitor(t, src)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	feed(t, m, "Router", "UU", time.Now(), 20*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	core := strings.Index(body, `scope="colgroup">Core`)
	services := strings.Index(body, `scope="colgroup">Services`)
	if core < 0 || services < 0 {
		t.Fatalf("group headings missing:\n%s", body)
	}
	// Photos (Services) is written first; the list says Core comes first.
	if core > services {
		t.Error("groups: was ignored, the board still follows the order of the checks")
	}
}

// A group the list does not mention keeps its place behind the ones it does.
func TestPageKeepsUnlistedGroupsLast(t *testing.T) {
	src := "groups: [Services]\n" + twoChecks
	m := testMonitor(t, src)
	feed(t, m, "Photos", "UU", time.Now(), 12*time.Millisecond, 200)
	feed(t, m, "Router", "UU", time.Now(), 20*time.Millisecond, 200)
	body := get(t, New(m, "test", ""), "/").Body.String()
	if strings.Index(body, `scope="colgroup">Services`) > strings.Index(body, `scope="colgroup">Core`) {
		t.Error("a listed group must come before an unlisted one")
	}
}
