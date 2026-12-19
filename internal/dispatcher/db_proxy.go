// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"autohost-agent/internal/adapters/docker"
	"autohost-agent/internal/platform/paths"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"
)

// A database proxy is a group's access point on a node: apps connect to it, and it forwards to the group's
// current primary. The API decides the target and sends it with db.proxy.apply; the proxy never picks one
// itself. See autohost-cloud-api docs/design/proxy-bases-de-datos.md.

const (
	// dbProxyImage is HAProxy in TCP mode: it reloads a new target without restarting, and its old process
	// cuts the connections to the previous primary (hard-stop-after).
	dbProxyImage = "haproxy:3.2-alpine"
	// dbProxyConfigDir is where the image reads haproxy.cfg; the agent's directory is mounted there.
	dbProxyConfigDir = "/usr/local/etc/haproxy"
	dbProxyMaxNets   = 16
	// dbProxyPausedTarget stands for "no target": the server is disabled and refuses connections.
	dbProxyPausedTarget = "127.0.0.1:1"
)

// proxyLocks runs one apply or remove at a time per group: jobs that queued up while the node was busy
// arrive together, and two of them would race to create the same container.
var proxyLocks = struct {
	sync.Mutex
	m map[string]*sync.Mutex
}{m: map[string]*sync.Mutex{}}

// lockProxy takes the lock of a group's proxy and returns its unlock.
func lockProxy(groupID string) func() {
	proxyLocks.Lock()
	l, ok := proxyLocks.m[groupID]
	if !ok {
		l = &sync.Mutex{}
		proxyLocks.m[groupID] = l
	}
	proxyLocks.Unlock()
	l.Lock()
	return l.Unlock
}

// proxyContainerName is the proxy of a group on a node.
func proxyContainerName(groupID string) string {
	return "autohost-dbproxy-" + groupID
}

// proxyDir holds the proxy's haproxy.cfg, which is its state: after a restart it forwards where it did.
func proxyDir(groupID string) string {
	return filepath.Join(paths.GetAutohostDir(), "dbproxy", groupID)
}

type dbProxyPayload struct {
	GroupID string `json:"group_id"`
	// Alias is the name apps use on Networks.
	Alias    string   `json:"alias"`
	Networks []string `json:"networks"`
	// PublishIP and PublishPort publish the proxy on this node's VPN address, for clients outside Docker.
	PublishIP   string `json:"publish_ip,omitempty"`
	PublishPort string `json:"publish_port,omitempty"`
	// TargetHost and TargetPort are where the primary is reached over the VPN.
	TargetHost string `json:"target_host,omitempty"`
	TargetPort string `json:"target_port,omitempty"`
	// Paused refuses new connections, for a group without a primary to send them to.
	Paused bool `json:"paused"`
}

type dbProxyResult struct {
	Container string `json:"container"`
	// Target is where the proxy forwards ("" when paused).
	Target string `json:"target"`
	Paused bool   `json:"paused"`
}

func validateProxyPayload(p *dbProxyPayload) error {
	if err := validateGroupID(p.GroupID); err != nil {
		return err
	}
	if !safeContainerName.MatchString(p.Alias) {
		return fmt.Errorf("invalid alias %q", p.Alias)
	}
	if len(p.Networks) > dbProxyMaxNets {
		return fmt.Errorf("at most %d networks", dbProxyMaxNets)
	}
	for i, n := range p.Networks {
		switch {
		case !safeContainerName.MatchString(n):
			return fmt.Errorf("invalid network name %q", n)
		case n == "bridge" || n == "host" || n == "none":
			return fmt.Errorf("network %s cannot hold a proxy: use a user-defined network", n)
		case strings.HasPrefix(n, "autohost-dbnet-"):
			return fmt.Errorf("network %s belongs to a database cluster", n)
		case slices.Contains(p.Networks[:i], n):
			return fmt.Errorf("network %s is listed twice", n)
		}
	}
	if (p.PublishIP == "") != (p.PublishPort == "") {
		return fmt.Errorf("publish_ip and publish_port go together")
	}
	if p.PublishIP != "" {
		ip := net.ParseIP(p.PublishIP)
		if ip == nil || ip.IsUnspecified() {
			return fmt.Errorf("invalid publish_ip %q: a proxy is only published on the node's VPN address", p.PublishIP)
		}
		if !safePort(p.PublishPort) {
			return fmt.Errorf("invalid publish_port")
		}
	}
	if len(p.Networks) == 0 && p.PublishIP == "" {
		return fmt.Errorf("the proxy needs a network or a published port to listen on")
	}
	if !p.Paused || p.TargetHost != "" || p.TargetPort != "" {
		if err := validateVPNAddress("target_host", p.TargetHost); err != nil {
			return err
		}
		if !safePort(p.TargetPort) {
			return fmt.Errorf("invalid target_port")
		}
	}
	return nil
}

