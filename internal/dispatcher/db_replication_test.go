// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

const testGroupID = "3f2a9c1e-4b5d-4e6f-8a7b-9c0d1e2f3a4b"

// testSCRAMVerifier builds the verifier PostgreSQL stores for a password (RFC 7677), as the API does.
func testSCRAMVerifier(t *testing.T, password string) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	salted, err := pbkdf2.Key(sha256.New, password, salt, 4096, 32)
	if err != nil {
		t.Fatal(err)
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	clientKey := mac(salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	b64 := base64.StdEncoding.EncodeToString
	return "SCRAM-SHA-256$4096:" + b64(salt) + "$" + b64(stored[:]) + ":" + b64(mac(salted, "Server Key"))
}

func TestReplicationNames(t *testing.T) {
	if got := replicationSlot(testGroupID); got != "autohost_3f2a9c1e_4b5d_4e6f_8a7b_9c0d1e2f3a4b" || len(got) > 63 {
		t.Fatalf("slot %q", got)
	}
	for _, bad := range []string{"", "x", strings.ToUpper(testGroupID), testGroupID + "'"} {
		if validateGroupID(bad) == nil {
			t.Fatalf("group id %q accepted", bad)
		}
	}
}

func TestSCRAMVerifierFormat(t *testing.T) {
	if v := testSCRAMVerifier(t, "s3cret"); !scramVerifier.MatchString(v) {
		t.Fatalf("verifier %q rejected", v)
	}
	for _, bad := range []string{"s3cret", "md5abc", "SCRAM-SHA-256$4096:a$b:c'; DROP ROLE x; --"} {
		if scramVerifier.MatchString(bad) {
			t.Fatalf("%q accepted as a verifier", bad)
		}
	}
}

func TestHBAEditing(t *testing.T) {
	original := "# TYPE DATABASE USER ADDRESS METHOD\nlocal all all trust\nhost all all all scram-sha-256\n"
	line := hbaReplicationLine(testGroupID, "100.64.0.7")
	if line != "host replication autohost_replicator 100.64.0.7/32 scram-sha-256 # autohost:"+testGroupID {
		t.Fatalf("line %q", line)
	}

	added := hbaWithGroupLine(original, testGroupID, line)
	if !strings.HasPrefix(added, line+"\n") {
		t.Fatal("the group's rule must come first")
	}
	// Re-adding replaces the rule instead of piling them up.
	moved := hbaWithGroupLine(added, testGroupID, hbaReplicationLine(testGroupID, "172.18.0.5"))
	if strings.Count(moved, "# autohost:") != 1 || !strings.Contains(moved, "172.18.0.5/32") {
		t.Fatalf("rule not replaced:\n%s", moved)
	}
	if got := hbaWithoutGroup(moved, testGroupID); got != original {
		t.Fatalf("removal left %q", got)
	}

	other := hbaWithGroupLine(added, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", hbaReplicationLine("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "100.64.0.9"))
	if !hbaHasOtherGroups(other, testGroupID) || hbaHasOtherGroups(added, testGroupID) {
		t.Fatal("other groups not detected")
	}
	if strings.Contains(hbaWithoutGroup(other, testGroupID), "100.64.0.7") || !strings.Contains(hbaWithoutGroup(other, testGroupID), "100.64.0.9") {
		t.Fatal("removing a group must keep the others")
	}
}

