// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"autohost-agent/internal/adapters/docker"
)

// A switchover swaps a group's primary and replica without copying the data again. The API runs, in order:
//
//  1. db.switchover.stop on the primary: a clean shutdown, which sends the last WAL to the replica, and
//     the LSN of its shutdown checkpoint.
//  2. db.switchover.promote on the replica: once it has replayed past that LSN it holds everything the
//     primary had, and is promoted.
//  3. db.replication.prepare on the promoted replica, as for any primary.
//  4. db.switchover.follow on the old primary: it starts as a standby of the new one. Its WAL ends where
//     the new primary's timeline begins, so it follows without pg_rewind.
//
// db.switchover.restart starts the old primary again when step 1 or 2 fails before the replica is promoted.

const (
	switchoverStopTimeout   = 120 // seconds PostgreSQL gets to shut down cleanly
	switchoverCatchUpWithin = 60 * time.Second
)

// pgLSN is a WAL position as PostgreSQL prints it.
var pgLSN = regexp.MustCompile(`^[0-9A-F]{1,8}/[0-9A-F]{1,8}$`)

type dbSwitchoverPayload struct {
	Container string `json:"container"`
	GroupID   string `json:"group_id"`
}

func (p *dbSwitchoverPayload) validate() error {
	if err := validateContainerName(p.Container); err != nil {
		return err
	}
	return validateGroupID(p.GroupID)
}

// pgContainer is what the switchover needs of a PostgreSQL container that may be stopped.
type pgContainer struct {
	running bool
	imageID string
	pgdata  string
}

func inspectPGContainer(ctx context.Context, name string) (*pgContainer, error) {
	cli, err := docker.GetClient()
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	info, err := cli.ContainerInspect(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("container %s not found", name)
	}
	c := &pgContainer{running: info.State != nil && info.State.Running, imageID: info.Image, pgdata: "/var/lib/postgresql/data"}
	if info.Config != nil {
		for _, e := range info.Config.Env {
			if v, ok := strings.CutPrefix(e, "PGDATA="); ok {
				c.pgdata = v
			}
		}
	}
	if !safeContainerPath.MatchString(c.pgdata) || strings.Contains(c.pgdata, "..") {
		return nil, fmt.Errorf("unexpected PGDATA %q", c.pgdata)
	}
	return c, nil
}

// runOnStoppedData runs a command of the container's image over its volumes while it is stopped, without
// network. env names variables taken from vars, so their values stay out of the command line.
func runOnStoppedData(ctx context.Context, container string, c *pgContainer, vars map[string]string, entrypoint string, args ...string) (string, error) {
	cmdArgs := []string{"run", "--rm", "--network", "none", "--volumes-from", container, "--user", "0",
		"-e", "LC_ALL=C", "--entrypoint", entrypoint}
	env := []string{}
	for k, v := range vars {
		cmdArgs = append(cmdArgs, "-e", k)
		env = append(env, k+"="+v)
	}
	cmdArgs = append(cmdArgs, c.imageID)
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.CommandContext(ctx, "docker", cmdArgs...)
	cmd.Env = append(cmd.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, lastLines(stderr.String(), 5, 1000))
	}
	return stdout.String(), nil
}

// shutdownCheckpoint reads pg_control of a stopped database: it must have shut down cleanly, and its last
// checkpoint is the end of its WAL.
func shutdownCheckpoint(ctx context.Context, container string, c *pgContainer) (string, error) {
	out, err := runOnStoppedData(ctx, container, c, nil, "pg_controldata", c.pgdata)
	if err != nil {
		return "", fmt.Errorf("pg_controldata: %w", err)
	}
	return parseControlData(out)
}

func parseControlData(out string) (string, error) {
	state, lsn := "", ""
	for _, line := range strings.Split(out, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(name) {
		case "Database cluster state":
			state = strings.TrimSpace(value)
		case "Latest checkpoint location":
			lsn = strings.TrimSpace(value)
		}
	}
	if state != "shut down" {
		return "", fmt.Errorf("the database did not shut down cleanly (state %q)", state)
	}
	if !pgLSN.MatchString(lsn) {
		return "", fmt.Errorf("unexpected checkpoint location %q", lsn)
	}
	return lsn, nil
}

// ─── db.switchover.stop ──────────────────────────────────────────────────────

// DBSwitchoverStop stops a group's primary cleanly, once its replica is streaming, and returns the end of
// its WAL. If anything fails once it is stopped, it is started again.
type DBSwitchoverStop struct{}

