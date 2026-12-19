// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"autohost-agent/internal/adapters/docker"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockernetwork "github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

// ─── db.inspect ──────────────────────────────────────────────────────────────

// DBInspect describes a PostgreSQL container, so the API can check it can be replicated.
type DBInspect struct{}

type dbInspectPayload struct {
	Container string `json:"container"`
}

type dbPublishedPort struct {
	HostIP   string `json:"host_ip"`
	HostPort string `json:"host_port"`
}

type dbInspectResult struct {
	Container          string            `json:"container"`
	Running            bool              `json:"running"`
	Image              string            `json:"image"`
	ImageID            string            `json:"image_id"`
	RepoDigests        []string          `json:"repo_digests"`
	Arch               string            `json:"arch"`
	ServerArgs         []string          `json:"server_args"`
	PGData             string            `json:"pgdata"`
	DataMount          string            `json:"data_mount"`
	DataVolume         string            `json:"data_volume,omitempty"`
	AdminUser          string            `json:"admin_user"`
	Superuser          bool              `json:"superuser"`
	VersionNum         int64             `json:"version_num"`
	Version            string            `json:"version"`
	InRecovery         bool              `json:"in_recovery"`
	WalLevel           string            `json:"wal_level"`
	MaxWalSenders      int64             `json:"max_wal_senders"`
	MaxReplicationSlot int64             `json:"max_replication_slots"`
	SyncStandbyNames   string            `json:"synchronous_standby_names"`
	DatabaseSizeBytes  int64             `json:"database_size_bytes"`
	PublishedPorts     []dbPublishedPort `json:"published_ports"`
	Networks           []string          `json:"networks"`
	// OtherMounts are mounts besides the data directory: configuration they hold is not replicated.
	OtherMounts []string `json:"other_mounts,omitempty"`
}

func (c *DBInspect) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBInspect) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbInspectPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateContainerName(req.Container); err != nil {
		return "", err
	}
	res, err := inspectPostgres(ctx, req.Container)
	if err != nil {
		return "", err
	}
	out, _ := json.Marshal(res)
	return string(out), nil
}

func inspectPostgres(ctx context.Context, name string) (*dbInspectResult, error) {
	cli, err := docker.GetClient()
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	info, err := cli.ContainerInspect(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("container %s not found", name)
	}
	res := &dbInspectResult{
		Container: strings.TrimPrefix(info.Name, "/"),
		Running:   info.State != nil && info.State.Running,
		Arch:      runtime.GOARCH,
		PGData:    "/var/lib/postgresql/data",
	}
	if info.Config != nil {
		res.Image = info.Config.Image
		res.ServerArgs = info.Config.Cmd
		for _, e := range info.Config.Env {
			if v, ok := strings.CutPrefix(e, "PGDATA="); ok {
				res.PGData = v
			}
		}
	}
	res.ImageID = info.Image
	if img, _, err := cli.ImageInspectWithRaw(ctx, info.Image); err == nil {
		res.RepoDigests = img.RepoDigests
		res.Arch = img.Architecture
	}
	for _, m := range info.Mounts {
		if m.Destination == res.PGData || isWithinDir(m.Destination, res.PGData) {
			res.DataMount = m.Destination
			if m.Type == "volume" {
				res.DataVolume = m.Name
			}
			continue
		}
		res.OtherMounts = append(res.OtherMounts, m.Destination)
	}
	if info.NetworkSettings != nil {
		for port, bindings := range info.NetworkSettings.Ports {
			if port.Port() != pgContainerPort || port.Proto() != "tcp" {
				continue
			}
			for _, b := range bindings {
				res.PublishedPorts = append(res.PublishedPorts, dbPublishedPort{HostIP: b.HostIP, HostPort: b.HostPort})
			}
		}
		for netName := range info.NetworkSettings.Networks {
			res.Networks = append(res.Networks, netName)
		}
	}
	if !res.Running {
		return res, nil
	}

	res.AdminUser = pgAdminUser(getPgContainerEnv(ctx, name))
	row, err := psqlRow(ctx, name, res.AdminUser, `SELECT
		current_setting('server_version_num'), current_setting('server_version'), pg_is_in_recovery(),
		current_setting('wal_level'), current_setting('max_wal_senders'), current_setting('max_replication_slots'),
		current_setting('synchronous_standby_names'),
		(SELECT rolsuper FROM pg_roles WHERE rolname = current_user),
		(SELECT coalesce(sum(pg_database_size(datname)), 0) FROM pg_database);`)
	if err != nil {
		return nil, fmt.Errorf("query PostgreSQL: %w", err)
	}
	if len(row) != 9 {
		return nil, fmt.Errorf("unexpected answer from PostgreSQL")
	}
	res.VersionNum = parseInt64(row[0])
	res.Version = row[1]
	res.InRecovery = row[2] == "t"
	res.WalLevel = row[3]
	res.MaxWalSenders = parseInt64(row[4])
	res.MaxReplicationSlot = parseInt64(row[5])
	res.SyncStandbyNames = row[6]
	res.Superuser = row[7] == "t"
	res.DatabaseSizeBytes = parseInt64(row[8])
	return res, nil
}

