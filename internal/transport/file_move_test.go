// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package transport

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func checkCopiedTree(t *testing.T, dst string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dst, "sub", "a.txt"))
	if err != nil || string(b) != "hello" {
		t.Fatalf("sub/a.txt = %q, %v", b, err)
	}
	info, err := os.Stat(filepath.Join(dst, "run.sh"))
	if err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("run.sh mode = %v, %v; want 0750", info.Mode().Perm(), err)
	}
	if link, err := os.Readlink(filepath.Join(dst, "link")); err != nil || link != "sub/a.txt" {
		t.Fatalf("link = %q, %v; want a symlink to sub/a.txt", link, err)
	}
}

func makeTree(t *testing.T, src string) {
	t.Helper()
	writeFile(t, filepath.Join(src, "sub", "a.txt"), "hello", 0o644)
	writeFile(t, filepath.Join(src, "run.sh"), "#!/bin/sh", 0o750)
	if err := os.Symlink("sub/a.txt", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
}

func TestCopyTree(t *testing.T) {
	tmp := t.TempDir()
	src, dst := filepath.Join(tmp, "src"), filepath.Join(tmp, "dst")
	makeTree(t, src)
	if err := copyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	checkCopiedTree(t, dst)
	if _, err := os.Stat(src); err != nil {
		t.Fatal("copyTree must leave the source in place")
	}
}

// A real move between filesystems, when the test machine has a tmpfs on another device.
func TestMoveFileAcrossDevices(t *testing.T) {
	other, err := os.MkdirTemp("/dev/shm", "autohost-move-")
	if err != nil {
		t.Skip("no /dev/shm to move across devices")
	}
	defer os.RemoveAll(other)
	tmp := t.TempDir()
	var a, b syscall.Stat_t
	if syscall.Stat(tmp, &a) != nil || syscall.Stat(other, &b) != nil || a.Dev == b.Dev {
		t.Skip("/dev/shm is on the same device as the temp dir")
	}

	src, dst := filepath.Join(tmp, "src"), filepath.Join(other, "dst")
	makeTree(t, src)
	if err := os.Rename(src, dst); !errorsIsEXDEV(err) {
		t.Fatalf("expected a plain rename to fail with EXDEV, got %v", err)
	}
	if err := moveFile(src, dst); err != nil {
		t.Fatal(err)
	}
	checkCopiedTree(t, dst)
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Fatalf("source still exists after the move: %v", err)
	}
}

func errorsIsEXDEV(err error) bool {
	le, ok := err.(*os.LinkError)
	return ok && le.Err == syscall.EXDEV
}