func (c *DBSwitchoverStop) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBSwitchoverStop) ExecuteWithOutput(ctx context.Context, payload map[string]any) (_ string, err error) {
	var req dbSwitchoverPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := req.validate(); err != nil {
		return "", err
	}
	ctr, err := inspectPGContainer(ctx, req.Container)
	if err != nil {
		return "", err
	}
	if !ctr.running {
		return "", fmt.Errorf("container %s is not running", req.Container)
	}
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	slot := sqlLiteral(replicationSlot(req.GroupID))
	row, err := psqlRow(ctx, req.Container, user, fmt.Sprintf(`SELECT pg_is_in_recovery(),
		EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = %[1]s),
		coalesce((SELECT state FROM pg_stat_replication WHERE application_name = %[1]s LIMIT 1), ''),
		current_setting('data_directory'), current_setting('hba_file');`, slot))
	if err != nil {
		return "", err
	}
	switch {
	case len(row) != 5:
		return "", fmt.Errorf("unexpected answer from PostgreSQL")
	case row[0] != "f" || row[1] != "t":
		return "", fmt.Errorf("container %s is not this group's primary", req.Container)
	case row[2] != "streaming":
		return "", fmt.Errorf("the replica is not streaming (%q): the roles can only be switched while it follows", row[2])
	case row[3] != ctr.pgdata || row[4] != ctr.pgdata+"/pg_hba.conf":
		// db.switchover.follow edits the stopped database's files where the official image keeps them.
		return "", fmt.Errorf("the data directory or pg_hba.conf are not where the container's PGDATA says")
	}

	// A checkpoint now leaves little for the shutdown checkpoint to write, so the stop is quick.
	if _, err := runPsql(ctx, req.Container, user, "CHECKPOINT;"); err != nil {
		return "", fmt.Errorf("checkpoint: %w", err)
	}
	if out, err := exec.CommandContext(ctx, "docker", "stop", "-t", fmt.Sprint(switchoverStopTimeout), req.Container).CombinedOutput(); err != nil {
		startAgain(req.Container)
		return "", fmt.Errorf("stop: %w: %s", err, strings.TrimSpace(string(out)))
	}
	lsn, err := shutdownCheckpoint(ctx, req.Container, ctr)
	if err != nil {
		startAgain(req.Container)
		return "", err
	}
	out, _ := json.Marshal(map[string]string{"final_lsn": lsn})
	return string(out), nil
}

// startAgain brings back a primary the switchover stopped, when it cannot go on.
func startAgain(container string) {
	if out, err := exec.Command("docker", "start", container).CombinedOutput(); err != nil {
		log.Printf("[db.switchover] could not start %s again: %v: %s", container, err, strings.TrimSpace(string(out)))
	}
}

// ─── db.switchover.promote ───────────────────────────────────────────────────

// DBSwitchoverPromote promotes a group's replica once it has replayed everything the stopped primary wrote.
// When it does not get there, it reports promoted false without promoting, and the API starts the primary
// again. A failed job means the promotion was tried, and the replica may be read-write.
type DBSwitchoverPromote struct{}

type dbSwitchoverPromotePayload struct {
	dbSwitchoverPayload
	// AfterLSN is the primary's shutdown checkpoint: the replica has it all once it replayed past it.
	AfterLSN string `json:"after_lsn"`
}

type dbSwitchoverPromoteResult struct {
	Promoted bool   `json:"promoted"`
	Reason   string `json:"reason,omitempty"`
}

func (c *DBSwitchoverPromote) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBSwitchoverPromote) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbSwitchoverPromotePayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := req.validate(); err != nil {
		return "", err
	}
	if !pgLSN.MatchString(req.AfterLSN) {
		return "", fmt.Errorf("invalid after_lsn")
	}
	notPromoted := func(reason string) (string, error) {
		log.Printf("[db.switchover.promote] %s: not promoted: %s", req.GroupID, reason)
		out, _ := json.Marshal(dbSwitchoverPromoteResult{Reason: reason})
		return string(out), nil
	}
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	if err := checkFollowsGroup(ctx, req.Container, user, req.GroupID); err != nil {
		return notPromoted(err.Error())
	}
	caughtUp := fmt.Sprintf("SELECT coalesce(pg_last_wal_replay_lsn() > %s::pg_lsn, false);", sqlLiteral(req.AfterLSN))
	deadline := time.Now().Add(switchoverCatchUpWithin)
	for {
		out, err := runPsql(ctx, req.Container, user, caughtUp)
		if err == nil && out == "t" {
			break
		}
		if time.Now().After(deadline) {
			return notPromoted(fmt.Sprintf("the replica did not replay up to %s within %s", req.AfterLSN, switchoverCatchUpWithin))
		}
		select {
		case <-ctx.Done():
			return notPromoted(ctx.Err().Error())
		case <-time.After(time.Second):
		}
	}
	if err := promoteStandby(ctx, req.Container, user, req.GroupID); err != nil {
		return "", err
	}
	out, _ := json.Marshal(dbSwitchoverPromoteResult{Promoted: true})
	return string(out), nil
}

// ─── db.switchover.follow ────────────────────────────────────────────────────

// DBSwitchoverFollow starts a stopped primary as a standby of the group's new primary: standby.signal and
// the connection in postgresql.auto.conf, as pg_basebackup -R writes them. It drops the group's slot, kept
// from when it was the primary, and its relay.
type DBSwitchoverFollow struct{}

type dbSwitchoverFollowPayload struct {
	dbSwitchoverPayload
	PrimaryHost string `json:"primary_host"`
	PrimaryPort string `json:"primary_port"`
	Password    string `json:"password"`
}