// ─── db.replica.check ────────────────────────────────────────────────────────

// DBReplicaCheck tells whether a node can hold a group's replica: its architecture, the free space for
// Docker's data and whether the names to create are free.
type DBReplicaCheck struct{}

type dbReplicaCheckPayload struct {
	GroupID   string `json:"group_id"`
	Container string `json:"container"`
}

type dbReplicaCheckResult struct {
	Arch            string `json:"arch"`
	FreeBytes       int64  `json:"free_bytes"`
	ContainerExists bool   `json:"container_exists"`
	VolumeExists    bool   `json:"volume_exists"`
}

func (c *DBReplicaCheck) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicaCheck) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbReplicaCheckPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	if err := validateContainerName(req.Container); err != nil {
		return "", err
	}
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	res := dbReplicaCheckResult{Arch: runtime.GOARCH}
	if _, err := cli.ContainerInspect(ctx, req.Container); err == nil {
		res.ContainerExists = true
	}
	if _, err := cli.VolumeInspect(ctx, replicaVolumeName(req.GroupID)); err == nil {
		res.VolumeExists = true
	}
	if info, err := cli.Info(ctx); err == nil {
		res.FreeBytes = freeBytes(info.DockerRootDir)
		if info.Architecture != "" {
			res.Arch = normalizeArch(info.Architecture)
		}
	}
	out, _ := json.Marshal(res)
	return string(out), nil
}

// freeBytes is the space available on the filesystem holding dir, or its parent when the agent's user
// cannot reach dir itself (Docker's root is usually root-only).
func freeBytes(dir string) int64 {
	for _, d := range []string{dir, filepath.Dir(dir)} {
		var st syscall.Statfs_t
		if d != "" && syscall.Statfs(d, &st) == nil {
			return int64(st.Bavail) * int64(st.Bsize)
		}
	}
	return 0
}

// normalizeArch maps the kernel's names to Go's, as images report them.
func normalizeArch(a string) string {
	switch a {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return a
}

// ─── db.replication.prepare ──────────────────────────────────────────────────

// DBReplicationPrepare readies a primary for a group's replica without restarting it: the replicator role,
// a pg_hba.conf rule for the replica only, a replication slot and a cap on the WAL it may hold. When the
// container does not publish its port, a relay publishes it on the node's VPN address only.
type DBReplicationPrepare struct{}

type dbPreparePayload struct {
	Container string `json:"container"`
	GroupID   string `json:"group_id"`
	// PasswordVerifier is the SCRAM-SHA-256 verifier of the replicator's password.
	PasswordVerifier string `json:"password_verifier"`
	// ListenIP is this node's VPN address; ReplicaIP the replica node's.
	ListenIP  string `json:"listen_ip"`
	ReplicaIP string `json:"replica_ip"`
	Sync      bool   `json:"sync"`
	// WalKeepLimitMB caps the WAL the slot keeps for a replica that falls behind.
	WalKeepLimitMB int `json:"wal_keep_limit_mb"`
}

type dbPrepareResult struct {
	// Host and Port are where the replica connects.
	Host  string `json:"host"`
	Port  string `json:"port"`
	Slot  string `json:"slot"`
	Relay string `json:"relay,omitempty"`
}

func (c *DBReplicationPrepare) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicationPrepare) ExecuteWithOutput(ctx context.Context, payload map[string]any) (_ string, err error) {
	var req dbPreparePayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateContainerName(req.Container); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	if !scramVerifier.MatchString(req.PasswordVerifier) {
		return "", fmt.Errorf("invalid password_verifier")
	}
	if err := validateVPNAddress("listen_ip", req.ListenIP); err != nil {
		return "", err
	}
	if err := validateVPNAddress("replica_ip", req.ReplicaIP); err != nil {
		return "", err
	}
	if req.WalKeepLimitMB < 64 || req.WalKeepLimitMB > 1<<20 {
		return "", fmt.Errorf("wal_keep_limit_mb must be between 64 and 1048576")
	}

	db, err := inspectPostgres(ctx, req.Container)
	if err != nil {
		return "", err
	}
	if err := checkReplicablePrimary(db, req.Sync, replicationSlot(req.GroupID)); err != nil {
		return "", err
	}
	user := db.AdminUser
	slot := replicationSlot(req.GroupID)
	res := dbPrepareResult{Host: req.ListenIP, Slot: slot}

	// Where the replica connects from, as the primary sees it.
	source := req.ReplicaIP
	if port := reachablePort(db.PublishedPorts, req.ListenIP); port != "" {
		res.Port = port
	} else {
		relayIP, relayPort, err := startRelay(ctx, db, req.GroupID, req.ListenIP, "")
		if err != nil {
			return "", err
		}
		res.Relay, res.Port, source = relayContainerName(req.GroupID), relayPort, relayIP
	}
	defer func() {
		if err != nil {
			cleanupPrimary(context.Background(), req.Container, user, req.GroupID)
		}
	}()

	if _, err := runPsql(ctx, req.Container, user, fmt.Sprintf(`DO $$ BEGIN
		IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%[1]s') THEN
			ALTER ROLE %[1]s WITH REPLICATION LOGIN PASSWORD %[2]s;
		ELSE
			CREATE ROLE %[1]s WITH REPLICATION LOGIN PASSWORD %[2]s;
		END IF;
	END $$;`, replicatorRole, sqlLiteral(req.PasswordVerifier))); err != nil {
		return "", fmt.Errorf("create replication role: %w", err)
	}

	path, previous, err := readHBA(ctx, req.Container, user)
	if err != nil {
		return "", err
	}
	if err := writeHBA(ctx, req.Container, user, path, previous,
		hbaWithGroupLine(previous, req.GroupID, hbaReplicationLine(req.GroupID, source))); err != nil {
		return "", err
	}

	settings := fmt.Sprintf(`SELECT pg_create_physical_replication_slot(%[1]s)
		WHERE NOT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = %[1]s);
	ALTER SYSTEM SET max_slot_wal_keep_size = '%[2]dMB';`, sqlLiteral(slot), req.WalKeepLimitMB)
	if req.Sync {
		settings += fmt.Sprintf("\nALTER SYSTEM SET synchronous_standby_names = %s;", sqlLiteral(slot))
	}
	settings += "\nSELECT pg_reload_conf();"
	if _, err := runPsql(ctx, req.Container, user, settings); err != nil {
		return "", fmt.Errorf("configure replication: %w", err)
	}

	out, _ := json.Marshal(res)
	return string(out), nil
}

