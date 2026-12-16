// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

// Shared pieces of app.export and app.import, which move a compose app between nodes.
//
// The migration archive is a plain tar at <shared>/migrate/<migration_id>.tar holding:
//
//	manifest.json        what the archive holds (migrationManifest)
//	app.tar.gz           the app directory: compose.yml, .env and the data of its bind mounts
//	volumes/<i>.tar.gz   the contents of the i-th volume of the manifest
//
// The inner archives are created and extracted by a throwaway helper container that only mounts the
// directory or volume involved, like the volume backups: a crafted archive cannot write elsewhere on the host.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"autohost-agent/internal/domain"
	"autohost-agent/internal/platform/paths"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

// migrationFormatVersion is the version of the archive layout and manifest.
const migrationFormatVersion = 1

// migrationHelperImage runs tar inside the helper containers.
const migrationHelperImage = "alpine"

// composeProjectLabel is the label Docker Compose puts on the containers and volumes of a project.
const composeProjectLabel = "com.docker.compose.project"

var (
	// safeMigrationID accepts the UUIDs the API generates.
	safeMigrationID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)
	// safeVolumeName mirrors Docker's rule for volume names.
	safeVolumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)
	// safeProjectName mirrors Docker Compose's rule for project names.
	safeProjectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)
)

// composeFileName is the only compose file AutoHost apps have.
const composeFileName = "compose.yml"

// otherComposeFiles are files Docker Compose would load instead of, or on top of, compose.yml. The security
// validation only reads compose.yml, so an app directory must not have any of them.
var otherComposeFiles = []string{
	"compose.yaml",
	"docker-compose.yaml",
	"docker-compose.yml",
	"compose.override.yaml",
	"compose.override.yml",
	"docker-compose.override.yaml",
	"docker-compose.override.yml",
}

// migrationManifest describes the contents of a migration archive.
type migrationManifest struct {
	FormatVersion int    `json:"format_version"`
	AppName       string `json:"app_name"`
	ProjectName   string `json:"project_name"`
	// Arch is the architecture of the source node, to warn when the images may not run on the target.
	Arch    string            `json:"arch"`
	Volumes []migrationVolume `json:"volumes"`
	Images  []migrationImage  `json:"images"`
}

// migrationVolume is a Docker volume of the app. Its contents are volumes/<index>.tar.gz.
type migrationVolume struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
}

// migrationImage is the image a service ran on the source node.
type migrationImage struct {
	Service     string   `json:"service"`
	Image       string   `json:"image"`
	RepoDigests []string `json:"repo_digests,omitempty"`
}

func validateMigrationID(id string) error {
	if !safeMigrationID.MatchString(id) {
		return fmt.Errorf("invalid migration_id")
	}
	return nil
}

// migrationDir is the folder of the node's shared directory that holds migration archives.
func migrationDir() string {
	return filepath.Join(paths.GetSharedDir(), "migrate")
}

// migrationArchiveRelPath is the archive's path relative to the shared directory, as the API addresses it.
func migrationArchiveRelPath(migrationID string) string {
	return "/migrate/" + migrationID + ".tar"
}

func migrationArchivePath(migrationID string) string {
	return filepath.Join(migrationDir(), migrationID+".tar")
}

// migrationWorkDir holds the inner archives while one is built or read. It is next to the archive, on the
// same disk, because app data does not fit in a tmpfs /tmp.
func migrationWorkDir(migrationID string) string {
	return filepath.Join(migrationDir(), migrationID+".work")
}

func appDirOf(name domain.AppName) string {
	return filepath.Join(paths.GetSubdir("apps"), string(name))
}

func volumeArchiveName(index int) string {
	return fmt.Sprintf("volumes/%d.tar.gz", index)
}

// checkAppFiles makes sure Docker Compose would load exactly the compose.yml that the security validation
// reads: it is a regular file (not a symlink), no other compose file sits next to it and .env, if any, is a
// regular file that does not change Compose's own settings.
func checkAppFiles(appDir string) error {
	fi, err := os.Lstat(filepath.Join(appDir, composeFileName))
	if err != nil {
		return fmt.Errorf("%s not found in the app directory", composeFileName)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", composeFileName)
	}
	for _, name := range otherComposeFiles {
		if _, err := os.Lstat(filepath.Join(appDir, name)); err == nil {
			return fmt.Errorf("the app directory has %s next to %s: not supported", name, composeFileName)
		}
	}

	envPath := filepath.Join(appDir, ".env")
	fi, err = os.Lstat(envPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read .env: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf(".env is not a regular file")
	}
	content, err := os.ReadFile(envPath)
	if err != nil {
		return fmt.Errorf("read .env: %w", err)
	}
	return checkEnvFileKeys(content)
}

// checkEnvFileKeys rejects a .env that sets Compose or Docker settings: COMPOSE_FILE, for one, would make
// Compose load a file the validation never saw.
func checkEnvFileKeys(content []byte) error {
	sc := bufio.NewScanner(bytes.NewReader(content))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		key, _, _ := strings.Cut(line, "=")
		if isReservedEnvKey(strings.TrimSpace(key)) {
			return fmt.Errorf(".env sets %q, which is reserved for Docker Compose", strings.TrimSpace(key))
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read .env: %w", err)
	}
	return nil
}

