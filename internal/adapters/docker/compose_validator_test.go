// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package docker

import (
	"errors"
	"testing"
)

func TestValidateCompose_LegitimateApp(t *testing.T) {
	compose := `
version: '3.8'
services:
  web:
    image: nginx:alpine
    ports:
      - "8080:80"
    volumes:
      - ./data:/usr/share/nginx/html
      - app_cache:/var/cache/nginx
volumes:
  app_cache:
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err != nil {
		t.Fatalf("expected valid compose, got error: %v", err)
	}
}

func TestValidateCompose_PrivilegedForbidden(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    privileged: true
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenPrivileged) {
		t.Fatalf("expected ErrForbiddenPrivileged, got: %v", err)
	}
}

func TestValidateCompose_HostPidForbidden(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    pid: host
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenNamespace) {
		t.Fatalf("expected ErrForbiddenNamespace, got: %v", err)
	}
}

func TestValidateCompose_NetworkHostForbidden(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    network_mode: host
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenNamespace) {
		t.Fatalf("expected ErrForbiddenNamespace, got: %v", err)
	}
}

func TestValidateCompose_DangerousCapAdd(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    cap_add:
      - SYS_ADMIN
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenCapability) {
		t.Fatalf("expected ErrForbiddenCapability, got: %v", err)
	}
}

func TestValidateCompose_DevicesForbidden(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    devices:
      - /dev/sda:/dev/sda
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenDevice) {
		t.Fatalf("expected ErrForbiddenDevice, got: %v", err)
	}
}

func TestValidateCompose_HomelabHardwarePassthroughAllowed(t *testing.T) {
	compose := `
version: '3.8'
services:
  jellyfin:
    image: lscr.io/linuxserver/jellyfin:latest
    devices:
      - /dev/dri:/dev/dri
      - /dev/ttyUSB0:/dev/ttyUSB0
    cap_add:
      - NET_ADMIN
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/jellyfin")
	if err != nil {
		t.Fatalf("expected homelab GPU/USB passthrough to be allowed, got error: %v", err)
	}
}

func TestValidateCompose_SecurityOptUnconfined(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    security_opt:
      - seccomp:unconfined
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenSecurityOpt) {
		t.Fatalf("expected ErrForbiddenSecurityOpt, got: %v", err)
	}
}

func TestValidateCompose_SensitiveVolumeMountRoot(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    volumes:
      - /:/host
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenVolume) {
		t.Fatalf("expected ErrForbiddenVolume, got: %v", err)
	}
}

func TestValidateCompose_SensitiveVolumeDockerSock(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenVolume) {
		t.Fatalf("expected ErrForbiddenVolume, got: %v", err)
	}
}

func TestValidateCompose_PathTraversalVolume(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    volumes:
      - ../../../../etc:/target_etc
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenVolume) {
		t.Fatalf("expected ErrForbiddenVolume, got: %v", err)
	}
}

func TestValidateCompose_LongSyntaxBindEscape(t *testing.T) {
	compose := `
version: '3.8'
services:
  evil:
    image: alpine
    volumes:
      - type: bind
        source: /etc/shadow
        target: /app/shadow
`
	err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp")
	if err == nil || !errors.Is(err, ErrForbiddenVolume) {
		t.Fatalf("expected ErrForbiddenVolume, got: %v", err)
	}
}

// Only the capabilities in the allowlist pass, with or without the CAP_ prefix and in any case.
func TestValidateCompose_CapabilityAllowlist(t *testing.T) {
	compose := func(cap string) string {
		return "services:\n  app:\n    image: alpine\n    cap_add:\n      - " + cap + "\n"
	}
	for _, ok := range []string{"NET_ADMIN", "cap_net_raw", " CHOWN ", "SYS_NICE"} {
		if err := ValidateCompose(compose(ok), "/var/lib/autohost/apps/myapp"); err != nil {
			t.Errorf("%q: unexpected error %v", ok, err)
		}
	}
	// Not in the old denylist, but each one reaches the host.
	for _, bad := range []string{"BPF", "PERFMON", "SYSLOG", "LINUX_IMMUTABLE", "CAP_SETFCAP", "CHECKPOINT_RESTORE", "SYS_ADMIN", "ALL"} {
		if err := ValidateCompose(compose(bad), "/var/lib/autohost/apps/myapp"); !errors.Is(err, ErrForbiddenCapability) {
			t.Errorf("%q: expected ErrForbiddenCapability, got %v", bad, err)
		}
	}
}

func TestValidateCompose_HostUsernsAndCgroupForbidden(t *testing.T) {
	for _, opt := range []string{"userns_mode: host", "cgroup: host"} {
		compose := "services:\n  app:\n    image: alpine\n    " + opt + "\n"
		if err := ValidateCompose(compose, "/var/lib/autohost/apps/myapp"); !errors.Is(err, ErrForbiddenNamespace) {
			t.Errorf("%q: expected ErrForbiddenNamespace, got %v", opt, err)
		}
	}
}
