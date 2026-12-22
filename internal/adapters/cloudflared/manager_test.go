// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package cloudflared

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeTunnelID = "6f1d2c3b-4a5e-4f60-8a9b-0c1d2e3f4a5b"

// fakeCloudflared answers the subcommands the manager uses, recording each call in $FAKE_CALLS.
const fakeCloudflared = `#!/bin/sh
echo "$*" >> "$FAKE_CALLS"
case "$*" in
  "tunnel login")
    echo "Please open the following URL and log in with your Cloudflare account:"
    echo "https://dash.cloudflare.com/argotunnel?aud=&callback=https%3A%2F%2Flogin.cloudflareaccess.org%2Fabc"
    sleep 0.3
    mkdir -p "$HOME/.cloudflared"
    cp "$FAKE_CERT" "$TUNNEL_ORIGIN_CERT"
    ;;
  "tunnel create "*)
    echo '{"AccountTag":"acc"}' > "$HOME/.cloudflared/` + fakeTunnelID + `.json"
    echo "Created tunnel $3 with id ` + fakeTunnelID + `"
    ;;
  "tunnel info "*) exit 0 ;;
  "tunnel route dns "*) echo "Added CNAME $5 which will route to this tunnel" ;;
  *"run "*) exec sleep 30 ;;
  *) exit 0 ;;
esac
`

type fakeCF struct {
	mu      sync.Mutex
	deleted []string
}

