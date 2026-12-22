// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package cloudflared

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// apiBase is Cloudflare's API (var for tests).
var apiBase = "https://api.cloudflare.com/client/v4"

// originToken is what `cloudflared tunnel login` stores in cert.pem: the authorized zone and an API token
// limited to it, which cloudflared itself uses to create DNS records.
type originToken struct {
	ZoneID    string `json:"zoneID"`
	AccountID string `json:"accountID"`
	APIToken  string `json:"apiToken"`
}

// readOriginToken decodes the token block of cert.pem.
func readOriginToken(certPath string) (*originToken, error) {
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return nil, err
	}
	rest := raw
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, errors.New("cert.pem has no tunnel token")
		}
		var tok originToken
		if err := json.Unmarshal(block.Bytes, &tok); err != nil {
			if decoded, err2 := base64.StdEncoding.DecodeString(string(block.Bytes)); err2 == nil {
				_ = json.Unmarshal(decoded, &tok)
			}
		}
		if tok.ZoneID != "" && tok.APIToken != "" {
			return &tok, nil
		}
	}
}

func (m *Manager) cfRequest(ctx context.Context, tok *originToken, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(apiBase, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok.APIToken)
	resp, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("cloudflare API %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// zoneName asks Cloudflare for the name of the zone authorized in cert.pem.
func (m *Manager) zoneName(ctx context.Context) (string, error) {
	tok, err := readOriginToken(m.certPath())
	if err != nil {
		return "", err
	}
	var zone struct {
		Result struct {
			Name string `json:"name"`
		} `json:"result"`
	}
	if err := m.cfRequest(ctx, tok, http.MethodGet, "/zones/"+url.PathEscape(tok.ZoneID), &zone); err != nil {
		return "", err
	}
	name := strings.ToLower(strings.TrimSpace(zone.Result.Name))
	if !ValidHostname(name) {
		return "", fmt.Errorf("cloudflare returned an invalid zone name %q", name)
	}
	return name, nil
}

// deleteTunnelCNAME removes the CNAME of hostname only if it points at tunnelID: a record the user changed
// to point elsewhere is left alone.
func (m *Manager) deleteTunnelCNAME(ctx context.Context, hostname, tunnelID string) error {
	tok, err := readOriginToken(m.certPath())
	if err != nil {
		return err
	}
	q := url.Values{"type": {"CNAME"}, "name": {hostname}}
	var list struct {
		Result []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		} `json:"result"`
	}
	base := "/zones/" + url.PathEscape(tok.ZoneID) + "/dns_records"
	if err := m.cfRequest(ctx, tok, http.MethodGet, base+"?"+q.Encode(), &list); err != nil {
		return err
	}
	target := tunnelID + ".cfargotunnel.com"
	for _, rec := range list.Result {
		if strings.EqualFold(strings.TrimSuffix(rec.Content, "."), target) {
			if err := m.cfRequest(ctx, tok, http.MethodDelete, base+"/"+url.PathEscape(rec.ID), nil); err != nil {
				return err
			}
		}
	}
	return nil
}
