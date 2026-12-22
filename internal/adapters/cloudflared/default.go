// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package cloudflared

import (
	"path/filepath"
	"sync"

	"autohost-agent/internal/platform/paths"
)

// Default is the node's tunnel manager, under <autohost dir>/cloudflared. It is created on first use.
var Default = sync.OnceValue(func() *Manager {
	return New(filepath.Join(paths.GetAutohostDir(), "cloudflared"))
})
