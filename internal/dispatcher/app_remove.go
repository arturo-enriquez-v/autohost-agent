// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"autohost-agent/internal/adapters/docker"
	"autohost-agent/internal/domain"
	pexec "autohost-agent/internal/platform/exec"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/volume"
)

// appRemoveTimeout bounds the Docker calls of a removal that also deletes the app's volumes.
const appRemoveTimeout = 10 * time.Minute

// AppRemove removes a docker compose application and its files. With delete_volumes it also deletes the
// volumes Docker Compose created for the app, and with them its data.
type AppRemove struct{}

// appRemovePayload is app.remove's payload: {"app_name": "...", "delete_volumes": true}.
type appRemovePayload struct {
	AppName       string `json:"app_name"`
	DeleteVolumes bool   `json:"delete_volumes"`
}

func (c *AppRemove) Execute(ctx context.Context, payload map[string]any) error {
	appName, err := extractAppName(payload)
	if err != nil {
		return err
	}
	var p appRemovePayload
	if err := decodePayload(payload, &p); err != nil {
		return err
	}
	if !p.DeleteVolumes {
		if _, err := os.Lstat(appDirOf(appName)); os.IsNotExist(err) {
			// Already gone (removed by hand): nothing left to take down.
			fmt.Printf("app %s is not installed on this node\n", appName)
			return nil
		}
		fmt.Printf("🗑️  Eliminando aplicación '%s'...\n", appName)
		if err := docker.Remove(appName); err != nil {
			return err
		}
		fmt.Printf("✅ Aplicación '%s' eliminada.\n", appName)
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, appRemoveTimeout)
	defer cancel()
	return removeAppWithVolumes(ctx, appName)
}

// removeAppWithVolumes takes the app down, deletes its directory and then every volume labelled with its
// Compose project. Only volumes Compose created for this project carry that label: external volumes, or
// volumes of another app the compose file names, are left alone.
func removeAppWithVolumes(ctx context.Context, appName domain.AppName) error {
	appDir := appDirOf(appName)
	project := defaultProjectName(appName)

	if _, err := os.Lstat(appDir); err == nil {
		// The files must be the ones Compose loads, and the project must be the app's own: a compose file
		// with `name:` set to another project would otherwise delete that project's volumes.
		if err := checkAppFiles(appDir); err != nil {
			return fmt.Errorf("cannot delete the app's volumes safely: %w", err)
		}
		loaded, err := loadComposeProject(ctx, appDir)
		if err != nil {
			return fmt.Errorf("cannot delete the app's volumes safely: %w", err)
		}
		if err := checkRemovableProject(appName, loaded.Name); err != nil {
			return err
		}
		if err := pexec.ExecWithDir(appDir, "docker", "compose", "down", "--remove-orphans"); err != nil {
			return fmt.Errorf("failed to stop app: %w", err)
		}
		if err := os.RemoveAll(appDir); err != nil {
			return fmt.Errorf("remove app directory: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read app directory: %w", err)
	}

	removed, err := removeProjectVolumes(ctx, project)
	if err != nil {
		return err
	}
	fmt.Printf("app %s removed with %d volume(s)\n", appName, removed)
	return nil
}

// defaultProjectName is the Compose project name of an app directory: its name in lower case (app names
// only hold characters Compose keeps).
func defaultProjectName(appName domain.AppName) string {
	return strings.ToLower(string(appName))
}

// checkRemovableProject refuses to delete volumes when the app's compose file names a project other than
// the app's own.
func checkRemovableProject(appName domain.AppName, project string) error {
	if project != defaultProjectName(appName) {
		return fmt.Errorf("cannot delete the app's volumes safely: its compose project is %q, not %q",
			project, defaultProjectName(appName))
	}
	return nil
}

// removeProjectVolumes deletes the volumes of a Compose project. A volume still in use by a container
// stops the removal with an error naming it.
func removeProjectVolumes(ctx context.Context, project string) (int, error) {
	if !safeProjectName.MatchString(project) {
		return 0, fmt.Errorf("unexpected compose project name %q", project)
	}
	cli, err := docker.GetClient()
	if err != nil {
		return 0, fmt.Errorf("docker client: %w", err)
	}
	list, err := cli.VolumeList(ctx, volume.ListOptions{
		Filters: filters.NewArgs(filters.Arg("label", composeProjectLabel+"="+project)),
	})
	if err != nil {
		return 0, fmt.Errorf("list volumes: %w", err)
	}
	var errs []error
	removed := 0
	for _, v := range list.Volumes {
		if v == nil || v.Labels[composeProjectLabel] != project {
			continue
		}
		if err := cli.VolumeRemove(ctx, v.Name, false); err != nil {
			errs = append(errs, fmt.Errorf("remove volume %s: %w", v.Name, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