// checkReplicablePrimary checks what the primary needs before anything changes on it.
func checkReplicablePrimary(db *dbInspectResult, sync bool, slot string) error {
	switch {
	case !db.Running:
		return fmt.Errorf("container %s is not running", db.Container)
	case !db.Superuser:
		return fmt.Errorf("the container's admin user %s is not a superuser", db.AdminUser)
	case db.InRecovery:
		return fmt.Errorf("container %s is a replica itself", db.Container)
	case db.VersionNum < minReplicationPGVersion:
		return fmt.Errorf("PostgreSQL %s is too old: 13 or later is needed", db.Version)
	case db.WalLevel != "replica" && db.WalLevel != "logical":
		return fmt.Errorf("wal_level is %s: it must be replica (changing it needs a restart)", db.WalLevel)
	case db.MaxWalSenders < 1 || db.MaxReplicationSlot < 1:
		return fmt.Errorf("max_wal_senders and max_replication_slots must be at least 1 (changing them needs a restart)")
	case sync && db.SyncStandbyNames != "" && db.SyncStandbyNames != slot:
		return fmt.Errorf("synchronous_standby_names is already set to %q", db.SyncStandbyNames)
	}
	return nil
}

// reachablePort returns the host port the container publishes 5432 on, if the VPN address reaches it.
func reachablePort(ports []dbPublishedPort, listenIP string) string {
	for _, p := range ports {
		if p.HostIP == "" || p.HostIP == "0.0.0.0" || p.HostIP == "::" || p.HostIP == listenIP {
			return p.HostPort
		}
	}
	return ""
}

// startRelay publishes the primary on the node's VPN address through a socat container on the primary's
// network, and returns the relay's address on that network (what pg_hba.conf sees) and its host port.
// hostPort is the port to publish on; empty picks a free one.
func startRelay(ctx context.Context, db *dbInspectResult, groupID, listenIP, hostPort string) (string, string, error) {
	network := ""
	for _, n := range db.Networks {
		if n != "bridge" && n != "host" && n != "none" {
			network = n
			break
		}
	}
	if network == "" {
		return "", "", fmt.Errorf("container %s neither publishes port %s nor is on a user-defined network: publish the port or attach it to a network", db.Container, pgContainerPort)
	}
	name := relayContainerName(groupID)
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", name).Run()
	out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--name", name,
		"--restart", "unless-stopped", "--network", network,
		"--label", dbReplicaGroupLabel+"="+groupID, "--label", dbReplicaRoleLabel+"=relay",
		"-p", listenIP+":"+hostPort+":"+pgContainerPort,
		dbRelayImage, "TCP-LISTEN:"+pgContainerPort+",fork,reuseaddr", "TCP:"+db.Container+":"+pgContainerPort,
	).CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("start relay: %w: %s", err, strings.TrimSpace(string(out)))
	}
	cli, err := docker.GetClient()
	if err != nil {
		return "", "", fmt.Errorf("docker client: %w", err)
	}
	info, err := cli.ContainerInspect(ctx, name)
	if err != nil {
		return "", "", fmt.Errorf("inspect relay: %w", err)
	}
	ip, port := relayAddress(info, network)
	if ip == "" || port == "" {
		return "", "", fmt.Errorf("relay has no address on network %s", network)
	}
	return ip, port, nil
}

