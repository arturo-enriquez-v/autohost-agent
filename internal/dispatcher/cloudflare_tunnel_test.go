// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"autohost-agent/internal/adapters/cloudflared"
)

func useTestTunnel(t *testing.T) {
	t.Helper()
	m := cloudflared.New(filepath.Join(t.TempDir(), "cloudflared"))
	old := tunnel
	tunnel = func() *cloudflared.Manager { return m }
	t.Cleanup(func() { tunnel = old })
}

func TestCloudflareApplyRejectsReservedPorts(t *testing.T) {
	useTestTunnel(t)
	payload := map[string]any{"routes": []any{map[string]any{"hostname": "db.example.com", "port": 5432}}}
	if _, err := (&CloudflareApply{}).ExecuteWithOutput(context.Background(), payload); err == nil ||
		!strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("expected the reserved port to be refused, got %v", err)
	}
}

func TestCloudflareApplySavesRoutesBeforeLogin(t *testing.T) {
	useTestTunnel(t)
	payload := map[string]any{"routes": []any{map[string]any{"hostname": "app.example.com", "port": 3000}}}
	out, err := (&CloudflareApply{}).ExecuteWithOutput(context.Background(), payload)
	if err != nil {
		t.Fatal(err)
	}
	var st cloudflared.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("output is not a status: %v (%s)", err, out)
	}
	if st.Authenticated || len(st.Routes) != 1 || st.Routes[0].Hostname != "app.example.com" {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestCloudflareApplyRejectsInvalidHostnames(t *testing.T) {
	useTestTunnel(t)
	payload := map[string]any{"routes": []any{map[string]any{"hostname": "a.com\n  - service: http://169.254.169.254", "port": 80}}}
	if _, err := (&CloudflareApply{}).ExecuteWithOutput(context.Background(), payload); err == nil {
		t.Fatal("expected an invalid hostname to be refused")
	}
}
