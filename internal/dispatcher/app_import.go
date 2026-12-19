// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"autohost-agent/internal/adapters/docker"
	"autohost-agent/internal/domain"
	pexec "autohost-agent/internal/platform/exec"

	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
)

// AppImport installs an app from a migration archive that app.export made on another node and the API
// copied into this node's shared directory. It never touches what already exists: it fails when the app,
// one of its volumes or a container of its compose project is already here, and on any later failure it
// removes what it created.
type AppImport struct{}

type appImportPayload struct {
	AppName     string `json:"app_name"`
	MigrationID string `json:"migration_id"`
	// SHA256 is the checksum app.export reported for the archive.
	SHA256 string `json:"sha256"`
	// ReplaceLeftoverData deletes the volumes a previous install of the app left on the node (the app
	// itself gone) so the imported ones take their place.
	ReplaceLeftoverData bool `json:"replace_leftover_data"`
}

type appImportResult struct {
	Status     string   `json:"status"`
	Warnings   []string `json:"warnings,omitempty"`
	DurationMS int64    `json:"duration_ms"`
}

// ErrAppAlreadyExists is returned when the app or its containers already exist on the node.
var ErrAppAlreadyExists = errors.New("the app already exists on this node")

// ErrLeftoverData is returned when the app is not installed but volumes of a previous install of it are
// still on the node. The panel matches this text to offer deleting them.
var ErrLeftoverData = errors.New("data from a previous install of the app is still on this node")

// Limits on a migration archive.
const (
	maxManifestBytes   = 1 << 20
	maxMigrationVolume = 64
	maxVolumeLabels    = 64
	maxLabelBytes      = 4096
)

// migrationMemberRe lists the only entries a migration archive may have.
var migrationMemberRe = regexp.MustCompile(`^(manifest\.json|app\.tar\.gz|volumes/([0-9]{1,2})\.tar\.gz)$`)

