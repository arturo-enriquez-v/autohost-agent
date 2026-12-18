// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

package dispatcher

import (
	"context"
	"strings"
	"testing"
)

func TestParseControlData(t *testing.T) {
	clean := "pg_control version number:            1300\nDatabase cluster state:               shut down\n" +
		"Latest checkpoint location:           0/30546B0\nLatest checkpoint's REDO location:    0/30546B0\n"
	if lsn, err := parseControlData(clean); err != nil || lsn != "0/30546B0" {
		t.Fatalf("got %q, %v", lsn, err)
	}
	for name, out := range map[string]string{
		"still running": strings.Replace(clean, "shut down", "in production", 1),
		"crashed":       strings.Replace(clean, "shut down", "shut down in recovery", 1),
		"bad location":  strings.Replace(clean, "0/30546B0\nLatest", "0/3054'\nLatest", 1),
		"empty":         "",
	} {
		if _, err := parseControlData(out); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSwitchoverRejectsBadParams(t *testing.T) {
	// Checked before anything touches Docker or PostgreSQL: the LSN ends up in SQL, the rest in a
	// connection string written to the database's configuration.
	base := map[string]any{"container": "pg", "group_id": testGroupID}
	with := func(extra map[string]any) map[string]any {
		p := map[string]any{}
		for k, v := range base {
			p[k] = v
		}
		for k, v := range extra {
			p[k] = v
		}
		return p
	}
	follow := map[string]any{"primary_host": "100.64.0.2", "primary_port": "5432", "password": strings.Repeat("a", 32)}
	cases := []struct {
		name string
		cmd  interface {
			ExecuteWithOutput(context.Context, map[string]any) (string, error)
		}
		payload map[string]any
		want    string
	}{
		{"stop bad group", &DBSwitchoverStop{}, with(map[string]any{"group_id": "x"}), "group_id"},
		{"stop bad container", &DBSwitchoverStop{}, with(map[string]any{"container": "-x"}), "container"},
		{"promote without lsn", &DBSwitchoverPromote{}, base, "after_lsn"},
		{"promote lsn injection", &DBSwitchoverPromote{}, with(map[string]any{"after_lsn": "0/1'; DROP TABLE x; --"}), "after_lsn"},
		{"follow host", &DBSwitchoverFollow{}, with(map[string]any{"primary_host": "h' x", "primary_port": "5432", "password": follow["password"]}), "primary_host"},
		{"follow port", &DBSwitchoverFollow{}, with(map[string]any{"primary_host": "100.64.0.2", "primary_port": "5432 x", "password": follow["password"]}), "primary_port"},
		{"follow password quote", &DBSwitchoverFollow{}, with(map[string]any{"primary_host": "100.64.0.2", "primary_port": "5432", "password": strings.Repeat("a", 30) + "' x"}), "password"},
		{"restart bad group", &DBSwitchoverRestart{}, with(map[string]any{"group_id": ""}), "group_id"},
	}
	for _, c := range cases {
		if _, err := c.cmd.ExecuteWithOutput(context.Background(), c.payload); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want one about %s", c.name, err, c.want)
		}
	}
}
