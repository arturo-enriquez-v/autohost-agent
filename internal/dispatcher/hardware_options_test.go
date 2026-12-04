// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func servicesWithDevices(t *testing.T, compose string) []string {
	t.Helper()
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(compose), &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	for name, svc := range doc.Services {
		if _, ok := svc["devices"]; ok {
			out = append(out, name)
		}
	}
	return out
}

func TestInjectHardwareOptions(t *testing.T) {
	const compose = `services:
  aaa-db:
    image: postgres
  media:
    image: jellyfin
`
	for i := 0; i < 20; i++ { // map iteration order is random: repeat to catch a non-deterministic pick
		out, err := injectHardwareOptions(compose, "media", []string{"/dev/dri"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := servicesWithDevices(t, out); len(got) != 1 || got[0] != "media" {
			t.Fatalf("devices set on %v, want [media]", got)
		}
	}

	out, err := injectHardwareOptions(compose, "missing", []string{"/dev/dri"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := servicesWithDevices(t, out); len(got) != 1 || got[0] != "aaa-db" {
		t.Fatalf("fallback set devices on %v, want the first service by name [aaa-db]", got)
	}
}
