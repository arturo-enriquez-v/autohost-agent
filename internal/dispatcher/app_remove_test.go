// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autohost-agent/internal/domain"
)

func TestCheckRemovableProject(t *testing.T) {
	if err := checkRemovableProject(domain.AppName("Homarr"), "homarr"); err != nil {
		t.Fatalf("own project rejected: %v", err)
	}
	if err := checkRemovableProject(domain.AppName("homarr"), "nextcloud"); err == nil {
		t.Fatal("a compose file naming another project must not get its volumes deleted")
	}
}

func TestAppRemovePayload(t *testing.T) {
	var p appRemovePayload
	if err := decodePayload(map[string]any{"app_name": "homarr", "delete_volumes": true}, &p); err != nil {
		t.Fatal(err)
	}
	if !p.DeleteVolumes {
		t.Fatal("delete_volumes not read")
	}
	if err := decodePayload(map[string]any{"app_name": "homarr", "delete_volumes": "yes"}, &p); err == nil {
		t.Fatal("a non-boolean delete_volumes must be rejected")
	}
}

// Deleting volumes runs Compose in the app directory: a .env that changes Compose's settings (and so
// which project it takes down) stops the removal before Docker is called.
func TestRemoveAppWithVolumes_RejectsComposeSettings(t *testing.T) {
	t.Setenv("AUTOHOST_STORAGE_DIR", t.TempDir())
	appDir := appDirOf("homarr")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, composeFileName), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte("COMPOSE_PROJECT_NAME=nextcloud\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := removeAppWithVolumes(context.Background(), "homarr")
	if err == nil || !strings.Contains(err.Error(), "safely") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if _, err := os.Stat(appDir); err != nil {
		t.Fatal("the app directory must be kept when the removal is refused")
	}
}

func TestAppRemove_MissingAppIsRemoved(t *testing.T) {
	t.Setenv("AUTOHOST_STORAGE_DIR", t.TempDir())
	if err := (&AppRemove{}).Execute(context.Background(), map[string]any{"app_name": "homarr"}); err != nil {
		t.Fatalf("removing an app that is not there: %v", err)
	}
}
