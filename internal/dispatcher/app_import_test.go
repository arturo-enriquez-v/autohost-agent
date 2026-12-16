// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name     string
	body     string
	typeflag byte
	linkname string
}

func buildTar(t *testing.T, entries []tarEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	for _, e := range entries {
		typ := e.typeflag
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Mode: 0o600, Typeflag: typ, Linkname: e.linkname}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func manifestJSON(t *testing.T, volumes ...string) string {
	t.Helper()
	m := migrationManifest{FormatVersion: migrationFormatVersion, AppName: "myapp", ProjectName: "myapp"}
	for _, v := range volumes {
		m.Volumes = append(m.Volumes, migrationVolume{Name: v})
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReadMigrationArchive_Valid(t *testing.T) {
	archive := buildTar(t, []tarEntry{
		{name: "manifest.json", body: manifestJSON(t, "myapp_data")},
		{name: "app.tar.gz", body: "app"},
		{name: "volumes/0.tar.gz", body: "vol0"},
	})
	workDir := t.TempDir()
	m, err := readMigrationArchive(archive, workDir)
	if err != nil {
		t.Fatal(err)
	}
	if m.AppName != "myapp" || len(m.Volumes) != 1 {
		t.Fatalf("unexpected manifest %+v", m)
	}
	if b, _ := os.ReadFile(filepath.Join(workDir, "volumes", "0.tar.gz")); string(b) != "vol0" {
		t.Fatalf("volume 0 extracted as %q", b)
	}
}

func TestReadMigrationArchive_Rejects(t *testing.T) {
	manifest := manifestJSON(t, "myapp_data")
	cases := map[string][]tarEntry{
		"path traversal": {
			{name: "manifest.json", body: manifest}, {name: "app.tar.gz"}, {name: "volumes/0.tar.gz"},
			{name: "../../etc/cron.d/evil", body: "x"},
		},
		"absolute path": {
			{name: "/etc/passwd", body: "x"},
		},
		"nested traversal in a member name": {
			{name: "volumes/../app.tar.gz", body: "x"},
		},
		"symlink member": {
			{name: "manifest.json", body: manifest},
			{name: "app.tar.gz", typeflag: tar.TypeSymlink, linkname: "/etc/shadow"},
		},
		"hard link member": {
			{name: "manifest.json", body: manifest},
			{name: "app.tar.gz", typeflag: tar.TypeLink, linkname: "/etc/shadow"},
		},
		"duplicate member": {
			{name: "manifest.json", body: manifest}, {name: "app.tar.gz"}, {name: "app.tar.gz"}, {name: "volumes/0.tar.gz"},
		},
		"missing volume contents": {
			{name: "manifest.json", body: manifest}, {name: "app.tar.gz"},
		},
		"volume not in the manifest": {
			{name: "manifest.json", body: manifest}, {name: "app.tar.gz"}, {name: "volumes/0.tar.gz"}, {name: "volumes/1.tar.gz"},
		},
		"missing manifest": {
			{name: "app.tar.gz"},
		},
		"missing app directory": {
			{name: "manifest.json", body: manifestJSON(t)},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			workDir := filepath.Join(parent, "work")
			if err := os.Mkdir(workDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := readMigrationArchive(buildTar(t, entries), workDir); err == nil {
				t.Fatal("expected an error")
			}
			// Nothing may be written outside the work directory.
			outside, _ := os.ReadDir(parent)
			if len(outside) != 1 {
				t.Fatalf("archive wrote outside the work directory: %v", outside)
			}
		})
	}
}

func TestValidateManifest(t *testing.T) {
	valid := func() *migrationManifest {
		return &migrationManifest{
			FormatVersion: migrationFormatVersion, AppName: "myapp", ProjectName: "myapp",
			Volumes: []migrationVolume{{Name: "myapp_data", Labels: map[string]string{"com.docker.compose.project": "myapp"}}},
		}
	}
	if err := validateManifest(valid(), "myapp"); err != nil {
		t.Fatalf("expected a valid manifest, got %v", err)
	}
	cases := map[string]func(m *migrationManifest){
		"other version":    func(m *migrationManifest) { m.FormatVersion = 99 },
		"other app":        func(m *migrationManifest) { m.AppName = "other" },
		"bad project name": func(m *migrationManifest) { m.ProjectName = "My App" },
		"bad volume name":  func(m *migrationManifest) { m.Volumes[0].Name = "../x" },
		"duplicate volume": func(m *migrationManifest) { m.Volumes = append(m.Volumes, m.Volumes[0]) },
		"empty label key":  func(m *migrationManifest) { m.Volumes[0].Labels[""] = "x" },
		"oversized label":  func(m *migrationManifest) { m.Volumes[0].Labels["k"] = strings.Repeat("x", maxLabelBytes) },
		"too many volumes": func(m *migrationManifest) { m.Volumes = make([]migrationVolume, maxMigrationVolume+1) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := valid()
			mutate(m)
			if err := validateManifest(m, "myapp"); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestCheckManifestMatchesProject(t *testing.T) {
	m := &migrationManifest{ProjectName: "myapp", Volumes: []migrationVolume{{Name: "myapp_data"}}}
	if err := checkManifestMatchesProject(m, &composeProject{Name: "myapp", Volumes: []string{"myapp_data", "myapp_cache"}}); err != nil {
		t.Fatalf("expected a match, got %v", err)
	}
	if err := checkManifestMatchesProject(m, &composeProject{Name: "other", Volumes: []string{"myapp_data"}}); err == nil {
		t.Fatal("expected a different project name to be rejected")
	}
	// An archive must not create volumes the compose does not use, e.g. another app's.
	if err := checkManifestMatchesProject(m, &composeProject{Name: "myapp", Volumes: []string{"myapp_cache"}}); err == nil {
		t.Fatal("expected an undeclared volume to be rejected")
	}
}

func TestVerifyArchiveChecksum(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.tar")
	writeFile(t, path, "content")
	sum := sha256.Sum256([]byte("content"))
	good := hex.EncodeToString(sum[:])
	if err := verifyArchiveChecksum(path, strings.ToUpper(good)); err != nil {
		t.Fatalf("expected the checksum to match, got %v", err)
	}
	if err := verifyArchiveChecksum(path, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected a wrong checksum to fail")
	}
	link := filepath.Join(dir, "link.tar")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := verifyArchiveChecksum(link, good); err == nil {
		t.Fatal("expected a symlinked archive to be rejected")
	}
}

func TestImageDigestWarnings(t *testing.T) {
	source := []migrationImage{
		{Service: "web", Image: "nginx:latest", RepoDigests: []string{"nginx@sha256:aaa"}},
		{Service: "db", Image: "postgres:16", RepoDigests: []string{"postgres@sha256:bbb"}},
		{Service: "local", Image: "built-here"},
	}
	running := map[string][]string{
		"web":   {"nginx@sha256:aaa"},
		"db":    {"postgres@sha256:ccc"},
		"local": {},
	}
	got := imageDigestWarnings(source, running)
	if len(got) != 1 || !strings.Contains(got[0], `"db"`) {
		t.Fatalf("unexpected warnings %q", got)
	}
}

func TestCheckLeftoverVolume(t *testing.T) {
	if err := checkLeftoverVolume(map[string]string{composeProjectLabel: "homarr"}, "homarr"); err != nil {
		t.Fatalf("volume of a previous install rejected: %v", err)
	}
	for _, labels := range []map[string]string{nil, {composeProjectLabel: "nextcloud"}} {
		if err := checkLeftoverVolume(labels, "homarr"); err == nil {
			t.Fatalf("volume with labels %v must not be taken as the app's data", labels)
		}
	}
}