func relayAddress(info types.ContainerJSON, network string) (string, string) {
	if info.NetworkSettings == nil {
		return "", ""
	}
	ip := ""
	if ep := info.NetworkSettings.Networks[network]; ep != nil {
		ip = ep.IPAddress
	}
	port := ""
	for p, bindings := range info.NetworkSettings.Ports {
		if p.Port() == pgContainerPort && len(bindings) > 0 {
			port = bindings[0].HostPort
		}
	}
	return ip, port
}

// ─── db.replica.create ───────────────────────────────────────────────────────

// DBReplicaCreate copies a primary with pg_basebackup into a new volume and starts it as a hot standby.
type DBReplicaCreate struct{}

type dbReplicaCreatePayload struct {
	GroupID string `json:"group_id"`
	// Container is the replica's name; Image the primary's, pinned by digest.
	Container string `json:"container"`
	Image     string `json:"image"`
	PGData    string `json:"pgdata"`
	// DataMount is where the primary mounts its data; PGData is at or below it.
	DataMount  string   `json:"data_mount"`
	ServerArgs []string `json:"server_args"`
	// AdminUser is the primary's superuser, which the copy keeps; status and promote log in as it.
	AdminUser   string `json:"admin_user"`
	PrimaryHost string `json:"primary_host"`
	PrimaryPort string `json:"primary_port"`
	Password    string `json:"password"`
	// PublishIP, when set, publishes the replica (read-only) on that address.
	PublishIP string `json:"publish_ip,omitempty"`
}

type dbReplicaCreateResult struct {
	Container     string `json:"container"`
	Volume        string `json:"volume"`
	PublishedPort string `json:"published_port,omitempty"`
	DurationMS    int64  `json:"duration_ms"`
}

const (
	replicaCopyTimeout  = 6 * time.Hour
	replicaReadyTimeout = 2 * time.Minute
)