func TestValidateServerArgs(t *testing.T) {
	for _, ok := range [][]string{nil, {"postgres"}, {"postgres", "-c", "max_connections=200", "-c", "shared_buffers=256MB"}, {"postgres", "--max_connections=200"}} {
		if err := validateServerArgs(ok); err != nil {
			t.Fatalf("%v: %v", ok, err)
		}
	}
	for _, bad := range [][]string{{"sh", "-c", "id"}, {"postgres", "-D", "/etc"}, {"postgres", "-c", "archive_command=$(id)"}, {"postgres", "-c"},
		{"postgres", "-c", "archive_command=rm -rf /var/lib/postgresql"}, {"postgres", "--restore_command=cp x y"}} {
		if err := validateServerArgs(bad); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
}

func TestValidateReplicaCreate(t *testing.T) {
	valid := func() dbReplicaCreatePayload {
		return dbReplicaCreatePayload{
			GroupID: testGroupID, Container: "db-replica",
			Image:  "postgres@sha256:" + strings.Repeat("a", 64),
			PGData: "/var/lib/postgresql/data/pgdata", DataMount: "/var/lib/postgresql/data",
			AdminUser: "app", PrimaryHost: "100.64.0.2", PrimaryPort: "5432",
			Password: strings.Repeat("x", 32),
		}
	}
	r := valid()
	if err := validateReplicaCreate(&r); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*dbReplicaCreatePayload){
		"image by tag":         func(r *dbReplicaCreatePayload) { r.Image = "postgres:16" },
		"pgdata outside mount": func(r *dbReplicaCreatePayload) { r.PGData = "/etc" },
		"pgdata traversal":     func(r *dbReplicaCreatePayload) { r.PGData = "/var/lib/postgresql/data/../../../etc" },
		"host name":            func(r *dbReplicaCreatePayload) { r.PrimaryHost = "evil.example" },
		"port":                 func(r *dbReplicaCreatePayload) { r.PrimaryPort = "5432 user=x" },
		"password quote":       func(r *dbReplicaCreatePayload) { r.Password = strings.Repeat("x", 30) + "' " },
		"admin user":           func(r *dbReplicaCreatePayload) { r.AdminUser = "a b" },
		"server args":          func(r *dbReplicaCreatePayload) { r.ServerArgs = []string{"bash"} },
	}
	for name, mutate := range cases {
		r := valid()
		mutate(&r)
		if validateReplicaCreate(&r) == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestReachablePort(t *testing.T) {
	if got := reachablePort([]dbPublishedPort{{HostIP: "127.0.0.1", HostPort: "5432"}}, "100.64.0.2"); got != "" {
		t.Fatalf("a localhost-only port is not reachable over the VPN, got %q", got)
	}
	if got := reachablePort([]dbPublishedPort{{HostIP: "127.0.0.1", HostPort: "1"}, {HostIP: "0.0.0.0", HostPort: "5433"}}, "100.64.0.2"); got != "5433" {
		t.Fatalf("got %q", got)
	}
	if got := reachablePort([]dbPublishedPort{{HostIP: "100.64.0.2", HostPort: "6000"}}, "100.64.0.2"); got != "6000" {
		t.Fatalf("got %q", got)
	}
}

func TestCheckReplicablePrimary(t *testing.T) {
	ok := dbInspectResult{Container: "db", Running: true, Superuser: true, VersionNum: 160004, WalLevel: "replica", MaxWalSenders: 10, MaxReplicationSlot: 10}
	if err := checkReplicablePrimary(&ok, true, "autohost_x"); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*dbInspectResult){
		"stopped":     func(d *dbInspectResult) { d.Running = false },
		"not super":   func(d *dbInspectResult) { d.Superuser = false },
		"replica":     func(d *dbInspectResult) { d.InRecovery = true },
		"pg 12":       func(d *dbInspectResult) { d.VersionNum = 120010 },
		"wal minimal": func(d *dbInspectResult) { d.WalLevel = "minimal" },
		"no senders":  func(d *dbInspectResult) { d.MaxWalSenders = 0 },
		"sync in use": func(d *dbInspectResult) { d.SyncStandbyNames = "other" },
	}
	for name, mutate := range cases {
		d := ok
		mutate(&d)
		if checkReplicablePrimary(&d, true, "autohost_x") == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestReplicationStatusRejectsBadRelayParams(t *testing.T) {
	// Checked before anything touches Docker: these end up in a docker run -p argument.
	cmd := &DBReplicationStatus{}
	base := map[string]any{"container": "pg", "group_id": "0b5c1a52-6a3f-4c37-9a0a-1f2e3d4c5b6a", "role": "primary"}
	for name, extra := range map[string]map[string]any{
		"port without address": {"relay_port": "32768"},
		"address without port": {"relay_listen_ip": "100.64.0.1"},
		"not an address":       {"relay_listen_ip": "0.0.0.0:1", "relay_port": "32768"},
		"port with a range":    {"relay_listen_ip": "100.64.0.1", "relay_port": "1-65535"},
		"port as an option":    {"relay_listen_ip": "100.64.0.1", "relay_port": "--privileged"},
	} {
		payload := map[string]any{}
		for k, v := range base {
			payload[k] = v
		}
		for k, v := range extra {
			payload[k] = v
		}
		if _, err := cmd.ExecuteWithOutput(context.Background(), payload); err == nil || !strings.Contains(err.Error(), "relay") {
			t.Errorf("%s: err %v, want a relay validation error", name, err)
		}
	}
}
