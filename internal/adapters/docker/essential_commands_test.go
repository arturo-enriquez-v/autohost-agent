// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package docker

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTailOutput(t *testing.T) {
	t.Run("short output is kept whole", func(t *testing.T) {
		got := tailOutput("Network created\n\nError: port is already allocated\n", 20, 4000)
		if got != "Network created\nError: port is already allocated" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("keeps the last lines of a long pull", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 500; i++ {
			fmt.Fprintf(&b, "layer %d Downloading [=>   ] 1MB/20MB\rlayer %d Pull complete\n", i, i)
		}
		b.WriteString("Error response from daemon: network autohost_net not found\n")
		got := tailOutput(b.String(), 3, 4000)
		want := "...\nlayer 498 Pull complete\nlayer 499 Pull complete\nError response from daemon: network autohost_net not found"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("caps the size at a line boundary", func(t *testing.T) {
		got := tailOutput(strings.Repeat("x", 50)+"\n"+strings.Repeat("y", 50)+"\nfinal error", 20, 70)
		if got != "...\n"+strings.Repeat("y", 50)+"\nfinal error" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("a single long line stays valid UTF-8", func(t *testing.T) {
		got := tailOutput(strings.Repeat("ñ", 100), 20, 51)
		if !utf8.ValidString(got) || len(got) > len("...\n")+51 {
			t.Errorf("got %q", got)
		}
	})
}
