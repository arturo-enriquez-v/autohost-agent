// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"autohost-agent/internal/services/autoheal"
	pb "autohost-agent/internal/transport/nodepb"
)

func nextFailures(t *testing.T, results <-chan *pb.NodeMessage) int32 {
	t.Helper()
	select {
	case msg := <-results:
		return msg.GetHealthResult().GetConsecutiveFailures()
	case <-time.After(5 * time.Second):
		t.Fatal("no health check result")
		return 0
	}
}

// Re-sending a monitor (an edit, a toggle or a reconnect) must not reset its failure count, or a service
// that is still down goes back to "degraded" and alerts again when it reaches the threshold.
func TestHealthMonitor_KeepsFailuresAcrossRestarts(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hm := newHealthMonitor()
	defer hm.stopAll()
	results := make(chan *pb.NodeMessage, 8)
	cfg := healthCheckConfig{
		MonitorID: "mon-1", ServiceName: "web", CheckType: "http",
		HTTPURL: ts.URL, HTTPExpectedStatus: 200, IntervalSeconds: 1, Enabled: true,
	}

	hm.upsert(ctx, cfg, results)
	if got := nextFailures(t, results); got != 1 {
		t.Fatalf("first check: failures = %d, want 1", got)
	}

	hm.stopAll() // the stream dropped
	hm.upsert(ctx, cfg, results)
	if got := nextFailures(t, results); got != 2 {
		t.Fatalf("after re-sending the monitor: failures = %d, want 2", got)
	}

	hm.remove("mon-1")
	hm.upsert(ctx, cfg, results)
	if got := nextFailures(t, results); got != 1 {
		t.Fatalf("after deleting and re-creating the monitor: failures = %d, want 1", got)
	}
}

// A restarted agent has no count of its own: it resumes from the one the API stored, so a service that is
// still down stays "down" instead of going back to "degraded" and alerting again.
func TestHealthMonitor_ResumesFailuresFromAPI(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hm := newHealthMonitor()
	defer hm.stopAll()
	results := make(chan *pb.NodeMessage, 8)
	cfg := healthCheckConfig{
		MonitorID: "mon-1", ServiceName: "web", CheckType: "http",
		HTTPURL: ts.URL, HTTPExpectedStatus: 200, IntervalSeconds: 1, Enabled: true,
		ConsecutiveFailures: 5,
	}

	hm.upsert(ctx, cfg, results)
	if got := nextFailures(t, results); got != 6 {
		t.Fatalf("first check after a restart: failures = %d, want 6", got)
	}

	// The agent's own count wins over the one in the payload, which may be older.
	hm.stopAll()
	cfg.ConsecutiveFailures = 2
	hm.upsert(ctx, cfg, results)
	if got := nextFailures(t, results); got != 7 {
		t.Fatalf("after re-sending the monitor: failures = %d, want 7", got)
	}
}

// A new or re-sent monitor is checked right away, not after its first interval.
func TestHealthMonitor_ChecksRightAway(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hm := newHealthMonitor()
	defer hm.stopAll()
	results := make(chan *pb.NodeMessage, 1)
	hm.upsert(ctx, healthCheckConfig{
		MonitorID: "mon-1", ServiceName: "web", CheckType: "http",
		HTTPURL: ts.URL, HTTPExpectedStatus: 200, IntervalSeconds: 3600, Enabled: true,
	}, results)

	select {
	case msg := <-results:
		if got := msg.GetHealthResult().GetStatus(); got != "up" {
			t.Errorf("status = %q, want up", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no result before the first interval")
	}
}

// HTTP and TCP monitors name a label; auto-heal acts on the container set in its config.
func TestAutoHealTarget(t *testing.T) {
	cfg := healthCheckConfig{ServiceName: "Public API", CheckType: "http"}
	if got := autoHealTarget(autoheal.AutoHealConfig{Container: "shop-web-1"}, cfg); got != "shop-web-1" {
		t.Errorf("with container: target = %q, want shop-web-1", got)
	}
	cfg = healthCheckConfig{ServiceName: "postgres", CheckType: "process"}
	if got := autoHealTarget(autoheal.AutoHealConfig{}, cfg); got != "postgres" {
		t.Errorf("without container: target = %q, want postgres", got)
	}
}