func (c *DBReplicaCreate) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicaCreate) ExecuteWithOutput(ctx context.Context, payload map[string]any) (_ string, err error) {
	start := time.Now()
	var req dbReplicaCreatePayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateReplicaCreate(&req); err != nil {
		return "", err
	}
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	volume, network := replicaVolumeName(req.GroupID), replicaNetworkName(req.GroupID)
	if _, err := cli.ContainerInspect(ctx, req.Container); err == nil {
		return "", fmt.Errorf("container %s already exists on this node", req.Container)
	}
	if _, err := cli.VolumeInspect(ctx, volume); err == nil {
		return "", fmt.Errorf("volume %s already exists on this node", volume)
	}

	ctx, cancel := context.WithTimeout(ctx, replicaCopyTimeout)
	defer cancel()
	defer func() {
		if err != nil {
			log.Printf("[db.replica.create] %s failed, removing what was created: %v", req.GroupID, err)
			_ = exec.Command("docker", "rm", "-f", req.Container).Run()
			_ = exec.Command("docker", "volume", "rm", "-f", volume).Run()
			_ = exec.Command("docker", "network", "rm", network).Run()
		}
	}()

	if out, err := exec.CommandContext(ctx, "docker", "pull", "-q", req.Image).CombinedOutput(); err != nil {
		return "", fmt.Errorf("pull %s: %w: %s", req.Image, err, lastLines(string(out), 5, 1000))
	}
	if out, err := exec.CommandContext(ctx, "docker", "volume", "create",
		"--label", dbReplicaGroupLabel+"="+req.GroupID, "--label", dbReplicaRoleLabel+"=replica", volume).CombinedOutput(); err != nil {
		return "", fmt.Errorf("create volume: %w: %s", err, strings.TrimSpace(string(out)))
	}
	mount := volume + ":" + req.DataMount
	if _, err := cli.NetworkInspect(ctx, network, dockernetwork.InspectOptions{}); err != nil {
		if out, err := exec.CommandContext(ctx, "docker", "network", "create",
			"--label", dbReplicaGroupLabel+"="+req.GroupID, network).CombinedOutput(); err != nil {
			return "", fmt.Errorf("create network: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}

	// The data directory must belong to the image's postgres user with mode 0700.
	if out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none", "-v", mount,
		"--entrypoint", "sh", req.Image, "-c", `mkdir -p "$1" && chown postgres:postgres "$1" && chmod 700 "$1"`, "sh", req.PGData,
	).CombinedOutput(); err != nil {
		return "", fmt.Errorf("prepare data directory: %w: %s", err, strings.TrimSpace(string(out)))
	}

	// pg_basebackup copies the primary and, with -R, writes standby.signal and primary_conninfo (with the
	// password). The password goes in the environment, not in the command line.
	slot := replicationSlot(req.GroupID)
	conninfo := fmt.Sprintf("host=%s port=%s user=%s application_name=%s", req.PrimaryHost, req.PrimaryPort, replicatorRole, slot)
	copyCmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-v", mount, "--user", "postgres",
		"-e", "PGPASSWORD", "--entrypoint", "pg_basebackup", req.Image,
		"-d", conninfo, "-D", req.PGData, "-S", slot, "-X", "stream", "-R", "-c", "fast")
	copyCmd.Env = append(copyCmd.Environ(), "PGPASSWORD="+req.Password)
	if out, err := copyCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("copy the primary: %w: %s", err, lastLines(string(out), 10, 2000))
	}

	runArgs := []string{"run", "-d", "--name", req.Container, "--restart", "unless-stopped",
		"--network", network, "-v", mount, "-e", "PGDATA=" + req.PGData, "-e", "POSTGRES_USER=" + req.AdminUser,
		"--label", dbReplicaGroupLabel + "=" + req.GroupID, "--label", dbReplicaRoleLabel + "=replica"}
	if req.PublishIP != "" {
		runArgs = append(runArgs, "-p", req.PublishIP+"::"+pgContainerPort)
	}
	runArgs = append(runArgs, req.Image)
	runArgs = append(runArgs, req.ServerArgs...)
	if out, err := exec.CommandContext(ctx, "docker", runArgs...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("start replica: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := waitForStandby(ctx, req.Container, req.AdminUser); err != nil {
		return "", err
	}

	res := dbReplicaCreateResult{Container: req.Container, Volume: volume, DurationMS: time.Since(start).Milliseconds()}
	if req.PublishIP != "" {
		if info, err := cli.ContainerInspect(ctx, req.Container); err == nil {
			_, res.PublishedPort = relayAddress(info, "")
		}
	}
	out, _ := json.Marshal(res)
	return string(out), nil
}

func validateReplicaCreate(req *dbReplicaCreatePayload) error {
	if err := validateGroupID(req.GroupID); err != nil {
		return err
	}
	if err := validateContainerName(req.Container); err != nil {
		return err
	}
	if !safeImageRef.MatchString(req.Image) {
		return fmt.Errorf("image must be pinned by digest")
	}
	if !safeContainerPath.MatchString(req.PGData) || !safeContainerPath.MatchString(req.DataMount) ||
		!(req.PGData == req.DataMount || isWithinDir(req.DataMount, req.PGData)) || strings.Contains(req.PGData, "..") {
		return fmt.Errorf("invalid pgdata or data_mount")
	}
	if err := validateServerArgs(req.ServerArgs); err != nil {
		return err
	}
	if err := validatePgIdentifier("admin_user", req.AdminUser); err != nil {
		return err
	}
	if err := validateVPNAddress("primary_host", req.PrimaryHost); err != nil {
		return err
	}
	if !safePort(req.PrimaryPort) {
		return fmt.Errorf("invalid primary_port")
	}
	if !safeReplicationPassword.MatchString(req.Password) {
		return fmt.Errorf("invalid password")
	}
	if req.PublishIP != "" {
		if err := validateVPNAddress("publish_ip", req.PublishIP); err != nil {
			return err
		}
	}
	return nil
}

func safePort(p string) bool {
	n := parseInt64(p)
	return n > 0 && n < 65536 && fmt.Sprint(n) == p
}

// waitForStandby waits until the replica accepts connections and is in recovery.
func waitForStandby(ctx context.Context, container, user string) error {
	deadline := time.Now().Add(replicaReadyTimeout)
	var last error
	for time.Now().Before(deadline) {
		out, err := runPsql(ctx, container, user, "SELECT pg_is_in_recovery();")
		if err == nil && out == "t" {
			return nil
		}
		if err == nil {
			return fmt.Errorf("the replica started but is not in recovery")
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("the replica did not become ready: %v", last)
}

// ─── db.replication.status ───────────────────────────────────────────────────

// DBReplicationStatus reports a group's replication, seen from the primary or from the replica. On a
// primary behind a relay it also keeps pg_hba.conf pointed at the relay's current address.
type DBReplicationStatus struct{}

type dbStatusPayload struct {
	Container string `json:"container"`
	GroupID   string `json:"group_id"`
	Role      string `json:"role"`
	// RelayListenIP and RelayPort are where the group's relay publishes the primary, when it has one: a relay
	// that is gone is created again there, so the replica finds it at the same address.
	RelayListenIP string `json:"relay_listen_ip,omitempty"`
	RelayPort     string `json:"relay_port,omitempty"`
}

type dbStatusResult struct {
	Role    string `json:"role"`
	Running bool   `json:"running"`
	// Primary side. RelayRestored says the relay was missing or stopped and was brought back.
	RelayRestored     bool    `json:"relay_restored,omitempty"`
	ReplicaConnected  bool    `json:"replica_connected,omitempty"`
	ReplicaState      string  `json:"replica_state,omitempty"`
	SyncState         string  `json:"sync_state,omitempty"`
	ReplayLagSeconds  float64 `json:"replay_lag_seconds,omitempty"`
	SlotExists        bool    `json:"slot_exists,omitempty"`
	SlotWalStatus     string  `json:"slot_wal_status,omitempty"`
	SlotRetainedBytes int64   `json:"slot_retained_bytes,omitempty"`
	// Replica side.
	InRecovery        bool    `json:"in_recovery,omitempty"`
	ReceiverStatus    string  `json:"receiver_status,omitempty"`
	LastReplaySeconds float64 `json:"last_replay_age_seconds,omitempty"`
	// Proxy side: where the group's proxy on this node forwards ("" when it has no target).
	ProxyTarget string `json:"proxy_target,omitempty"`
	ProxyPaused bool   `json:"proxy_paused,omitempty"`
}

func (c *DBReplicationStatus) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicationStatus) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbStatusPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateContainerName(req.Container); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	if req.RelayListenIP != "" || req.RelayPort != "" {
		if err := validateVPNAddress("relay_listen_ip", req.RelayListenIP); err != nil {
			return "", err
		}
		if !safePort(req.RelayPort) {
			return "", fmt.Errorf("invalid relay_port")
		}
	}
	res := dbStatusResult{Role: req.Role}
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	if req.Role == "proxy" {
		// The proxy is found by its group; container is not used.
		proxyStatus(ctx, cli, req.GroupID, &res)
		out, _ := json.Marshal(res)
		return string(out), nil
	}
	info, err := cli.ContainerInspect(ctx, req.Container)
	if err != nil || info.State == nil || !info.State.Running {
		out, _ := json.Marshal(res)
		return string(out), nil
	}
	res.Running = true
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	slot := replicationSlot(req.GroupID)

	switch req.Role {
	case "primary":
		if req.RelayPort != "" {
			restored, err := ensureRelay(ctx, cli, req.Container, req.GroupID, req.RelayListenIP, req.RelayPort)
			if err != nil {
				log.Printf("[db.replication.status] %s: relay: %v", req.GroupID, err)
			}
			res.RelayRestored = restored
		}
		if err := syncRelayHBA(ctx, cli, req.Container, user, req.GroupID); err != nil {
			log.Printf("[db.replication.status] %s: %v", req.GroupID, err)
		}
		row, err := psqlRow(ctx, req.Container, user, fmt.Sprintf(`SELECT
			coalesce((SELECT state FROM pg_stat_replication WHERE application_name = %[1]s LIMIT 1), ''),
			coalesce((SELECT sync_state FROM pg_stat_replication WHERE application_name = %[1]s LIMIT 1), ''),
			coalesce((SELECT extract(epoch FROM replay_lag) FROM pg_stat_replication WHERE application_name = %[1]s LIMIT 1), 0),
			EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = %[1]s),
			coalesce((SELECT wal_status FROM pg_replication_slots WHERE slot_name = %[1]s), ''),
			coalesce((SELECT pg_current_wal_lsn() - restart_lsn FROM pg_replication_slots WHERE slot_name = %[1]s), 0);`,
			sqlLiteral(slot)))
		if err != nil {
			return "", err
		}
		if len(row) != 6 {
			return "", fmt.Errorf("unexpected answer from PostgreSQL")
		}
		res.ReplicaState, res.SyncState = row[0], row[1]
		res.ReplicaConnected = row[0] != ""
		fmt.Sscan(row[2], &res.ReplayLagSeconds)
		res.SlotExists = row[3] == "t"
		res.SlotWalStatus = row[4]
		res.SlotRetainedBytes = parseInt64(row[5])
	case "replica":
		row, err := psqlRow(ctx, req.Container, user, `SELECT pg_is_in_recovery(),
			coalesce((SELECT status FROM pg_stat_wal_receiver LIMIT 1), ''),
			coalesce(extract(epoch FROM now() - pg_last_xact_replay_timestamp()), 0);`)
		if err != nil {
			return "", err
		}
		if len(row) != 3 {
			return "", fmt.Errorf("unexpected answer from PostgreSQL")
		}
		res.InRecovery = row[0] == "t"
		res.ReceiverStatus = row[1]
		fmt.Sscan(row[2], &res.LastReplaySeconds)
	default:
		return "", fmt.Errorf("role must be primary, replica or proxy")
	}
	out, _ := json.Marshal(res)
	return string(out), nil
}

// ensureRelay brings back the group's relay when it was removed or stopped, on the same address and port,
// and reports whether it had to.
func ensureRelay(ctx context.Context, cli *client.Client, container, groupID, listenIP, port string) (bool, error) {
	name := relayContainerName(groupID)
	relay, err := cli.ContainerInspect(ctx, name)
	switch {
	case err == nil && relay.State != nil && relay.State.Running:
		return false, nil
	case err == nil:
		if out, err := exec.CommandContext(ctx, "docker", "start", name).CombinedOutput(); err != nil {
			return false, fmt.Errorf("start relay: %w: %s", err, strings.TrimSpace(string(out)))
		}
		log.Printf("[db.replication.status] %s: relay was stopped, started it again", groupID)
		return true, nil
	case !client.IsErrNotFound(err):
		return false, fmt.Errorf("inspect relay: %w", err)
	}
	db, err := inspectPostgres(ctx, container)
	if err != nil {
		return false, err
	}
	if _, _, err := startRelay(ctx, db, groupID, listenIP, port); err != nil {
		return false, err
	}
	log.Printf("[db.replication.status] %s: relay was gone, created it again on %s:%s", groupID, listenIP, port)
	return true, nil
}

// syncRelayHBA points the group's pg_hba.conf rule at the relay's current address: Docker may give the
// relay another one when it restarts. Without a relay it does nothing.
func syncRelayHBA(ctx context.Context, cli *client.Client, container, user, groupID string) error {
	relay, err := cli.ContainerInspect(ctx, relayContainerName(groupID))
	if err != nil || relay.NetworkSettings == nil {
		return nil
	}
	ip := ""
	for _, ep := range relay.NetworkSettings.Networks {
		if ep != nil && ep.IPAddress != "" {
			ip = ep.IPAddress
			break
		}
	}
	if ip == "" {
		return nil
	}
	path, content, err := readHBA(ctx, container, user)
	if err != nil {
		return err
	}
	line := hbaReplicationLine(groupID, ip)
	if strings.Contains(content, line) {
		return nil
	}
	return writeHBA(ctx, container, user, path, content, hbaWithGroupLine(content, groupID, line))
}

// ─── db.replica.promote ──────────────────────────────────────────────────────

// DBReplicaPromote turns a group's replica into a standalone read-write database.
type DBReplicaPromote struct{}

type dbPromotePayload struct {
	Container string `json:"container"`
	GroupID   string `json:"group_id"`
}

func (c *DBReplicaPromote) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicaPromote) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbPromotePayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateContainerName(req.Container); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	if err := checkFollowsGroup(ctx, req.Container, user, req.GroupID); err != nil {
		return "", err
	}
	if err := promoteStandby(ctx, req.Container, user, req.GroupID); err != nil {
		return "", err
	}
	return `{"promoted":true}`, nil
}

