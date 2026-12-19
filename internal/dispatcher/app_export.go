// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"autohost-agent/internal/adapters/docker"
	"autohost-agent/internal/domain"

	"github.com/docker/docker/client"
)

// AppExport packs a compose app (its directory and volumes) into a migration archive in the shared
// directory, for the API to copy to another node where app.import installs it. The app is stopped while
// it is packed so the data is consistent; with restart_after (a clone) it is started again afterwards.
type AppExport struct{}

type appExportPayload struct {
	AppName     string `json:"app_name"`
	MigrationID string `json:"migration_id"`
	// RestartAfter starts the app again once it is packed. A move leaves it stopped. The app is started
	// again anyway when the export fails.
	RestartAfter bool `json:"restart_after"`
}

type appExportResult struct {
	RelPath    string   `json:"rel_path"`
	SizeBytes  int64    `json:"size_bytes"`
	SHA256     string   `json:"sha256"`
	Volumes    int      `json:"volumes"`
	Warnings   []string `json:"warnings,omitempty"`
	DurationMS int64    `json:"duration_ms"`
}

func (c *AppExport) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *AppExport) ExecuteWithOutput(ctx context.Context, payload map[string]any) (_ string, err error) {
	start := time.Now()

	var req appExportPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	appName := domain.AppName(req.AppName)
	if err := appName.Validate(); err != nil {
		return "", err
	}
	if err := validateMigrationID(req.MigrationID); err != nil {
		return "", err
	}

	appDir := appDirOf(appName)
	if fi, statErr := os.Lstat(appDir); statErr != nil || !fi.IsDir() {
		return "", fmt.Errorf("app %q not found on this node", appName)
	}
	if err := checkAppFiles(appDir); err != nil {
		return "", err
	}
	if err := docker.ComposeAvailable(); err != nil {
		return "", err
	}
	project, err := loadComposeProject(ctx, appDir)
	if err != nil {
		return "", err
	}

	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	containers, err := listProjectContainers(ctx, cli, project.Name)
	if err != nil {
		return "", fmt.Errorf("list app containers: %w", err)
	}
	warnings := unmigratedMountWarnings(appDir, project.Volumes, containers)

	manifest := migrationManifest{
		FormatVersion: migrationFormatVersion,
		AppName:       string(appName),
		ProjectName:   project.Name,
		Arch:          runtime.GOARCH,
	}
	wasRunning := false
	for _, ctr := range containers {
		if ctr.State == "running" || ctr.State == "restarting" {
			wasRunning = true
		}
		img := migrationImage{Service: ctr.Labels["com.docker.compose.service"], Image: ctr.Image}
		if inspect, _, inspErr := cli.ImageInspectWithRaw(ctx, ctr.ImageID); inspErr == nil {
			img.RepoDigests = inspect.RepoDigests
		}
		manifest.Images = append(manifest.Images, img)
	}
	if manifest.Volumes, err = exportableVolumes(ctx, cli, project.Volumes); err != nil {
		return "", err
	}

	dir := migrationDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create migration directory: %w", err)
	}
	workDir := migrationWorkDir(req.MigrationID)
	archivePath := migrationArchivePath(req.MigrationID)
	_ = os.RemoveAll(workDir)
	_ = os.Remove(archivePath)
	if err := os.MkdirAll(filepath.Join(workDir, "volumes"), 0o700); err != nil {
		return "", fmt.Errorf("create migration work directory: %w", err)
	}
	defer os.RemoveAll(workDir)
	defer func() {
		if err != nil {
			_ = os.Remove(archivePath)
		}
	}()

	// The app is started again as soon as its data is packed (a clone), or when the export fails.
	restarted := false
	restart := func() {
		restarted = true
		if startErr := docker.Start(appName); startErr != nil {
			log.Printf("[app.export] start %s again: %v", appName, startErr)
			warnings = append(warnings, "the app could not be started again on this node")
		}
	}
	if wasRunning {
		log.Printf("[app.export] stopping %s to pack it", appName)
		if err := docker.Stop(appName); err != nil {
			restart()
			return "", fmt.Errorf("stop app: %w", err)
		}
		defer func() {
			if err != nil && !restarted {
				restart()
			}
		}()
	}

	log.Printf("[app.export] packing %s (%d volumes)", appName, len(manifest.Volumes))
	if err := tarFromMount(ctx, appDir, filepath.Join(workDir, "app.tar.gz")); err != nil {
		return "", err
	}
	for i, v := range manifest.Volumes {
		if err := tarFromMount(ctx, v.Name, filepath.Join(workDir, volumeArchiveName(i))); err != nil {
			return "", err
		}
	}
	if wasRunning && req.RestartAfter {
		restart()
	}

	size, sum, err := writeMigrationArchive(archivePath, workDir, &manifest)
	if err != nil {
		return "", err
	}

	res, _ := json.Marshal(appExportResult{
		RelPath:    migrationArchiveRelPath(req.MigrationID),
		SizeBytes:  size,
		SHA256:     sum,
		Volumes:    len(manifest.Volumes),
		Warnings:   warnings,
		DurationMS: time.Since(start).Milliseconds(),
	})
	log.Printf("[app.export] packed %s: %d bytes", appName, size)
	return string(res), nil
}

