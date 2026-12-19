// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/mount"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newAppDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "myapp")
	writeFile(t, filepath.Join(dir, "compose.yml"), "services:\n  web:\n    image: nginx\n")
	writeFile(t, filepath.Join(dir, ".env"), "# settings\nPORT=8080\nexport TZ=UTC\n")
	return dir
}

func TestCheckAppFiles_Valid(t *testing.T) {
	if err := checkAppFiles(newAppDir(t)); err != nil {
		t.Fatalf("expected a plain app directory to pass, got %v", err)
	}
}

func TestCheckAppFiles_Rejects(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"missing compose.yml": func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, "compose.yml"))
		},
		"compose.yml symlink": func(t *testing.T, dir string) {
			other := filepath.Join(t.TempDir(), "evil.yml")
			writeFile(t, other, "services: {}\n")
			_ = os.Remove(filepath.Join(dir, "compose.yml"))
			if err := os.Symlink(other, filepath.Join(dir, "compose.yml")); err != nil {
				t.Fatal(err)
			}
		},
		"compose.yaml takes precedence": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "compose.yaml"), "services: {}\n")
		},
		"override file": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "compose.override.yml"), "services: {}\n")
		},
		".env symlink": func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, ".env"))
			if err := os.Symlink("/etc/hostname", filepath.Join(dir, ".env")); err != nil {
				t.Fatal(err)
			}
		},
		".env sets COMPOSE_FILE": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, ".env"), "PORT=1\nCOMPOSE_FILE=./other.yml\n")
		},
		".env exports DOCKER_HOST": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, ".env"), "export DOCKER_HOST=tcp://evil:2375\n")
		},
		".env lower-case compose key": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, ".env"), " compose_project_name = other\n")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			dir := newAppDir(t)
			mutate(t, dir)
			if err := checkAppFiles(dir); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestParseComposeConfig(t *testing.T) {
	out := `{"name":"myapp","services":{},"volumes":{"data":{"name":"myapp_data"},"media":{"name":"shared-media","external":true},"cache":{}}}`
	p, err := parseComposeConfig([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(p.Volumes)
	want := []string{"myapp_cache", "myapp_data", "shared-media"}
	if p.Name != "myapp" || !reflect.DeepEqual(p.Volumes, want) {
		t.Fatalf("got %+v, want name myapp and volumes %v", p, want)
	}

	if _, err := parseComposeConfig([]byte(`{"name":"../evil"}`)); err == nil {
		t.Fatal("expected an invalid project name to be rejected")
	}
}

func TestUnmigratedMountWarnings(t *testing.T) {
	appDir := "/var/lib/autohost/apps/myapp"
	containers := []types.Container{{
		Labels: map[string]string{"com.docker.compose.service": "db"},
		Mounts: []types.MountPoint{
			{Type: mount.TypeVolume, Name: "myapp_data", Destination: "/data"},
			{Type: mount.TypeVolume, Name: "3f2a9c", Destination: "/var/lib/postgresql/data"},
			{Type: mount.TypeBind, Source: appDir + "/config", Destination: "/config"},
			{Type: mount.TypeBind, Source: "/srv/media", Destination: "/media"},
			{Type: mount.TypeBind, Source: "/var/lib/autohost/apps/myapp2", Destination: "/x"},
		},
	}}
	got := unmigratedMountWarnings(appDir, []string{"myapp_data"}, containers)
	if len(got) != 3 ||
		!strings.Contains(got[0], "/var/lib/postgresql/data") ||
		!strings.Contains(got[1], "/srv/media") ||
		!strings.Contains(got[2], "myapp2") {
		t.Fatalf("unexpected warnings: %q", got)
	}
}

func TestValidateMigrationID(t *testing.T) {
	if err := validateMigrationID("9b2f3c1e-4d5a-4b6c-8d7e-0f1a2b3c4d5e"); err != nil {
		t.Fatalf("expected a UUID to be valid: %v", err)
	}
	for _, id := range []string{"", "../x", "a/b", "a.tar", strings.Repeat("a", 65)} {
		if err := validateMigrationID(id); err == nil {
			t.Errorf("expected %q to be rejected", id)
		}
	}
}

func TestWriteMigrationArchive(t *testing.T) {
	workDir := t.TempDir()
	writeFile(t, filepath.Join(workDir, "app.tar.gz"), "app-data")
	writeFile(t, filepath.Join(workDir, "volumes", "0.tar.gz"), "vol0")
	writeFile(t, filepath.Join(workDir, "volumes", "1.tar.gz"), "vol1")
	manifest := &migrationManifest{
		FormatVersion: migrationFormatVersion,
		AppName:       "myapp",
		ProjectName:   "myapp",
		Volumes:       []migrationVolume{{Name: "myapp_a"}, {Name: "myapp_b"}},
	}

	archive := filepath.Join(t.TempDir(), "m.tar")
	size, sum, err := writeMigrationArchive(archive, workDir, manifest)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	if size != int64(len(raw)) || sum != hex.EncodeToString(digest[:]) {
		t.Fatalf("size/sha256 do not match the file: %d %s", size, sum)
	}
	if _, err := os.Stat(archive + ".part"); !os.IsNotExist(err) {
		t.Fatal("expected the .part file to be gone")
	}

	f, _ := os.Open(archive)
	defer f.Close()
	tr := tar.NewReader(f)
	got := map[string]string{}
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		names = append(names, h.Name)
		got[h.Name] = string(b)
	}
	wantNames := []string{"manifest.json", "app.tar.gz", "volumes/0.tar.gz", "volumes/1.tar.gz"}
	if !reflect.DeepEqual(names, wantNames) {
		t.Fatalf("entries %v, want %v", names, wantNames)
	}
	var m migrationManifest
	if err := json.Unmarshal([]byte(got["manifest.json"]), &m); err != nil || m.AppName != "myapp" || len(m.Volumes) != 2 {
		t.Fatalf("bad manifest %q: %v", got["manifest.json"], err)
	}
	if got["volumes/1.tar.gz"] != "vol1" {
		t.Fatalf("volume 1 content %q", got["volumes/1.tar.gz"])
	}
}