var safeSHA256 = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func (c *AppImport) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *AppImport) ExecuteWithOutput(ctx context.Context, payload map[string]any) (_ string, err error) {
	start := time.Now()

	var req appImportPayload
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
	if !safeSHA256.MatchString(req.SHA256) {
		return "", fmt.Errorf("invalid sha256")
	}

	archivePath := migrationArchivePath(req.MigrationID)
	if err := verifyArchiveChecksum(archivePath, req.SHA256); err != nil {
		return "", err
	}

	workDir := migrationWorkDir(req.MigrationID)
	_ = os.RemoveAll(workDir)
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", fmt.Errorf("create migration work directory: %w", err)
	}
	defer os.RemoveAll(workDir)

	manifest, err := readMigrationArchive(archivePath, workDir)
	if err != nil {
		return "", err
	}
	if err := validateManifest(manifest, string(appName)); err != nil {
		return "", err
	}

	appDir := appDirOf(appName)
	if _, statErr := os.Lstat(appDir); statErr == nil {
		return "", fmt.Errorf("%w: %s", ErrAppAlreadyExists, appDir)
	} else if !os.IsNotExist(statErr) {
		return "", fmt.Errorf("check app directory: %w", statErr)
	}
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	leftovers, err := findProjectLeftovers(ctx, cli, manifest)
	if err != nil {
		return "", err
	}
	if len(leftovers) > 0 && !req.ReplaceLeftoverData {
		return "", fmt.Errorf("%w (volumes %s): delete it to import the app here", ErrLeftoverData,
			strings.Join(leftovers, ", "))
	}
	if err := docker.ComposeAvailable(); err != nil {
		return "", err
	}

	// From here on, undo what was created if a step fails.
	var createdVolumes []string
	appDirCreated, started := false, false
	defer func() {
		if err == nil {
			return
		}
		log.Printf("[app.import] %s failed, removing what was created: %v", appName, err)
		rollbackImport(cli, appName, appDir, appDirCreated, createdVolumes, started)
	}()

	if err := os.MkdirAll(filepath.Dir(appDir), 0o755); err != nil {
		return "", fmt.Errorf("create apps directory: %w", err)
	}
	if err := os.Mkdir(appDir, 0o755); err != nil {
		return "", fmt.Errorf("create app directory: %w", err)
	}
	appDirCreated = true
	log.Printf("[app.import] extracting %s", appName)
	if err := untarIntoMount(ctx, appDir, filepath.Join(workDir, "app.tar.gz"), agentOwner()); err != nil {
		return "", err
	}

	// The archive brought every file of the app directory: check them before Compose reads any.
	if err := checkAppFiles(appDir); err != nil {
		return "", err
	}
	content, err := os.ReadFile(filepath.Join(appDir, composeFileName))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", composeFileName, err)
	}
	if err := docker.ValidateCompose(string(content), appDir); err != nil {
		return "", fmt.Errorf("security validation failed: %w", err)
	}
	project, err := loadComposeProject(ctx, appDir)
	if err != nil {
		return "", err
	}
	if err := checkManifestMatchesProject(manifest, project); err != nil {
		return "", err
	}

	// Everything checked: the old data makes way for the imported one.
	for _, name := range leftovers {
		log.Printf("[app.import] %s: deleting volume %s left by a previous install", appName, name)
		if err := cli.VolumeRemove(ctx, name, false); err != nil {
			return "", fmt.Errorf("delete volume %s left by a previous install: %w", name, err)
		}
	}

	for i, v := range manifest.Volumes {
		if _, err := cli.VolumeCreate(ctx, volume.CreateOptions{Name: v.Name, Driver: "local", Labels: v.Labels}); err != nil {
			return "", fmt.Errorf("create volume %s: %w", v.Name, err)
		}
		createdVolumes = append(createdVolumes, v.Name)
		if err := untarIntoMount(ctx, v.Name, filepath.Join(workDir, volumeArchiveName(i)), nil); err != nil {
			return "", err
		}
	}

	// Catalog apps attach to autohost_net, which may not exist on a node enrolled with just the agent.
	if err := docker.CreateDockerNetwork(); err != nil {
		return "", fmt.Errorf("ensure autohost_net network: %w", err)
	}
	log.Printf("[app.import] starting %s", appName)
	started = true
	if err := docker.Start(appName); err != nil {
		return "", fmt.Errorf("start app: %w", err)
	}

	warnings := importWarnings(ctx, cli, manifest)
	if rmErr := os.Remove(archivePath); rmErr != nil {
		log.Printf("[app.import] remove archive %s: %v", archivePath, rmErr)
	}
	res, _ := json.Marshal(appImportResult{
		Status:     "completed",
		Warnings:   warnings,
		DurationMS: time.Since(start).Milliseconds(),
	})
	log.Printf("[app.import] %s imported", appName)
	return string(res), nil
}

// verifyArchiveChecksum checks that the archive is a regular file with the expected SHA-256.
func verifyArchiveChecksum(path, want string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("migration archive not found on this node")
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("migration archive is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open migration archive: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("read migration archive: %w", err)
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want) {
		return fmt.Errorf("migration archive checksum does not match")
	}
	return nil
}

