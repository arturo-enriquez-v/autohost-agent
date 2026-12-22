// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package cloudflared

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MaxRoutes caps the hostnames one node's tunnel serves.
const MaxRoutes = 100

var (
	hostnameRe = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	uuidRe     = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
)

// Route publishes a hostname of the connected zone on a local port of the node.
type Route struct {
	Hostname string `json:"hostname"`
	Port     int    `json:"port"`
	// DNSConfigured is true once the hostname's CNAME points at this node's tunnel.
	DNSConfigured bool `json:"dns_configured"`
	// DNSMessage is cloudflared's answer to the last DNS change, or why it was not made.
	DNSMessage string `json:"dns_message,omitempty"`
}

// ValidHostname reports whether s is a lowercase DNS hostname (no wildcards).
func ValidHostname(s string) bool { return len(s) <= 253 && hostnameRe.MatchString(s) }

// ValidateRoutes checks a desired route list: valid hostnames, ports in range and no hostname twice.
func ValidateRoutes(routes []Route) error {
	if len(routes) > MaxRoutes {
		return fmt.Errorf("at most %d routes", MaxRoutes)
	}
	seen := make(map[string]bool, len(routes))
	for _, r := range routes {
		if !ValidHostname(r.Hostname) {
			return fmt.Errorf("invalid hostname %q", r.Hostname)
		}
		if r.Port < 1 || r.Port > 65535 {
			return fmt.Errorf("invalid port %d for %s", r.Port, r.Hostname)
		}
		if seen[r.Hostname] {
			return fmt.Errorf("hostname %s is listed twice", r.Hostname)
		}
		seen[r.Hostname] = true
	}
	return nil
}

// InZone reports whether hostname is the zone or one of its subdomains.
func InZone(hostname, zone string) bool {
	return zone != "" && (hostname == zone || strings.HasSuffix(hostname, "."+zone))
}

// BuildConfig renders config.yml for a locally managed tunnel: every route goes to 127.0.0.1 on its port
// and anything else gets a 404. Routes are validated again because their values end up in YAML.
func BuildConfig(tunnelID, credentialsFile string, routes []Route) (string, error) {
	if !uuidRe.MatchString(tunnelID) || len(tunnelID) != 36 {
		return "", fmt.Errorf("invalid tunnel id %q", tunnelID)
	}
	if err := ValidateRoutes(routes); err != nil {
		return "", err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "tunnel: %s\n", tunnelID)
	fmt.Fprintf(&sb, "credentials-file: %s\n", strconv.Quote(credentialsFile))
	sb.WriteString("ingress:\n")
	for _, r := range routes {
		fmt.Fprintf(&sb, "  - hostname: %s\n", r.Hostname)
		fmt.Fprintf(&sb, "    service: http://127.0.0.1:%d\n", r.Port)
	}
	sb.WriteString("  - service: http_status:404\n")
	return sb.String(), nil
}
