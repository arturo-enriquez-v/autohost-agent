// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"strings"
	"testing"
	"time"
)

func goodProxyPayload() dbProxyPayload {
	return dbProxyPayload{GroupID: testGroupID, Alias: "labdb-proxy", Networks: []string{"app-net"},
		TargetHost: "100.64.0.9", TargetPort: "32769"}
}

func TestValidateProxyPayload(t *testing.T) {
	ok := goodProxyPayload()
	if err := validateProxyPayload(&ok); err != nil {
		t.Fatalf("good payload rejected: %v", err)
	}
	published := goodProxyPayload()
	published.Networks, published.PublishIP, published.PublishPort = nil, "100.64.0.1", "5432"
	if err := validateProxyPayload(&published); err != nil {
		t.Fatalf("published proxy rejected: %v", err)
	}
	paused := goodProxyPayload()
	paused.TargetHost, paused.TargetPort, paused.Paused = "", "", true
	if err := validateProxyPayload(&paused); err != nil {
		t.Fatalf("paused proxy without target rejected: %v", err)
	}

	for name, change := range map[string]func(*dbProxyPayload){
		"bad group":              func(p *dbProxyPayload) { p.GroupID = "x" },
		"alias as an option":     func(p *dbProxyPayload) { p.Alias = "--privileged" },
		"default bridge":         func(p *dbProxyPayload) { p.Networks = []string{"bridge"} },
		"host network":           func(p *dbProxyPayload) { p.Networks = []string{"host"} },
		"cluster network":        func(p *dbProxyPayload) { p.Networks = []string{"autohost-dbnet-" + testGroupID} },
		"network as an option":   func(p *dbProxyPayload) { p.Networks = []string{"--opt"} },
		"repeated network":       func(p *dbProxyPayload) { p.Networks = []string{"a", "a"} },
		"nowhere to listen":      func(p *dbProxyPayload) { p.Networks = nil },
		"published everywhere":   func(p *dbProxyPayload) { p.PublishIP, p.PublishPort = "0.0.0.0", "5432" },
		"published without port": func(p *dbProxyPayload) { p.PublishIP = "100.64.0.1" },
		"port range":             func(p *dbProxyPayload) { p.PublishIP, p.PublishPort = "100.64.0.1", "1-65535" },
		"no target":              func(p *dbProxyPayload) { p.TargetHost, p.TargetPort = "", "" },
		"target not an address":  func(p *dbProxyPayload) { p.TargetHost = "db.example.com" },
		"target port injection":  func(p *dbProxyPayload) { p.TargetPort = "5432\n  server evil 1.2.3.4:5432" },
	} {
		p := goodProxyPayload()
		change(&p)
		if err := validateProxyPayload(&p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestProxyConfigRoundTrip(t *testing.T) {
	p := goodProxyPayload()
	cfg := proxyConfig(&p)
	if !strings.Contains(cfg, "  server primary 100.64.0.9:32769\n") || !strings.Contains(cfg, "hard-stop-after") {
		t.Fatalf("config:\n%s", cfg)
	}
	if target, paused, ok := parseProxyConfig(cfg); !ok || paused || target != "100.64.0.9:32769" {
		t.Fatalf("parsed %q %v %v", target, paused, ok)
	}

	p.Paused = true
	if target, paused, _ := parseProxyConfig(proxyConfig(&p)); !paused || target != "100.64.0.9:32769" {
		t.Fatalf("paused with a target: %q %v", target, paused)
	}
	p.TargetHost, p.TargetPort = "", ""
	cfg = proxyConfig(&p)
	if !strings.Contains(cfg, "server primary "+dbProxyPausedTarget+" disabled") {
		t.Fatalf("paused without target:\n%s", cfg)
	}
	if target, paused, _ := parseProxyConfig(cfg); !paused || target != "" {
		t.Fatalf("paused without target parsed as %q %v", target, paused)
	}

	p = goodProxyPayload()
	p.TargetHost = "fd7a:115c:a1e0::1"
	if target, _, _ := parseProxyConfig(proxyConfig(&p)); target != "[fd7a:115c:a1e0::1]:32769" {
		t.Fatalf("IPv6 target %q", target)
	}
}

func TestProxyJobsRejectBadParams(t *testing.T) {
	// Checked before anything touches Docker or the disk.
	for name, payload := range map[string]map[string]any{
		"apply bad group":  {"group_id": "../../etc", "alias": "a", "networks": []string{"n"}, "target_host": "100.64.0.1", "target_port": "5432"},
		"apply bad alias":  {"group_id": testGroupID, "alias": "a b", "networks": []string{"n"}, "target_host": "100.64.0.1", "target_port": "5432"},
		"remove bad group": {"group_id": "../x"},
	} {
		var err error
		if strings.HasPrefix(name, "remove") {
			_, err = (&DBProxyRemove{}).ExecuteWithOutput(context.Background(), payload)
		} else {
			_, err = (&DBProxyApply{}).ExecuteWithOutput(context.Background(), payload)
		}
		if err == nil || !(strings.Contains(err.Error(), "group_id") || strings.Contains(err.Error(), "alias")) {
			t.Errorf("%s: err %v", name, err)
		}
	}
}

func TestLockProxyOnePerGroup(t *testing.T) {
	unlock := lockProxy("g1")
	// Another group is not held up.
	done := make(chan struct{})
	go func() { lockProxy("g2")(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a different group waited")
	}
	// The same group waits for the first apply.
	got := make(chan struct{})
	go func() { lockProxy("g1")(); close(got) }()
	select {
	case <-got:
		t.Fatal("two applies of the same group ran together")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("the second apply never ran")
	}
}
