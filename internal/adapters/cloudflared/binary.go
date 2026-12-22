// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package cloudflared

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Pinned cloudflared release downloaded when no system binary is installed. The SHA-256 values come from the
// release notes and were verified against the downloaded assets (same release as the API). To use another
// release set both CLOUDFLARED_VERSION and CLOUDFLARED_SHA256 (hash of the binary for this host's architecture).
const pinnedVersion = "2026.10.7"

var pinnedSHA256 = map[string]string{
	"amd64": "1f99fb518b83dec2ba8d870a7cc991d82a77e6196295a3d2754ba17ab9f91872",
	"arm64": "3df43aedc9ff291d1735b5cb576cb97e0b157488796db2e32b28aecabb445775",
	"arm":   "74f690f6707182839b63e0465726c7776dd63f0a174390b911d5d71f35cab94e",
}

var (
	sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionRe   = regexp.MustCompile(`^[0-9A-Za-z._-]{1,40}$`)
)

// downloadBase is the release download URL prefix (var for tests).
var downloadBase = "https://github.com/cloudflare/cloudflared/releases/download"

// maxBinarySize caps the download (current binaries are ~40 MB).
const maxBinarySize = 200 << 20

// systemBinaries are trusted as installed by the node's administrator.
var systemBinaries = []string{"/usr/local/bin/cloudflared", "/usr/bin/cloudflared"}

// release returns the version, architecture and expected SHA-256 of the binary to download.
func release() (version, arch, sum string, err error) {
	switch runtime.GOARCH {
	case "amd64", "arm64", "arm":
		arch = runtime.GOARCH
	default:
		return "", "", "", fmt.Errorf("no cloudflared binary available for architecture %s; install cloudflared manually", runtime.GOARCH)
	}
	envVersion := strings.TrimSpace(os.Getenv("CLOUDFLARED_VERSION"))
	envSum := strings.ToLower(strings.TrimSpace(os.Getenv("CLOUDFLARED_SHA256")))
	switch {
	case envVersion == "" && envSum == "":
		return pinnedVersion, arch, pinnedSHA256[arch], nil
	case envVersion == "" || envSum == "":
		return "", "", "", errors.New("CLOUDFLARED_VERSION and CLOUDFLARED_SHA256 must be set together")
	case !sha256HexRe.MatchString(envSum):
		return "", "", "", errors.New("CLOUDFLARED_SHA256 must be a hex-encoded SHA-256")
	case !versionRe.MatchString(envVersion):
		return "", "", "", errors.New("invalid CLOUDFLARED_VERSION")
	}
	return envVersion, arch, envSum, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// installedBinary returns a cloudflared binary that can run without downloading anything: a system binary,
// or the verified download in binDir.
func installedBinary(binDir string) (string, bool) {
	if p, err := exec.LookPath("cloudflared"); err == nil && p != "" {
		return p, true
	}
	for _, candidate := range systemBinaries {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	_, _, wantSum, err := release()
	if err != nil {
		return "", false
	}
	p := filepath.Join(binDir, "cloudflared")
	if got, err := fileSHA256(p); err == nil && got == wantSum {
		return p, true
	}
	return "", false
}

// ensureBinary returns a cloudflared binary to run, downloading the pinned release into binDir (and checking
// its SHA-256 before it is ever executed) when none is installed. A download that does not match the expected
// hash is replaced.
func ensureBinary(binDir string) (string, error) {
	if p, ok := installedBinary(binDir); ok {
		return p, nil
	}
	version, arch, wantSum, err := release()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return "", err
	}
	destPath := filepath.Join(binDir, "cloudflared")

	dlURL := fmt.Sprintf("%s/%s/cloudflared-linux-%s", strings.TrimRight(downloadBase, "/"), version, arch)
	log.Printf("[cloudflared] downloading %s from %s", version, dlURL)
	resp, err := (&http.Client{Timeout: 3 * time.Minute}).Get(dlURL)
	if err != nil {
		return "", fmt.Errorf("download cloudflared: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download cloudflared returned HTTP %d", resp.StatusCode)
	}

	tmp, err := os.CreateTemp(binDir, ".cloudflared-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op after a successful rename

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxBinarySize+1))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("download cloudflared: %w", err)
	}
	if n > maxBinarySize {
		return "", fmt.Errorf("download cloudflared: file exceeds %d bytes", maxBinarySize)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSum {
		return "", fmt.Errorf("cloudflared %s checksum mismatch: expected %s, got %s; refusing to install", version, wantSum, got)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return "", err
	}
	log.Printf("[cloudflared] installed %s at %s (SHA-256 verified)", version, destPath)
	return destPath, nil
}
