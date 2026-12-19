// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// Database replication: a PostgreSQL container (the primary) streams its WAL to a replica container on
// another node, over the VPN. The API runs these jobs in order and keeps the group's state; see
// autohost-cloud-api docs/design/replicas-bases-de-datos.md.

const (
	// replicatorRole is the role replicas log in as. It can only replicate: no LOGIN to any database.
	replicatorRole = "autohost_replicator"
	// dbRelayImage forwards the VPN to a primary that does not publish its port.
	dbRelayImage = "alpine/socat:1.8.0.1"

	dbReplicaGroupLabel = "autohost.dbreplica.group"
	dbReplicaRoleLabel  = "autohost.dbreplica.role"

	// minReplicationPGVersion is PostgreSQL 13: max_slot_wal_keep_size.
	minReplicationPGVersion = 130000
	pgContainerPort         = "5432"
)

var (
	safeGroupID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// safeReplicationPassword keeps the password free of anything a connection string would need quoted.
	safeReplicationPassword = regexp.MustCompile(`^[A-Za-z0-9_-]{24,128}$`)
	// scramVerifier is what PostgreSQL stores for a SCRAM-SHA-256 password: the primary only ever gets this,
	// never the password.
	scramVerifier = regexp.MustCompile(`^SCRAM-SHA-256\$[0-9]{4,7}:[A-Za-z0-9+/]+={0,2}\$[A-Za-z0-9+/]+={0,2}:[A-Za-z0-9+/]+={0,2}$`)
	// safeImageRef is an image reference pinned by digest.
	safeImageRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]{0,254}@sha256:[a-f0-9]{64}$`)
	// safePGSetting is a `-c name=value` argument of the postgres server.
	safePGSetting = regexp.MustCompile(`^[a-z_][a-z0-9_.]{0,62}=[A-Za-z0-9_.,:/%' -]{0,256}$`)
	// safeContainerPath is an absolute path inside a container.
	safeContainerPath = regexp.MustCompile(`^/[A-Za-z0-9._/-]{1,255}$`)
)

// replicationSlot is the slot, and the replica's application_name, of a group.
func replicationSlot(groupID string) string {
	return "autohost_" + strings.ReplaceAll(groupID, "-", "_")
}

// replicaVolumeName is the volume holding a replica's data.
func replicaVolumeName(groupID string) string {
	return "autohost-dbreplica-" + groupID
}

// replicaNetworkName is the network of a group's replica: after a switchover the replica is the primary,
// and a relay can only reach a container on a user-defined network.
func replicaNetworkName(groupID string) string {
	return "autohost-dbnet-" + groupID
}

// relayContainerName is the relay of a group on the primary's node.
func relayContainerName(groupID string) string {
	return "autohost-dbrelay-" + groupID
}

func validateGroupID(id string) error {
	if !safeGroupID.MatchString(id) {
		return fmt.Errorf("invalid group_id")
	}
	return nil
}

func validateVPNAddress(kind, ip string) error {
	if net.ParseIP(ip) == nil {
		return fmt.Errorf("invalid %s %q", kind, ip)
	}
	return nil
}

func validateContainerName(name string) error {
	if !safeContainerName.MatchString(name) {
		return fmt.Errorf("invalid container name %q", name)
	}
	return nil
}

// validateServerArgs accepts the command of a postgres container: "postgres" followed only by settings
// (`-c name=value`). A replica starts with the same ones, since a hot standby refuses to run with lower
// limits than its primary.
func validateServerArgs(args []string) error {
	if len(args) == 0 {
		return nil
	}
	if args[0] != "postgres" {
		return fmt.Errorf("the container's command must start with postgres, got %q", args[0])
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-c" && i+1 < len(args):
			i++
			if err := checkServerSetting(args[i]); err != nil {
				return err
			}
		case strings.HasPrefix(a, "--"):
			if err := checkServerSetting(strings.TrimPrefix(a, "--")); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported server argument %q", a)
		}
	}
	return nil
}

// checkServerSetting accepts a name=value setting, except those that run shell commands
// (archive_command, restore_command, ssl_passphrase_command...).
func checkServerSetting(setting string) error {
	if !safePGSetting.MatchString(setting) {
		return fmt.Errorf("unsupported server setting %q", setting)
	}
	name, _, _ := strings.Cut(setting, "=")
	if strings.HasSuffix(name, "_command") {
		return fmt.Errorf("server setting %s runs a command: not copied to a replica", name)
	}
	return nil
}