// checkFollowsGroup makes sure a container is a standby replicating through the group's slot before
// acting on it, so a job cannot promote another database. After a switchover the group's replica is the
// user's own container, without the group's labels: what marks it is what it follows.
func checkFollowsGroup(ctx context.Context, container, user, groupID string) error {
	row, err := psqlRow(ctx, container, user, "SELECT pg_is_in_recovery(), current_setting('primary_slot_name');")
	if err != nil {
		return fmt.Errorf("container %s: %w", container, err)
	}
	if len(row) != 2 || row[0] != "t" || row[1] != replicationSlot(groupID) {
		return fmt.Errorf("container %s is not this group's replica", container)
	}
	return nil
}

// promoteStandby makes a standby read-write. A copy of a synchronous primary carries its
// synchronous_standby_names, and would wait on every commit for a replica it does not have: that is reset.
// So is the connection to the old primary, password included, which a primary does not use.
func promoteStandby(ctx context.Context, container, user, groupID string) error {
	out, err := runPsql(ctx, container, user, "SELECT pg_promote(true, 60);")
	if err != nil {
		return fmt.Errorf("promote: %w", err)
	}
	if out != "t" {
		return fmt.Errorf("the replica did not finish promoting within 60 seconds")
	}
	if err := resetSyncIfGroup(ctx, container, user, groupID); err != nil {
		log.Printf("[db.replica.promote] %s: promoted, but %v", groupID, err)
	}
	if _, err := runPsql(ctx, container, user,
		"ALTER SYSTEM RESET primary_conninfo;\nALTER SYSTEM RESET primary_slot_name;\nSELECT pg_reload_conf();"); err != nil {
		log.Printf("[db.replica.promote] %s: promoted, but could not remove the old primary's connection: %v", groupID, err)
	}
	return nil
}