// proxyConfig is the HAProxy configuration of a proxy: one listener and one server, the primary.
func proxyConfig(p *dbProxyPayload) string {
	target := dbProxyPausedTarget
	if p.TargetHost != "" {
		target = net.JoinHostPort(p.TargetHost, p.TargetPort)
	}
	server := "  server primary " + target
	if p.Paused {
		server += " disabled"
	}
	return `# Written by the AutoHost agent for database cluster ` + p.GroupID + `: changes are overwritten.
global
  maxconn 2000
  # A reload leaves the old process this long to finish, then it cuts the connections to the old target.
  hard-stop-after 5s

defaults
  mode tcp
  timeout connect 5s
  # PostgreSQL connections are long-lived.
  timeout client 1h
  timeout server 1h
  option clitcpka
  option srvtcpka

listen postgres
  bind :` + pgContainerPort + `
` + server + `
`
}

// parseProxyConfig reads a proxy's target back from its configuration.
func parseProxyConfig(cfg string) (target string, paused, ok bool) {
	for _, line := range strings.Split(cfg, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "server" && fields[1] == "primary" {
			paused = slices.Contains(fields[3:], "disabled")
			if fields[2] != dbProxyPausedTarget {
				target = fields[2]
			}
			return target, paused, true
		}
	}
	return "", false, false
}

// writeProxyConfig writes haproxy.cfg if it changed, replacing it in one step: the directory, not the
// file, is mounted, so the container sees the new file. It reports whether it changed.
func writeProxyConfig(groupID, cfg string) (bool, error) {
	dir := proxyDir(groupID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("create %s: %w", dir, err)
	}
	// HAProxy runs as its own user in the container: the configuration holds no secret and must be readable.
	if err := os.Chmod(dir, 0o755); err != nil {
		return false, err
	}
	path := filepath.Join(dir, "haproxy.cfg")
	if old, err := os.ReadFile(path); err == nil && string(old) == cfg {
		return false, nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(cfg), 0o644); err != nil {
		return false, fmt.Errorf("write proxy configuration: %w", err)
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, fmt.Errorf("write proxy configuration: %w", err)
	}
	return true, nil
}

// ─── db.proxy.apply ──────────────────────────────────────────────────────────

// DBProxyApply makes a group's proxy on this node what the payload describes: it creates it if missing,
// joins or leaves networks, publishes it, and points it at the target. Applying the same payload again
// changes nothing.
type DBProxyApply struct{}

func (c *DBProxyApply) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBProxyApply) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbProxyPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateProxyPayload(&req); err != nil {
		return "", err
	}
	defer lockProxy(req.GroupID)()
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	name := proxyContainerName(req.GroupID)

	info, err := cli.ContainerInspect(ctx, name)
	exists := err == nil
	if err != nil && !client.IsErrNotFound(err) {
		return "", fmt.Errorf("inspect proxy: %w", err)
	}
	if exists && !isGroupContainer(info, req.GroupID, "proxy") {
		return "", fmt.Errorf("container %s exists and is not this group's proxy", name)
	}

	changed, err := writeProxyConfig(req.GroupID, proxyConfig(&req))
	if err != nil {
		return "", err
	}

	// What docker run fixes for good (image, published port, whether it is on the default bridge) is changed
	// by creating the proxy again.
	if exists && (info.Config.Image != dbProxyImage || !proxyPublishMatches(info, &req) ||
		onlyDefaultBridge(info) != (len(req.Networks) == 0)) {
		if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", name).CombinedOutput(); err != nil {
			return "", fmt.Errorf("replace proxy: %w: %s", err, strings.TrimSpace(string(out)))
		}
		exists = false
	}

	switch {
	case !exists:
		if err := runProxy(ctx, &req); err != nil {
			return "", err
		}
	default:
		if err := syncProxyNetworks(ctx, info, &req); err != nil {
			return "", err
		}
		running := info.State != nil && info.State.Running
		if !running {
			if out, err := exec.CommandContext(ctx, "docker", "start", name).CombinedOutput(); err != nil {
				return "", fmt.Errorf("start proxy: %w: %s", err, strings.TrimSpace(string(out)))
			}
		} else if changed {
			// The image's master process reloads on SIGHUP.
			if out, err := exec.CommandContext(ctx, "docker", "kill", "-s", "HUP", name).CombinedOutput(); err != nil {
				return "", fmt.Errorf("reload proxy: %w: %s", err, strings.TrimSpace(string(out)))
			}
		}
	}

	res := dbProxyResult{Container: name, Paused: req.Paused}
	if req.TargetHost != "" {
		res.Target = net.JoinHostPort(req.TargetHost, req.TargetPort)
	}
	out, _ := json.Marshal(res)
	return string(out), nil
}

func runProxy(ctx context.Context, req *dbProxyPayload) error {
	name := proxyContainerName(req.GroupID)
	args := []string{"run", "-d", "--name", name, "--restart", "unless-stopped",
		"--label", dbReplicaGroupLabel + "=" + req.GroupID, "--label", dbReplicaRoleLabel + "=proxy",
		"-v", proxyDir(req.GroupID) + ":" + dbProxyConfigDir + ":ro"}
	if len(req.Networks) > 0 {
		args = append(args, "--network", req.Networks[0], "--network-alias", req.Alias)
	}
	if req.PublishIP != "" {
		args = append(args, "-p", req.PublishIP+":"+req.PublishPort+":"+pgContainerPort)
	}
	args = append(args, dbProxyImage)
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("start proxy: %w: %s", err, strings.TrimSpace(string(out)))
	}
	for _, n := range req.Networks[min(1, len(req.Networks)):] {
		if err := connectProxy(ctx, name, n, req.Alias); err != nil {
			return err
		}
	}
	return nil
}