// isReservedEnvKey reports whether an environment variable configures Docker Compose or the Docker CLI
// when it is in an app's .env.
func isReservedEnvKey(key string) bool {
	k := strings.ToUpper(key)
	return strings.HasPrefix(k, "COMPOSE_") || strings.HasPrefix(k, "DOCKER_")
}

// composeProject is what `docker compose config` says about an app: its project name and the Docker names
// of the volumes it declares.
type composeProject struct {
	Name    string
	Volumes []string
}

// loadComposeProject runs `docker compose config` in appDir. The output holds the app's secrets: it is
// only parsed, never logged.
func loadComposeProject(ctx context.Context, appDir string) (*composeProject, error) {
	cmd := exec.CommandContext(ctx, "docker", "compose", "config", "--format", "json")
	cmd.Dir = appDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("docker compose config: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return parseComposeConfig(out)
}

func parseComposeConfig(out []byte) (*composeProject, error) {
	var cfg struct {
		Name    string `json:"name"`
		Volumes map[string]struct {
			Name string `json:"name"`
		} `json:"volumes"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		return nil, fmt.Errorf("parse docker compose config: %w", err)
	}
	if !safeProjectName.MatchString(cfg.Name) {
		return nil, fmt.Errorf("unexpected compose project name %q", cfg.Name)
	}
	p := &composeProject{Name: cfg.Name}
	for key, v := range cfg.Volumes {
		name := v.Name
		if name == "" {
			name = cfg.Name + "_" + key
		}
		p.Volumes = append(p.Volumes, name)
	}
	return p, nil
}

// listProjectContainers returns the containers, running or not, of a compose project.
func listProjectContainers(ctx context.Context, cli *client.Client, project string) ([]types.Container, error) {
	return cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", composeProjectLabel+"="+project)),
	})
}

// unmigratedMountWarnings lists the data of the app's containers that a migration does not carry:
// anonymous volumes and bind mounts outside the app directory.
func unmigratedMountWarnings(appDir string, declaredVolumes []string, containers []types.Container) []string {
	declared := make(map[string]bool, len(declaredVolumes))
	for _, v := range declaredVolumes {
		declared[v] = true
	}
	seen := make(map[string]bool)
	var warnings []string
	add := func(w string) {
		if !seen[w] {
			seen[w] = true
			warnings = append(warnings, w)
		}
	}
	for _, c := range containers {
		service := c.Labels["com.docker.compose.service"]
		for _, m := range c.Mounts {
			switch m.Type {
			case mount.TypeVolume:
				if !declared[m.Name] {
					add(fmt.Sprintf("service %q: anonymous volume at %s is not migrated", service, m.Destination))
				}
			case mount.TypeBind:
				if !isWithinDir(appDir, m.Source) {
					add(fmt.Sprintf("service %q: bind mount %s outside the app directory is not migrated", service, m.Source))
				}
			}
		}
	}
	return warnings
}

// isWithinDir reports whether path is dir or inside it, comparing clean paths.
func isWithinDir(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// tarFromMount archives the contents of a host directory or Docker volume into dst (tar.gz) with a helper
// container that mounts it read-only.
func tarFromMount(ctx context.Context, source, dst string) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none",
		"-v", source+":/source:ro",
		migrationHelperImage, "tar", "-czf", "-", "--numeric-owner", "-C", "/source", ".")
	cmd.Stdout = f
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("archive %s: %w: %s", source, err, strings.TrimSpace(stderr.String()))
	}
	return f.Close()
}

// fileOwner is a numeric user and group to give extracted files.
type fileOwner struct {
	UID, GID int
}

// agentOwner is the user the agent runs as: the files of an app directory must be its own to be read
// and removed, and the same user may have another uid on each node.
func agentOwner() *fileOwner {
	return &fileOwner{UID: os.Getuid(), GID: os.Getgid()}
}

// untarIntoMount extracts src (tar.gz) into a host directory or Docker volume with a helper container that
// only mounts the target, so the archive cannot write anywhere else on the host. Files keep their numeric
// owners (a volume's data belongs to the app's own users) unless owner is given: then everything extracted
// is given to it, even when the extraction fails half way, so it can still be removed.
func untarIntoMount(ctx context.Context, target, src string, owner *fileOwner) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	args := []string{"run", "--rm", "-i", "--network", "none", "-v", target + ":/target", migrationHelperImage}
	if owner == nil {
		args = append(args, "tar", "-xzf", "-", "--numeric-owner", "-C", "/target")
	} else {
		args = append(args, "sh", "-c", fmt.Sprintf(
			"tar -xzf - -C /target; rc=$?; chown -hR %d:%d /target || rc=1; exit $rc", owner.UID, owner.GID))
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = f
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("extract into %s: %w: %s", target, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