// ─── db.replication.cleanup ──────────────────────────────────────────────────

// DBReplicationCleanup undoes db.replication.prepare on the primary: the group's slot, pg_hba.conf rule,
// synchronous setting and relay; the replicator role and the WAL cap when no other group is left. A
// missing primary container is not an error: there is nothing left to undo in it.
type DBReplicationCleanup struct{}

type dbCleanupPayload struct {
	Container string `json:"container"`
	GroupID   string `json:"group_id"`
}

func (c *DBReplicationCleanup) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicationCleanup) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbCleanupPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateContainerName(req.Container); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	if err := cleanupPrimary(ctx, req.Container, user, req.GroupID); err != nil {
		return "", err
	}
	return `{"status":"cleaned"}`, nil
}

func cleanupPrimary(ctx context.Context, container, user, groupID string) error {
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", relayContainerName(groupID)).Run()

	cli, err := docker.GetClient()
	if err != nil {
		return fmt.Errorf("docker client: %w", err)
	}
	info, err := cli.ContainerInspect(ctx, container)
	if err != nil || info.State == nil || !info.State.Running {
		return nil
	}

	var errs []error
	path, content, err := readHBA(ctx, container, user)
	othersLeft := false
	if err != nil {
		errs = append(errs, err)
	} else {
		othersLeft = hbaHasOtherGroups(content, groupID)
		if cleaned := hbaWithoutGroup(content, groupID); cleaned != content {
			if err := writeHBA(ctx, container, user, path, content, cleaned); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// A synchronous primary would make every later commit (DROP ROLE among them) wait for the replica
	// being removed: stop waiting first.
	if err := resetSyncIfGroup(ctx, container, user, groupID); err != nil {
		errs = append(errs, err)
	}
	slot := sqlLiteral(replicationSlot(groupID))
	sql := fmt.Sprintf(`SELECT pg_terminate_backend(active_pid) FROM pg_replication_slots
		WHERE slot_name = %[1]s AND active_pid IS NOT NULL;
	SELECT pg_sleep(1);
	SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = %[1]s;`, slot)
	if !othersLeft {
		sql += fmt.Sprintf(`
	ALTER SYSTEM RESET max_slot_wal_keep_size;
	DROP ROLE IF EXISTS %s;
	SELECT pg_reload_conf();`, replicatorRole)
	}
	if _, err := runPsql(ctx, container, user, sql); err != nil {
		errs = append(errs, fmt.Errorf("remove replication settings: %w", err))
	}
	return errors.Join(errs...)
}

// ─── db.replication.async ────────────────────────────────────────────────────

// DBReplicationAsync stops the primary waiting for the group's replica: a synchronous primary whose
// replica is gone cannot commit.
type DBReplicationAsync struct{}

func (c *DBReplicationAsync) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicationAsync) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbCleanupPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateContainerName(req.Container); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	if err := resetSyncIfGroup(ctx, req.Container, user, req.GroupID); err != nil {
		return "", err
	}
	return `{"status":"async"}`, nil
}

