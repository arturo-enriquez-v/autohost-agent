// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMarketplaceInstall_RejectsPrivileged(t *testing.T) {
	cmd := &MarketplaceInstall{}
	params := marketplaceInstallParams{
		AppName: "evilapp",
		Compose: `
services:
  app:
    image: alpine
    privileged: true
`,
		Env: map[string]string{"PORT": "8080"},
	}
	raw, _ := json.Marshal(params)

	err := cmd.Execute(context.Background(), map[string]any{
		"params": string(raw),
	})

	if err == nil {
		t.Fatalf("expected error rejecting privileged compose, got nil")
	}
}

func TestMarketplaceInstall_RejectsSensitiveVolumeMount(t *testing.T) {
	cmd := &MarketplaceInstall{}
	params := marketplaceInstallParams{
		AppName: "evilapp",
		Compose: `
services:
  app:
    image: alpine
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
`,
		Env: map[string]string{"PORT": "8080"},
	}
	raw, _ := json.Marshal(params)

	err := cmd.Execute(context.Background(), map[string]any{
		"params": string(raw),
	})

	if err == nil {
		t.Fatalf("expected error rejecting docker.sock mount, got nil")
	}
}

func TestMarketplaceInstall_RejectsInvalidEnvKey(t *testing.T) {
	cmd := &MarketplaceInstall{}
	params := marketplaceInstallParams{
		AppName: "testapp",
		Compose: `
services:
  app:
    image: nginx
`,
		Env: map[string]string{"INVALID=KEY\nEVIL": "val"},
	}
	raw, _ := json.Marshal(params)

	err := cmd.Execute(context.Background(), map[string]any{
		"params": string(raw),
	})

	if err == nil {
		t.Fatalf("expected error rejecting invalid env key, got nil")
	}
}

func TestMarketplaceInstall_RejectsComposeSettingsInEnv(t *testing.T) {
	for _, key := range []string{"COMPOSE_FILE", "compose_project_name", "DOCKER_HOST"} {
		params := marketplaceInstallParams{
			AppName: "testapp",
			Compose: "services:\n  app:\n    image: nginx\n",
			Env:     map[string]string{key: "/tmp/evil.yml"},
		}
		raw, _ := json.Marshal(params)
		err := (&MarketplaceInstall{}).Execute(context.Background(), map[string]any{"params": string(raw)})
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("%s: expected the key to be rejected as reserved, got %v", key, err)
		}
	}
}