// syncProxyNetworks joins the networks the proxy is missing (or where its alias changed) and leaves the
// others.
func syncProxyNetworks(ctx context.Context, info types.ContainerJSON, req *dbProxyPayload) error {
	name := proxyContainerName(req.GroupID)
	attached := map[string][]string{}
	if info.NetworkSettings != nil {
		for n, ep := range info.NetworkSettings.Networks {
			if ep != nil {
				attached[n] = append(slices.Clone(ep.Aliases), ep.DNSNames...)
			} else {
				attached[n] = nil
			}
		}
	}
	for _, n := range req.Networks {
		aliases, ok := attached[n]
		if ok && slices.Contains(aliases, req.Alias) {
			continue
		}
		if ok {
			if err := disconnectProxy(ctx, name, n); err != nil {
				return err
			}
		}
		if err := connectProxy(ctx, name, n, req.Alias); err != nil {
			return err
		}
	}
	for n := range attached {
		if !slices.Contains(req.Networks, n) && !(n == "bridge" && len(req.Networks) == 0) {
			if err := disconnectProxy(ctx, name, n); err != nil {
				return err
			}
		}
	}
	return nil
}

func connectProxy(ctx context.Context, container, network, alias string) error {
	if out, err := exec.CommandContext(ctx, "docker", "network", "connect", "--alias", alias, network, container).CombinedOutput(); err != nil {
		return fmt.Errorf("join network %s: %w: %s", network, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func disconnectProxy(ctx context.Context, container, network string) error {
	if out, err := exec.CommandContext(ctx, "docker", "network", "disconnect", network, container).CombinedOutput(); err != nil {
		return fmt.Errorf("leave network %s: %w: %s", network, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func isGroupContainer(info types.ContainerJSON, groupID, role string) bool {
	return info.Config != nil && info.Config.Labels[dbReplicaGroupLabel] == groupID && info.Config.Labels[dbReplicaRoleLabel] == role
}

// proxyPublishMatches says whether the proxy is published where the payload asks, or not at all.
func proxyPublishMatches(info types.ContainerJSON, req *dbProxyPayload) bool {
	var bindings []string
	if info.HostConfig != nil {
		for port, bs := range info.HostConfig.PortBindings {
			for _, b := range bs {
				bindings = append(bindings, string(port)+"="+b.HostIP+":"+b.HostPort)
			}
		}
	}
	if req.PublishIP == "" {
		return len(bindings) == 0
	}
	return len(bindings) == 1 && bindings[0] == pgContainerPort+"/tcp="+req.PublishIP+":"+req.PublishPort
}

func onlyDefaultBridge(info types.ContainerJSON) bool {
	if info.NetworkSettings == nil {
		return false
	}
	_, onBridge := info.NetworkSettings.Networks["bridge"]
	return onBridge && len(info.NetworkSettings.Networks) == 1
}

// ─── db.proxy.remove ─────────────────────────────────────────────────────────

// DBProxyRemove deletes a group's proxy on this node and its configuration.
type DBProxyRemove struct{}

func (c *DBProxyRemove) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBProxyRemove) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req struct {
		GroupID string `json:"group_id"`
	}
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	defer lockProxy(req.GroupID)()
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	name := proxyContainerName(req.GroupID)
	info, err := cli.ContainerInspect(ctx, name)
	switch {
	case err == nil && !isGroupContainer(info, req.GroupID, "proxy"):
		return "", fmt.Errorf("container %s is not this group's proxy", name)
	case err == nil:
		if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", name).CombinedOutput(); err != nil {
			return "", fmt.Errorf("remove proxy: %w: %s", err, strings.TrimSpace(string(out)))
		}
	case !client.IsErrNotFound(err):
		return "", fmt.Errorf("inspect proxy: %w", err)
	}
	if err := os.RemoveAll(proxyDir(req.GroupID)); err != nil {
		return "", fmt.Errorf("remove proxy configuration: %w", err)
	}
	return `{"removed":true}`, nil
}

// proxyStatus reports a group's proxy on this node, for db.replication.status with role proxy.
func proxyStatus(ctx context.Context, cli *client.Client, groupID string, res *dbStatusResult) {
	info, err := cli.ContainerInspect(ctx, proxyContainerName(groupID))
	if err != nil || !isGroupContainer(info, groupID, "proxy") {
		return
	}
	res.Running = info.State != nil && info.State.Running
	cfg, err := os.ReadFile(filepath.Join(proxyDir(groupID), "haproxy.cfg"))
	if err != nil {
		return
	}
	res.ProxyTarget, res.ProxyPaused, _ = parseProxyConfig(string(cfg))
}