// resetSyncIfGroup makes the primary stop waiting for the group's replica, if it was. ALTER SYSTEM cannot
// run inside a DO block, so the check is done here.
func resetSyncIfGroup(ctx context.Context, container, user, groupID string) error {
	current, err := runPsql(ctx, container, user, "SHOW synchronous_standby_names;")
	if err != nil {
		return err
	}
	if current != replicationSlot(groupID) {
		return nil
	}
	if _, err := runPsql(ctx, container, user, "ALTER SYSTEM RESET synchronous_standby_names;\nSELECT pg_reload_conf();\nSELECT pg_sleep(1);"); err != nil {
		return fmt.Errorf("stop waiting for the replica: %w", err)
	}
	return nil
}

// removeGroupNetwork deletes the replica's network, if it is the group's.
func removeGroupNetwork(ctx context.Context, cli *client.Client, groupID string) error {
	name := replicaNetworkName(groupID)
	n, err := cli.NetworkInspect(ctx, name, dockernetwork.InspectOptions{})
	switch {
	case client.IsErrNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("inspect network: %w", err)
	case n.Labels[dbReplicaGroupLabel] != groupID:
		return fmt.Errorf("network %s does not belong to this group", name)
	}
	if err := cli.NetworkRemove(ctx, name); err != nil {
		return fmt.Errorf("remove network: %w", err)
	}
	return nil
}

// ─── db.replica.remove ───────────────────────────────────────────────────────

// DBReplicaRemove deletes a group's replica container and, if asked, its volume. Only containers and
// volumes labelled with the group are touched.
type DBReplicaRemove struct{}

type dbReplicaRemovePayload struct {
	GroupID      string `json:"group_id"`
	DeleteVolume bool   `json:"delete_volume"`
}

func (c *DBReplicaRemove) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBReplicaRemove) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbReplicaRemovePayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := validateGroupID(req.GroupID); err != nil {
		return "", err
	}
	cli, err := docker.GetClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	list, err := cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
		filters.Arg("label", dbReplicaGroupLabel+"="+req.GroupID),
		filters.Arg("label", dbReplicaRoleLabel+"=replica"),
	)})
	if err != nil {
		return "", fmt.Errorf("list containers: %w", err)
	}
	var errs []error
	for _, ctr := range list {
		if err := cli.ContainerRemove(ctx, ctr.ID, container.RemoveOptions{Force: true}); err != nil {
			errs = append(errs, fmt.Errorf("remove container: %w", err))
		}
	}
	if err := removeGroupNetwork(ctx, cli, req.GroupID); err != nil {
		errs = append(errs, err)
	}
	if req.DeleteVolume {
		name := replicaVolumeName(req.GroupID)
		v, err := cli.VolumeInspect(ctx, name)
		switch {
		case err == nil && v.Labels[dbReplicaGroupLabel] == req.GroupID:
			if err := cli.VolumeRemove(ctx, name, false); err != nil {
				errs = append(errs, fmt.Errorf("remove volume: %w", err))
			}
		case err == nil:
			errs = append(errs, fmt.Errorf("volume %s does not belong to this group", name))
		case !client.IsErrNotFound(err):
			errs = append(errs, fmt.Errorf("inspect volume: %w", err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(map[string]any{"removed_containers": len(list), "volume_deleted": req.DeleteVolume})
	return strings.TrimSpace(buf.String()), nil
}