// followScript checks the stopped database is the group's (its pg_hba.conf has the group's rule) and was
// shut down cleanly, then points it at the new primary. synchronous_standby_names goes too: only a primary
// waits for replicas, and db.replication.prepare sets it again if it becomes one.
const followScript = `set -e
D="$1"
state=$(pg_controldata "$D" | sed -n 's/^Database cluster state: *//p')
[ "$state" = "shut down" ] || { echo "the database was not shut down cleanly ($state)" >&2; exit 3; }
grep -qF -- "$AUTOHOST_TAG" "$D/pg_hba.conf" || { echo "this is not the group's database" >&2; exit 4; }
A="$D/postgresql.auto.conf"
T="$D/postgresql.auto.conf.autohost"
{
  [ -f "$A" ] && grep -vE '^[[:space:]]*(primary_conninfo|primary_slot_name|synchronous_standby_names)[[:space:]]*=' "$A" || true
  printf "primary_conninfo = '%s'\nprimary_slot_name = '%s'\n" "$AUTOHOST_CONNINFO" "$AUTOHOST_SLOT"
} > "$T"
owner=$(stat -c %u:%g "$D/PG_VERSION")
touch "$D/standby.signal"
chown "$owner" "$T" "$D/standby.signal"
chmod 600 "$T" "$D/standby.signal"
mv "$T" "$A"
`

func (c *DBSwitchoverFollow) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBSwitchoverFollow) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbSwitchoverFollowPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := req.validate(); err != nil {
		return "", err
	}
	if err := validateVPNAddress("primary_host", req.PrimaryHost); err != nil {
		return "", err
	}
	if !safePort(req.PrimaryPort) {
		return "", fmt.Errorf("invalid primary_port")
	}
	if !safeReplicationPassword.MatchString(req.Password) {
		return "", fmt.Errorf("invalid password")
	}
	ctr, err := inspectPGContainer(ctx, req.Container)
	if err != nil {
		return "", err
	}
	if ctr.running {
		return "", fmt.Errorf("container %s is running: only a primary stopped by the switchover can follow", req.Container)
	}
	slot := replicationSlot(req.GroupID)
	conninfo := fmt.Sprintf("host=%s port=%s user=%s password=%s application_name=%s",
		req.PrimaryHost, req.PrimaryPort, replicatorRole, req.Password, slot)
	if _, err := runOnStoppedData(ctx, req.Container, ctr, map[string]string{
		"AUTOHOST_CONNINFO": conninfo, "AUTOHOST_SLOT": slot, "AUTOHOST_TAG": hbaTag(req.GroupID),
	}, "sh", "-c", followScript, "sh", ctr.pgdata); err != nil {
		return "", fmt.Errorf("point the database at the new primary: %w", err)
	}

	// Its relay forwarded to it as a primary; the new primary's node has its own.
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", relayContainerName(req.GroupID)).Run()
	if out, err := exec.CommandContext(ctx, "docker", "start", req.Container).CombinedOutput(); err != nil {
		return "", fmt.Errorf("start: %w: %s", err, strings.TrimSpace(string(out)))
	}
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	if err := waitForStandby(ctx, req.Container, user); err != nil {
		return "", err
	}
	// A slot nobody uses would keep WAL here forever.
	if _, err := runPsql(ctx, req.Container, user, fmt.Sprintf(
		"SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = %s AND NOT active;",
		sqlLiteral(slot))); err != nil {
		log.Printf("[db.switchover.follow] %s: drop the old slot: %v", req.GroupID, err)
	}
	return `{"following":true}`, nil
}

// ─── db.switchover.restart ───────────────────────────────────────────────────

// DBSwitchoverRestart starts again a primary the switchover stopped, when the replica was not promoted.
type DBSwitchoverRestart struct{}

func (c *DBSwitchoverRestart) Execute(ctx context.Context, payload map[string]any) error {
	_, err := c.ExecuteWithOutput(ctx, payload)
	return err
}

func (c *DBSwitchoverRestart) ExecuteWithOutput(ctx context.Context, payload map[string]any) (string, error) {
	var req dbSwitchoverPayload
	if err := decodePayload(payload, &req); err != nil {
		return "", err
	}
	if err := req.validate(); err != nil {
		return "", err
	}
	ctr, err := inspectPGContainer(ctx, req.Container)
	if err != nil {
		return "", err
	}
	if !ctr.running {
		if out, err := exec.CommandContext(ctx, "docker", "start", req.Container).CombinedOutput(); err != nil {
			return "", fmt.Errorf("start: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	user := pgAdminUser(getPgContainerEnv(ctx, req.Container))
	deadline := time.Now().Add(replicaReadyTimeout)
	for {
		out, err := runPsql(ctx, req.Container, user, "SELECT pg_is_in_recovery();")
		if err == nil && out == "f" {
			return `{"running":true}`, nil
		}
		if err == nil {
			return "", fmt.Errorf("container %s started as a replica", req.Container)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("container %s did not accept connections again: %v", req.Container, err)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