func setupManager(t *testing.T) (*Manager, string, *fakeCF) {
	t.Helper()
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "cloudflared")
	if err := os.WriteFile(bin, []byte(fakeCloudflared), 0o755); err != nil {
		t.Fatal(err)
	}
	token, _ := json.Marshal(originToken{ZoneID: "zone1", AccountID: "acc", APIToken: "tok"})
	cert := filepath.Join(tmp, "cert.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "ARGO TUNNEL TOKEN", Bytes: token}), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(tmp, "calls")
	t.Setenv("FAKE_CERT", cert)
	t.Setenv("FAKE_CALLS", calls)

	f := &fakeCF{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	old := apiBase
	apiBase = srv.URL
	t.Cleanup(func() { apiBase = old })

	m := New(filepath.Join(tmp, "state"))
	m.binary = func() (string, error) { return bin, nil }
	t.Cleanup(func() { m.stopRunning() })
	return m, calls, f
}

func (f *fakeCF) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones/zone1":
			_, _ = w.Write([]byte(`{"result":{"name":"example.com"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/zones/zone1/dns_records":
			name := r.URL.Query().Get("name")
			_, _ = w.Write([]byte(`{"result":[{"id":"rec-` + name + `","content":"` + fakeTunnelID + `.cfargotunnel.com"},` +
				`{"id":"other","content":"elsewhere.example.net"}]}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/zones/zone1/dns_records/"):
			f.mu.Lock()
			f.deleted = append(f.deleted, strings.TrimPrefix(r.URL.Path, "/zones/zone1/dns_records/"))
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func (f *fakeCF) deletedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.deleted...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLoginCreatesTunnelAndAppliesSavedRoutes(t *testing.T) {
	m, calls, _ := setupManager(t)
	ctx := context.Background()

	// Routes sent before the login are saved and applied once the zone is authorized.
	st, err := m.Apply(ctx, []Route{{Hostname: "app.example.com", Port: 3000}, {Hostname: "x.other.org", Port: 8080}})
	if err != nil {
		t.Fatalf("apply before login: %v", err)
	}
	if st.Authenticated || len(st.Routes) != 2 {
		t.Fatalf("unexpected status before login: %+v", st)
	}

	st, err = m.StartLogin(ctx)
	if err != nil {
		t.Fatalf("start login: %v", err)
	}
	if !strings.HasPrefix(st.LoginURL, "https://dash.cloudflare.com/argotunnel?") || !st.LoginInProgress {
		t.Fatalf("login link not reported: %+v", st)
	}

	waitFor(t, "the tunnel to run", func() bool { return m.Status(ctx).Running })
	st = m.Status(ctx)
	if !st.Authenticated || st.Zone != "example.com" || st.TunnelID != fakeTunnelID || st.LoginInProgress || st.Error != "" {
		t.Fatalf("unexpected status after login: %+v", st)
	}
	byHost := map[string]Route{}
	for _, r := range st.Routes {
		byHost[r.Hostname] = r
	}
	if !byHost["app.example.com"].DNSConfigured {
		t.Errorf("app.example.com should have its DNS record: %+v", byHost["app.example.com"])
	}
	if r := byHost["x.other.org"]; r.DNSConfigured || !strings.Contains(r.DNSMessage, "not in the authorized zone") {
		t.Errorf("x.other.org is outside the zone: %+v", r)
	}

	cfg, err := os.ReadFile(m.configPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"tunnel: " + fakeTunnelID, "hostname: app.example.com", "service: http://127.0.0.1:3000", "service: http_status:404"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("config.yml lacks %q:\n%s", want, cfg)
		}
	}
	log, _ := os.ReadFile(calls)
	if !strings.Contains(string(log), "tunnel route dns --overwrite-dns "+fakeTunnelID+" app.example.com") ||
		strings.Contains(string(log), "route dns --overwrite-dns "+fakeTunnelID+" x.other.org") {
		t.Errorf("unexpected DNS calls:\n%s", log)
	}
	if !strings.Contains(string(log), "--no-autoupdate --metrics 127.0.0.1:") {
		t.Errorf("cloudflared should run without self-updates:\n%s", log)
	}

	// A new manager over the same directory (agent restart) keeps the tunnel and resumes it.
	again := New(m.dir)
	again.binary = m.binary
	t.Cleanup(func() { again.stopRunning() })
	if got := again.Status(ctx); got.TunnelID != fakeTunnelID || len(got.Routes) != 2 {
		t.Fatalf("state not persisted: %+v", got)
	}
}

func TestApplyRemovesRecordsOfDroppedRoutes(t *testing.T) {
	m, calls, cf := setupManager(t)
	ctx := context.Background()
	if _, err := m.StartLogin(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the tunnel to run", func() bool { return m.Status(ctx).Running })

	if _, err := m.Apply(ctx, []Route{{Hostname: "a.example.com", Port: 3000}, {Hostname: "b.example.com", Port: 3001}}); err != nil {
		t.Fatal(err)
	}
	st, err := m.Apply(ctx, []Route{{Hostname: "b.example.com", Port: 4000}})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Routes) != 1 || st.Routes[0].Port != 4000 || !st.Routes[0].DNSConfigured {
		t.Fatalf("unexpected routes: %+v", st.Routes)
	}
	// Only a.example.com's record pointing at this tunnel goes; the unrelated record is kept.
	if got := cf.deletedIDs(); len(got) != 1 || got[0] != "rec-a.example.com" {
		t.Fatalf("deleted records = %v", got)
	}
	// b.example.com already had its record: changing the port does not route it again.
	log, _ := os.ReadFile(calls)
	if n := strings.Count(string(log), "route dns --overwrite-dns "+fakeTunnelID+" b.example.com"); n != 1 {
		t.Errorf("b.example.com routed %d times:\n%s", n, log)
	}
}

func TestDisconnectForgetsTheTunnel(t *testing.T) {
	m, calls, cf := setupManager(t)
	ctx := context.Background()
	if _, err := m.StartLogin(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the tunnel to run", func() bool { return m.Status(ctx).Running })
	if _, err := m.Apply(ctx, []Route{{Hostname: "a.example.com", Port: 3000}}); err != nil {
		t.Fatal(err)
	}

	st, err := m.Disconnect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Authenticated || st.Running || st.TunnelID != "" || len(st.Routes) != 0 {
		t.Fatalf("unexpected status after disconnect: %+v", st)
	}
	for _, p := range []string{m.certPath(), m.credsPath(fakeTunnelID), m.configPath()} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be gone", p)
		}
	}
	if got := cf.deletedIDs(); len(got) != 1 {
		t.Errorf("deleted records = %v", got)
	}
	log, _ := os.ReadFile(calls)
	if !strings.Contains(string(log), "tunnel delete -f "+fakeTunnelID) {
		t.Errorf("tunnel not deleted:\n%s", log)
	}
}

func TestFailedLoginKeepsThePreviousOne(t *testing.T) {
	m, _, _ := setupManager(t)
	ctx := context.Background()
	if err := os.MkdirAll(m.homeDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.certPath(), []byte("previous"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.binary = func() (string, error) { return "/bin/false", nil }
	if _, err := m.StartLogin(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the login to end", func() bool { return !m.Status(ctx).LoginInProgress })
	if got, _ := os.ReadFile(m.certPath()); string(got) != "previous" {
		t.Fatalf("previous cert.pem not restored: %q", got)
	}
	if st := m.Status(ctx); !strings.Contains(st.Error, "login ended") {
		t.Fatalf("error not reported: %+v", st)
	}
}

func TestValidateRoutes(t *testing.T) {
	cases := map[string][]Route{
		"bad hostname": {{Hostname: "Bad_Host", Port: 80}},
		"wildcard":     {{Hostname: "*.example.com", Port: 80}},
		"yaml":         {{Hostname: "a.com\n  - service: x", Port: 80}},
		"port":         {{Hostname: "a.example.com", Port: 0}},
		"duplicate":    {{Hostname: "a.example.com", Port: 80}, {Hostname: "a.example.com", Port: 81}},
	}
	for name, routes := range cases {
		if err := ValidateRoutes(routes); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if err := ValidateRoutes([]Route{{Hostname: "example.com", Port: 80}, {Hostname: "a.example.com", Port: 65535}}); err != nil {
		t.Errorf("valid routes rejected: %v", err)
	}
	if _, err := BuildConfig("not-a-uuid", "/x", nil); err == nil {
		t.Error("BuildConfig accepted an invalid tunnel id")
	}
}