// readMigrationArchive extracts the members of a migration archive into workDir and returns its manifest.
// Only the expected names are accepted, as regular files and once each; the file names on disk come from
// the pattern, not from the archive.
func readMigrationArchive(archivePath, workDir string) (*migrationManifest, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open migration archive: %w", err)
	}
	defer f.Close()

	if err := os.MkdirAll(filepath.Join(workDir, "volumes"), 0o700); err != nil {
		return nil, err
	}

	var manifestJSON []byte
	seen := map[string]bool{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read migration archive: %w", err)
		}
		m := migrationMemberRe.FindStringSubmatch(h.Name)
		if m == nil {
			return nil, fmt.Errorf("unexpected entry %q in migration archive", h.Name)
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("entry %q of migration archive is not a regular file", h.Name)
		}
		if seen[h.Name] {
			return nil, fmt.Errorf("duplicate entry %q in migration archive", h.Name)
		}
		seen[h.Name] = true

		var dst string
		switch {
		case h.Name == "manifest.json":
			if h.Size > maxManifestBytes {
				return nil, fmt.Errorf("migration manifest is too large")
			}
			if manifestJSON, err = io.ReadAll(io.LimitReader(tr, maxManifestBytes)); err != nil {
				return nil, fmt.Errorf("read migration manifest: %w", err)
			}
			continue
		case h.Name == "app.tar.gz":
			dst = filepath.Join(workDir, "app.tar.gz")
		default:
			n, _ := strconv.Atoi(m[2])
			dst = filepath.Join(workDir, volumeArchiveName(n))
		}
		if err := copyToNewFile(dst, tr); err != nil {
			return nil, fmt.Errorf("extract %q from migration archive: %w", h.Name, err)
		}
	}

	if manifestJSON == nil {
		return nil, fmt.Errorf("migration archive has no manifest")
	}
	if !seen["app.tar.gz"] {
		return nil, fmt.Errorf("migration archive has no app directory")
	}
	var manifest migrationManifest
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		return nil, fmt.Errorf("parse migration manifest: %w", err)
	}
	for i := range manifest.Volumes {
		if !seen[volumeArchiveName(i)] {
			return nil, fmt.Errorf("migration archive misses the contents of volume %d", i)
		}
	}
	if len(seen) != 2+len(manifest.Volumes) {
		return nil, fmt.Errorf("migration archive has volumes the manifest does not list")
	}
	return &manifest, nil
}

func copyToNewFile(dst string, r io.Reader) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// validateManifest checks a manifest read from an archive made on another node.
func validateManifest(m *migrationManifest, appName string) error {
	if m.FormatVersion != migrationFormatVersion {
		return fmt.Errorf("unsupported migration archive version %d", m.FormatVersion)
	}
	if m.AppName != appName {
		return fmt.Errorf("migration archive is for app %q, not %q", m.AppName, appName)
	}
	if !safeProjectName.MatchString(m.ProjectName) {
		return fmt.Errorf("invalid project name %q in migration archive", m.ProjectName)
	}
	if len(m.Volumes) > maxMigrationVolume {
		return fmt.Errorf("too many volumes in migration archive")
	}
	names := map[string]bool{}
	for _, v := range m.Volumes {
		if !safeVolumeName.MatchString(v.Name) {
			return fmt.Errorf("invalid volume name %q in migration archive", v.Name)
		}
		if names[v.Name] {
			return fmt.Errorf("duplicate volume %q in migration archive", v.Name)
		}
		names[v.Name] = true
		if len(v.Labels) > maxVolumeLabels {
			return fmt.Errorf("too many labels on volume %q", v.Name)
		}
		for k, val := range v.Labels {
			if k == "" || len(k)+len(val) > maxLabelBytes {
				return fmt.Errorf("invalid label on volume %q", v.Name)
			}
		}
	}
	return nil
}

// checkManifestMatchesProject makes sure the archive only creates volumes the app's compose declares, under
// the project name Compose gives the app on this node.
func checkManifestMatchesProject(m *migrationManifest, p *composeProject) error {
	if p.Name != m.ProjectName {
		return fmt.Errorf("compose project is %q here, but %q in the migration archive", p.Name, m.ProjectName)
	}
	declared := map[string]bool{}
	for _, v := range p.Volumes {
		declared[v] = true
	}
	for _, v := range m.Volumes {
		if !declared[v.Name] {
			return fmt.Errorf("migration archive has volume %q, which the app's compose does not declare", v.Name)
		}
	}
	return nil
}