// pgAdminUser is the superuser the container was created with.
func pgAdminUser(env PgContainerEnv) string {
	if env.User != "" {
		return env.User
	}
	return "postgres"
}

// runPsql runs SQL in a PostgreSQL container as its admin user, over the local socket (trusted in the
// official image). The SQL goes on stdin, never in the command line. Output is unaligned, one row per line.
func runPsql(ctx context.Context, container, user, sql string) (string, error) {
	if err := validatePgIdentifier("user", user); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", container,
		"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-At", "-U", user, "-d", "postgres", "-f", "-")
	cmd.Stdin = strings.NewReader(sql)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("psql: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// psqlRow runs a query returning one row and splits it on "|".
func psqlRow(ctx context.Context, container, user, sql string) ([]string, error) {
	out, err := runPsql(ctx, container, user, sql)
	if err != nil {
		return nil, err
	}
	return strings.Split(out, "|"), nil
}

// sqlLiteral quotes a value for SQL. Callers still validate values: this only guards the quoting.
func sqlLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// hbaTag marks the pg_hba.conf lines a group added.
func hbaTag(groupID string) string {
	return "# autohost:" + groupID
}

// hbaReplicationLine lets the replicator role replicate from one address with a password.
func hbaReplicationLine(groupID, sourceIP string) string {
	return fmt.Sprintf("host replication %s %s/%d scram-sha-256 %s", replicatorRole, sourceIP, hostPrefixLen(sourceIP), hbaTag(groupID))
}

func hostPrefixLen(ip string) int {
	if strings.Contains(ip, ":") {
		return 128
	}
	return 32
}

// hbaWithoutGroup removes the lines a group added.
func hbaWithoutGroup(content, groupID string) string {
	tag := hbaTag(groupID)
	var kept []string
	for _, line := range strings.SplitAfter(content, "\n") {
		if strings.HasSuffix(strings.TrimRight(line, "\r\n"), tag) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "")
}

// hbaWithGroupLine puts a group's line first, so no earlier rule can reject the replica (the first rule
// that matches decides). It only matches the replicator role from one address, so it changes nothing else.
func hbaWithGroupLine(content, groupID, line string) string {
	return line + "\n" + hbaWithoutGroup(content, groupID)
}

// hbaHasOtherGroups reports whether lines of other groups remain.
func hbaHasOtherGroups(content, groupID string) bool {
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, "# autohost:") && !strings.HasSuffix(strings.TrimRight(line, "\r"), hbaTag(groupID)) {
			return true
		}
	}
	return false
}

// readHBA returns the path and content of the container's pg_hba.conf.
func readHBA(ctx context.Context, container, user string) (string, string, error) {
	path, err := runPsql(ctx, container, user, "SHOW hba_file;")
	if err != nil {
		return "", "", err
	}
	if !safeContainerPath.MatchString(path) {
		return "", "", fmt.Errorf("unexpected hba_file %q", path)
	}
	out, err := exec.CommandContext(ctx, "docker", "exec", container, "cat", path).Output()
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", path, err)
	}
	return path, string(out), nil
}

// writeHBA replaces pg_hba.conf and reloads. If PostgreSQL reports a rule it cannot parse, the previous
// content is put back.
func writeHBA(ctx context.Context, container, user, path, previous, content string) error {
	if err := writeContainerFile(ctx, container, path, content); err != nil {
		return err
	}
	bad, err := runPsql(ctx, container, user, "SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL;")
	if err == nil && bad == "0" {
		_, err = runPsql(ctx, container, user, "SELECT pg_reload_conf();")
		return err
	}
	if restoreErr := writeContainerFile(ctx, container, path, previous); restoreErr != nil {
		return fmt.Errorf("pg_hba.conf rejected and not restored: %v", restoreErr)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("PostgreSQL rejected the new pg_hba.conf")
}

func writeContainerFile(ctx context.Context, container, path, content string) error {
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", container, "sh", "-c", `cat > "$1"`, "sh", path)
	cmd.Stdin = strings.NewReader(content)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("write %s: %w: %s", path, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// parseInt64 reads a number psql printed; empty means 0.
func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

// lastLines keeps the end of a command's output for an error message.
func lastLines(out string, n, maxBytes int) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	s := strings.Join(lines, "\n")
	if len(s) > maxBytes {
		s = s[len(s)-maxBytes:]
	}
	return strings.ToValidUTF8(s, "")
}
