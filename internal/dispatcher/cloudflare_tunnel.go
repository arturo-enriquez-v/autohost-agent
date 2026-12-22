// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"encoding/json"
	"fmt"

	"autohost-agent/internal/adapters/cloudflared"
)

// The node's Cloudflare Tunnel (see internal/adapters/cloudflared). Every command answers with the tunnel's
// status as JSON, also when it fails, so the API can show what happened.

// tunnel is the manager the commands use (replaced in tests).
var tunnel = cloudflared.Default

func tunnelOutput(st cloudflared.Status, err error) (string, error) {
	data, mErr := json.Marshal(st)
	if mErr != nil {
		return "", fmt.Errorf("encode tunnel status: %w", mErr)
	}
	return string(data), err
}

// CloudflareLogin starts `cloudflared tunnel login` and answers with the authorization link.
type CloudflareLogin struct{}

func (c *CloudflareLogin) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *CloudflareLogin) ExecuteWithOutput(ctx context.Context, _ map[string]any) (string, error) {
	return tunnelOutput(tunnel().StartLogin(ctx))
}

// CloudflareStatus reports the tunnel's state.
type CloudflareStatus struct{}

func (c *CloudflareStatus) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *CloudflareStatus) ExecuteWithOutput(ctx context.Context, _ map[string]any) (string, error) {
	return tunnelOutput(tunnel().Status(ctx), nil)
}

type cloudflareApplyPayload struct {
	// Routes is the whole list the tunnel serves after the job: hostnames missing from it are removed.
	Routes []struct {
		Hostname string `json:"hostname"`
		Port     int    `json:"port"`
	} `json:"routes"`
}

// CloudflareApply sets the hostnames the tunnel publishes and the local port of each.
type CloudflareApply struct{}

func (c *CloudflareApply) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *CloudflareApply) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req cloudflareApplyPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", fmt.Errorf("cloudflare.apply: %w", err)
	}
	routes := make([]cloudflared.Route, 0, len(req.Routes))
	for _, r := range req.Routes {
		if name, forbidden := forbiddenUpstreamPorts[r.Port]; forbidden {
			return "", fmt.Errorf("cloudflare.apply: port %d is reserved for %s and cannot be published", r.Port, name)
		}
		routes = append(routes, cloudflared.Route{Hostname: r.Hostname, Port: r.Port})
	}
	if err := cloudflared.ValidateRoutes(routes); err != nil {
		return "", fmt.Errorf("cloudflare.apply: %w", err)
	}
	return tunnelOutput(tunnel().Apply(ctx, routes))
}

// CloudflareDisconnect stops the tunnel and forgets the Cloudflare login.
type CloudflareDisconnect struct{}

func (c *CloudflareDisconnect) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *CloudflareDisconnect) ExecuteWithOutput(ctx context.Context, _ map[string]any) (string, error) {
	return tunnelOutput(tunnel().Disconnect(ctx))
}
