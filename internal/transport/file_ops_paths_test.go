// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package transport

import (
	"context"
	"strings"
	"testing"

	pb "autohost-agent/internal/transport/nodepb"
)

// File operation errors must not reveal where the shared folder lives on the host.
func TestExecuteLocalFileOpHidesHostPaths(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AUTOHOST_SHARED_DIR", tmp)

	resp := executeLocalFileOp(context.Background(), &pb.FileOperationRequestPayload{
		RequestId: "r", OpType: pb.FileOpType_FILE_OP_RENAME, Path: "/docs/missing.txt", DestPath: "/other.txt",
	})
	if resp.GetSuccess() {
		t.Fatal("renaming a missing file succeeded")
	}
	if strings.Contains(resp.GetError(), tmp) {
		t.Fatalf("error leaks the host path: %q", resp.GetError())
	}
	if !strings.Contains(resp.GetError(), "/docs/missing.txt") {
		t.Errorf("error should name the path inside the shared folder: %q", resp.GetError())
	}
}

func TestHideSharedRoot(t *testing.T) {
	got := hideSharedRoot("rename /srv/shared/a /srv/shared/b/c: no such file; init /srv/shared failed", "/srv/shared")
	want := "rename /a /b/c: no such file; init / failed"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := hideSharedRoot("rename /a /b: x", "/"); got != "rename /a /b: x" {
		t.Errorf("a root of / must leave the message alone, got %q", got)
	}
}
