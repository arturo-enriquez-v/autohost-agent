// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Client handles HTTP communication with the Autohost API.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient creates a new API client.
func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: baseURL,
		token:   token,
		http: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// post performs an authenticated POST request to the given path.
func (c *Client) post(ctx context.Context, path string, body any) error {
	bs, err := json.Marshal(body)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(bs))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")

	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return &ErrStatus{Code: resp.StatusCode}
	}

	return nil
}

// ReportVersion notifies the API of the agent's current version.
// Called once at startup so the frontend always reflects the running version.
func (c *Client) ReportVersion(ctx context.Context, version string) error {
	return c.post(ctx, EndpointVersionReport, map[string]string{"version": version})
}

// RenewedCertificate is the API response to a client certificate renewal.
type RenewedCertificate struct {
	ClientCertPEM string `json:"client_cert"`
	CACertPEM     string `json:"ca_cert"`
	ExpiresAt     string `json:"expires_at"`
}

// RenewClientCert sends a CSR to the API and returns the newly signed mTLS client certificate.
// It authenticates with the node token.
func (c *Client) RenewClientCert(ctx context.Context, csrPEM string) (*RenewedCertificate, error) {
	bs, err := json.Marshal(map[string]string{"csr_pem": csrPEM})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+EndpointRenewCert, bytes.NewReader(bs))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, &ErrStatus{Code: resp.StatusCode}
	}
	var out RenewedCertificate
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}
