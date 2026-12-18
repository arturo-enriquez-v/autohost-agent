// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"autohost-agent/internal/adapters/docker"

	dockernetwork "github.com/docker/docker/api/types/network"
)

// DockerNetworksList lists the node's user-defined Docker networks and the containers on each, so the panel
// can offer them (a database proxy joins the network of the apps that use it).
type DockerNetworksList struct{}

type dockerNetworkInfo struct {
	Name       string   `json:"name"`
	Driver     string   `json:"driver"`
	Internal   bool     `json:"internal"`
	Containers []string `json:"containers"`
}

func (c *DockerNetworksList) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DockerNetworksList) ExecuteWithOutput(ctx context.Context, _ map[string]any) (string, error) {
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	list, err := cli.NetworkList(ctx, dockernetwork.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list networks: %w", err)
	}
	out := []dockerNetworkInfo{}
	for _, n := range list {
		if n.Name == "bridge" || n.Name == "host" || n.Name == "none" {
			continue
		}
		info := dockerNetworkInfo{Name: n.Name, Driver: n.Driver, Internal: n.Internal, Containers: []string{}}
		// NetworkList leaves out the containers; inspecting each network has them.
		if full, err := cli.NetworkInspect(ctx, n.ID, dockernetwork.InspectOptions{}); err == nil {
			for _, ep := range full.Containers {
				info.Containers = append(info.Containers, strings.TrimPrefix(ep.Name, "/"))
			}
			slices.Sort(info.Containers)
		}
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b dockerNetworkInfo) int { return strings.Compare(a.Name, b.Name) })
	b, _ := json.Marshal(out)
	return string(b), nil
}