// findProjectLeftovers fails when a container of the archive's compose project exists (the app is
// installed), and returns the archive's volumes that already exist: Compose would reuse them. Each must
// belong to the same compose project, left by a previous install of the app; a volume of that name from
// anything else is never offered for deletion.
func findProjectLeftovers(ctx context.Context, cli *client.Client, m *migrationManifest) ([]string, error) {
	containers, err := listProjectContainers(ctx, cli, m.ProjectName)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	if len(containers) > 0 {
		return nil, fmt.Errorf("%w: compose project %s has containers", ErrAppAlreadyExists, m.ProjectName)
	}
	var leftovers []string
	for _, v := range m.Volumes {
		existing, err := cli.VolumeInspect(ctx, v.Name)
		if client.IsErrNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect volume %s: %w", v.Name, err)
		}
		if err := checkLeftoverVolume(existing.Labels, m.ProjectName); err != nil {
			return nil, fmt.Errorf("volume %s: %w", v.Name, err)
		}
		leftovers = append(leftovers, v.Name)
	}
	return leftovers, nil
}

// checkLeftoverVolume accepts an existing volume as data of a previous install only when Compose created
// it for the same project.
func checkLeftoverVolume(labels map[string]string, project string) error {
	if labels[composeProjectLabel] != project {
		return errors.New("it exists and does not belong to this app: delete or rename it on the node")
	}
	return nil
}

// rollbackImport removes what a failed import created: the containers, the volumes it created and the app
// directory (which did not exist before). Volumes Compose created on its own are left: they may be in use.
func rollbackImport(cli *client.Client, appName domain.AppName, appDir string, appDirCreated bool, volumes []string, started bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if started {
		if err := pexec.ExecWithDir(appDir, "docker", "compose", "down", "--remove-orphans"); err != nil {
			log.Printf("[app.import] rollback %s: compose down: %v", appName, err)
		}
	}
	for _, v := range volumes {
		if err := cli.VolumeRemove(ctx, v, true); err != nil {
			log.Printf("[app.import] rollback %s: remove volume %s: %v", appName, v, err)
		}
	}
	if !appDirCreated {
		return
	}
	if err := os.RemoveAll(appDir); err != nil {
		log.Printf("[app.import] rollback %s: remove %s: %v", appName, appDir, err)
	}
}

// importWarnings compares what runs now with the source: a different architecture or image digest means
// the app may not behave the same (a moved tag such as "latest", or an image built on the source node).
func importWarnings(ctx context.Context, cli *client.Client, m *migrationManifest) []string {
	var warnings []string
	if m.Arch != "" && m.Arch != runtime.GOARCH {
		warnings = append(warnings, fmt.Sprintf("the source node is %s and this node is %s", m.Arch, runtime.GOARCH))
	}
	containers, err := listProjectContainers(ctx, cli, m.ProjectName)
	if err != nil {
		return warnings
	}
	running := map[string][]string{}
	for _, c := range containers {
		if inspect, _, err := cli.ImageInspectWithRaw(ctx, c.ImageID); err == nil {
			running[c.Labels["com.docker.compose.service"]] = inspect.RepoDigests
		}
	}
	return append(warnings, imageDigestWarnings(m.Images, running)...)
}

// imageDigestWarnings lists the services whose image here shares no digest with the one on the source.
func imageDigestWarnings(source []migrationImage, running map[string][]string) []string {
	var warnings []string
	for _, img := range source {
		here, ok := running[img.Service]
		if !ok || len(img.RepoDigests) == 0 {
			continue
		}
		if !sharesDigest(img.RepoDigests, here) {
			warnings = append(warnings, fmt.Sprintf("service %q runs a different build of %s than the source node", img.Service, img.Image))
		}
	}
	return warnings
}

func sharesDigest(a, b []string) bool {
	set := map[string]bool{}
	for _, d := range a {
		set[d] = true
	}
	for _, d := range b {
		if set[d] {
			return true
		}
	}
	return false
}
