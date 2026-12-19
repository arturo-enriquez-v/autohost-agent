// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package docker

import (
	"autohost-agent/internal/domain"
	pexec "autohost-agent/internal/platform/exec"
	"autohost-agent/internal/platform/paths"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/docker/docker/api/types/container"
)

// ComposeAvailable reports whether the Docker Compose v2 plugin is installed. Without it,
// `docker compose up -d` fails with a confusing "unknown shorthand flag: 'd'".
func ComposeAvailable() error {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		return fmt.Errorf("docker compose is not installed on this node: install the Docker Compose plugin " +
			"(docker-compose-plugin from Docker's repository, or docker-compose-v2 on Ubuntu/Debian)")
	}
	return nil
}

func Stop(appName domain.AppName) error {
	ymlPath := filepath.Join(paths.GetSubdir("apps"), string(appName), "compose.yml")

	return pexec.ExecWithDir(filepath.Dir(ymlPath), "docker", "compose", "stop")
}

func Start(appName domain.AppName) error {
	appDir := filepath.Join(paths.GetSubdir("apps"), string(appName))
	ymlPath := filepath.Join(appDir, "compose.yml")

	// Validar si existe el archivo compose.yml
	content, err := os.ReadFile(ymlPath)
	if os.IsNotExist(err) {
		return fmt.Errorf("el archivo de configuración no existe: %s", ymlPath)
	} else if err != nil {
		return fmt.Errorf("error al leer compose.yml: %w", err)
	}

	// Validar seguridad del compose antes de levantar contenedores
	if err := ValidateCompose(string(content), appDir); err != nil {
		return fmt.Errorf("validación de seguridad fallida para %s: %w", appName, err)
	}

	if err := ComposeAvailable(); err != nil {
		return err
	}

	fmt.Printf("🔄 Levantando aplicación '%s'...\n", appName)
	// Run from the app dir — compose.yml is auto-discovered, no -f needed.
	// --quiet-pull keeps the image download progress out of the output, which ends up in the job error.
	output, err := pexec.ExecWithDirOutput(appDir, "docker", "compose", "up", "-d", "--quiet-pull")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, tailOutput(output, composeErrorLines, composeErrorBytes))
	}
	return nil
}

// How much of a failed compose command's output goes into the error: the cause is in the last lines.
const (
	composeErrorLines = 20
	composeErrorBytes = 4000
)

// tailOutput returns the last maxLines non-empty lines of a command's output, at most maxBytes long.
// Progress bars redraw a line with carriage returns, so only the text after the last one is kept.
func tailOutput(out string, maxLines, maxBytes int) string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if i := strings.LastIndexByte(l, '\r'); i >= 0 {
			l = l[i+1:]
		}
		if l = strings.TrimRight(l, " \t"); l != "" {
			lines = append(lines, l)
		}
	}
	omitted := len(lines) > maxLines
	if omitted {
		lines = lines[len(lines)-maxLines:]
	}
	tail := strings.Join(lines, "\n")
	if len(tail) > maxBytes {
		tail = tail[len(tail)-maxBytes:]
		if i := strings.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		} else {
			tail = strings.ToValidUTF8(tail, "") // a single long line may be cut inside a rune
		}
		omitted = true
	}
	if omitted {
		return "...\n" + tail
	}
	return tail
}

func Remove(appName domain.AppName) error {
	if err := appName.Validate(); err != nil {
		return err
	}

	appDir := filepath.Join(paths.GetSubdir("apps"), string(appName))

	if err := pexec.ExecWithDir(appDir, "docker", "compose", "down"); err != nil {
		return fmt.Errorf("failed to stop app: %w", err)
	}

	return pexec.Exec("rm", "-rf", appDir)
}

func ListContainers() error {
	cli, err := GetClient()
	if err != nil {
		return err
	}
	containers, err := cli.ContainerList(context.Background(), container.ListOptions{})
	if err != nil {
		return err
	}
	fmt.Println("Contenedores en ejecución:")
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		fmt.Printf("%s\t%s\n", name, c.Status)
	}
	return nil
}

func GetAppStatus(appName domain.AppName) (string, error) {
	ymlPath := filepath.Join(paths.GetSubdir("apps"), string(appName), "compose.yml")

	cmd := exec.Command("docker", "compose", "ps", "--status=running")
	cmd.Dir = filepath.Dir(ymlPath)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	if strings.Contains(string(out), "Up") {
		return "en ejecución", nil
	}
	return "detenida", nil
}