// exportableVolumes inspects the volumes the compose declares. Volumes never created (no container used
// them) are skipped. Only plain local volumes are supported: driver options usually point at host paths or
// network shares that do not exist on the target.
func exportableVolumes(ctx context.Context, cli *client.Client, names []string) ([]migrationVolume, error) {
	var vols []migrationVolume
	for _, name := range names {
		v, err := cli.VolumeInspect(ctx, name)
		if client.IsErrNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect volume %s: %w", name, err)
		}
		if v.Driver != "local" || len(v.Options) > 0 {
			return nil, fmt.Errorf("volume %s uses driver %q with options: not supported", name, v.Driver)
		}
		if !safeVolumeName.MatchString(v.Name) {
			return nil, fmt.Errorf("unexpected volume name %q", v.Name)
		}
		vols = append(vols, migrationVolume{Name: v.Name, Labels: v.Labels})
	}
	return vols, nil
}

// writeMigrationArchive writes the manifest and the inner archives of workDir to archivePath and returns
// its size and SHA-256. It is written to a .part file first so a half-written archive is never taken.
func writeMigrationArchive(archivePath, workDir string, manifest *migrationManifest) (int64, string, error) {
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return 0, "", fmt.Errorf("encode manifest: %w", err)
	}

	partPath := archivePath + ".part"
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", fmt.Errorf("create archive: %w", err)
	}
	defer os.Remove(partPath)
	defer f.Close()

	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h)}
	tw := tar.NewWriter(cw)

	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(manifestJSON)), Typeflag: tar.TypeReg}); err != nil {
		return 0, "", err
	}
	if _, err := tw.Write(manifestJSON); err != nil {
		return 0, "", err
	}
	members := []string{"app.tar.gz"}
	for i := range manifest.Volumes {
		members = append(members, volumeArchiveName(i))
	}
	for _, name := range members {
		if err := addFileToTar(tw, name, filepath.Join(workDir, name)); err != nil {
			return 0, "", fmt.Errorf("add %s to archive: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return 0, "", err
	}
	if err := f.Sync(); err != nil {
		return 0, "", err
	}
	if err := f.Close(); err != nil {
		return 0, "", err
	}
	if err := os.Rename(partPath, archivePath); err != nil {
		return 0, "", fmt.Errorf("finish archive: %w", err)
	}
	return cw.n, hex.EncodeToString(h.Sum(nil)), nil
}

func addFileToTar(tw *tar.Writer, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), Typeflag: tar.TypeReg, ModTime: fi.ModTime()}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// decodePayload converts a job payload into a typed request.
func decodePayload(payload map[string]any, dst any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal payload: %w", err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("failed to parse payload: %w", err)
	}
	return nil
}
