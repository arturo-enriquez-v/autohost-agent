// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 Arturo (AutoHost)

// Package cloudflared runs this node's Cloudflare Tunnel. The user authorizes their own zone with
// `cloudflared tunnel login` (cert.pem stays on the node), the agent creates a tunnel for the node, writes
// config.yml from the routes the API sends, points each hostname at the tunnel and keeps `cloudflared tunnel
// run` alive. Traffic goes from Cloudflare to 127.0.0.1:<port> on this node.
package cloudflared

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxLogLines  = 50
	loginTimeout = 15 * time.Minute
	// loginURLWait is how long StartLogin waits for cloudflared to print the authorization link.
	loginURLWait = 15 * time.Second
	minBackoff   = 2 * time.Second
	maxBackoff   = 2 * time.Minute
	cmdTimeout   = 30 * time.Second
)

var (
	authURLRe         = regexp.MustCompile(`https://dash\.cloudflare\.com/[^\s"']+`)
	tunnelNameCleaner = regexp.MustCompile(`[^a-z0-9-]+`)
	// ErrNotConnected is returned by operations that need a Cloudflare account on the node.
	ErrNotConnected = errors.New("no Cloudflare account is connected on this node: log in first")
)

// state is what the agent keeps in state.json: the node's tunnel and the routes it serves.
type state struct {
	TunnelID   string  `json:"tunnel_id,omitempty"`
	TunnelName string  `json:"tunnel_name,omitempty"`
	Zone       string  `json:"zone,omitempty"`
	Routes     []Route `json:"routes"`
}

// Status is what the agent reports to the API after every tunnel command.
type Status struct {
	// Installed is true when a cloudflared binary is available without downloading.
	Installed bool `json:"installed"`
	// Authenticated is true when cert.pem (a Cloudflare login) is on the node.
	Authenticated bool   `json:"authenticated"`
	Zone          string `json:"zone,omitempty"`
	TunnelID      string `json:"tunnel_id,omitempty"`
	TunnelName    string `json:"tunnel_name,omitempty"`
	// Running is true while `cloudflared tunnel run` is up; Connections counts its links to Cloudflare.
	Running     bool `json:"running"`
	Connections int  `json:"connections"`
	// LoginInProgress is true while `cloudflared tunnel login` waits for the user; LoginURL is its link.
	LoginInProgress bool     `json:"login_in_progress"`
	LoginURL        string   `json:"login_url,omitempty"`
	Error           string   `json:"error,omitempty"`
	Routes          []Route  `json:"routes"`
	Logs            []string `json:"logs"`
}

// Manager owns the node's tunnel. Use Default in the agent.
type Manager struct {
	dir  string
	http *http.Client
	// binary returns the cloudflared to run, downloading it if needed (replaced in tests).
	binary func() (string, error)

	// opMu runs one tunnel change at a time (login completion, apply, disconnect).
	opMu sync.Mutex

	mu           sync.Mutex
	st           state
	logs         []string
	lastErr      string
	loginCmd     *exec.Cmd
	loginURL     string
	loginRunning bool
	runCmd       *exec.Cmd
	runWanted    bool
	restart      bool
	metricsAddr  string
	supervising  bool
	wake         chan struct{}
}

// New returns a manager that keeps its files under dir.
func New(dir string) *Manager {
	m := &Manager{
		dir:  dir,
		http: &http.Client{Timeout: 15 * time.Second},
		wake: make(chan struct{}, 1),
	}
	m.binary = func() (string, error) { return ensureBinary(filepath.Join(dir, "bin")) }
	m.load()
	return m
}

func (m *Manager) homeDir() string            { return filepath.Join(m.dir, ".cloudflared") }
func (m *Manager) certPath() string           { return filepath.Join(m.homeDir(), "cert.pem") }
func (m *Manager) configPath() string         { return filepath.Join(m.dir, "config.yml") }
func (m *Manager) statePath() string          { return filepath.Join(m.dir, "state.json") }
func (m *Manager) credsPath(id string) string { return filepath.Join(m.homeDir(), id+".json") }

func (m *Manager) authenticated() bool {
	info, err := os.Stat(m.certPath())
	return err == nil && info.Size() > 0
}

func (m *Manager) hasCredentials(id string) bool {
	if id == "" {
		return false
	}
	_, err := os.Stat(m.credsPath(id))
	return err == nil
}

// env makes cloudflared read and write everything under the manager's directory.
func (m *Manager) env() []string {
	out := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "TUNNEL_") {
			out = append(out, kv)
		}
	}
	return append(out, "HOME="+m.dir, "TUNNEL_ORIGIN_CERT="+m.certPath())
}

func (m *Manager) load() {
	m.st = state{Routes: []Route{}}
	data, err := os.ReadFile(m.statePath())
	if err != nil {
		return
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		log.Printf("[cloudflared] ignoring unreadable %s: %v", m.statePath(), err)
		return
	}
	if st.Routes == nil {
		st.Routes = []Route{}
	}
	m.st = st
}

// save writes the state; the caller holds m.mu.
func (m *Manager) save() error {
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.statePath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath())
}

func (m *Manager) appendLog(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs = append(m.logs, line)
	if len(m.logs) > maxLogLines {
		m.logs = m.logs[len(m.logs)-maxLogLines:]
	}
}

func (m *Manager) setErr(msg string) {
	m.mu.Lock()
	m.lastErr = msg
	m.mu.Unlock()
	if msg != "" {
		m.appendLog("[error] " + msg)
	}
}

// Status returns the tunnel's current state.
func (m *Manager) Status(ctx context.Context) Status {
	_, installed := installedBinary(filepath.Join(m.dir, "bin"))
	m.mu.Lock()
	s := Status{
		Installed:       installed,
		Authenticated:   m.authenticated(),
		Zone:            m.st.Zone,
		TunnelID:        m.st.TunnelID,
		TunnelName:      m.st.TunnelName,
		Running:         m.runCmd != nil,
		LoginInProgress: m.loginRunning,
		LoginURL:        m.loginURL,
		Error:           m.lastErr,
		Routes:          append([]Route{}, m.st.Routes...),
		Logs:            append([]string{}, m.logs...),
	}
	addr := m.metricsAddr
	m.mu.Unlock()
	if s.Running && addr != "" {
		s.Connections = m.readyConnections(ctx, addr)
	}
	return s
}

// readyConnections asks cloudflared's metrics server how many connections to Cloudflare are up.
func (m *Manager) readyConnections(ctx context.Context, addr string) int {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/ready", nil)
	if err != nil {
		return 0
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	var ready struct {
		ReadyConnections int `json:"readyConnections"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&ready); err != nil {
		return 0
	}
	return ready.ReadyConnections
}

// Resume starts the tunnel saved by a previous run of the agent, if any.
func (m *Manager) Resume() {
	m.mu.Lock()
	id := m.st.TunnelID
	m.mu.Unlock()
	if !m.hasCredentials(id) {
		return
	}
	if _, err := os.Stat(m.configPath()); err != nil {
		return
	}
	m.startRunning()
}

// ─── Login ──────────────────────────────────────────────────────────────────

// StartLogin runs `cloudflared tunnel login` and returns once it printed the authorization link (or after
// loginURLWait). The login keeps waiting in the background; once the user authorizes a zone, the node's
// tunnel is created and started with the saved routes. A previous login stays in place until a new one
// succeeds, so a running tunnel is not affected.
func (m *Manager) StartLogin(ctx context.Context) (Status, error) {
	bin, err := m.binary()
	if err != nil {
		m.setErr("could not install cloudflared: " + err.Error())
		return m.Status(ctx), fmt.Errorf("could not install cloudflared: %w", err)
	}
	if err := os.MkdirAll(m.homeDir(), 0o700); err != nil {
		return m.Status(ctx), err
	}

	m.mu.Lock()
	if m.loginCmd != nil && m.loginCmd.Process != nil {
		_ = m.loginCmd.Process.Kill()
	}
	m.loginURL, m.lastErr, m.loginRunning = "", "", true
	m.mu.Unlock()

	// cloudflared refuses to log in over an existing cert.pem: keep it aside and put it back if this login
	// does not finish.
	prev := m.certPath() + ".prev"
	if m.authenticated() {
		if err := os.Rename(m.certPath(), prev); err != nil {
			m.finishLogin(nil, "could not move the previous login aside: "+err.Error())
			return m.Status(ctx), err
		}
	}

	loginCtx, cancel := context.WithTimeout(context.Background(), loginTimeout)
	cmd := exec.CommandContext(loginCtx, bin, "tunnel", "login")
	cmd.Env = m.env()
	cmd.Dir = m.dir
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		cancel()
		restoreCert(prev, m.certPath())
		m.finishLogin(nil, "could not start cloudflared login: "+err.Error())
		return m.Status(ctx), err
	}
	m.mu.Lock()
	m.loginCmd = cmd
	m.mu.Unlock()

	found := make(chan struct{})
	var once sync.Once
	scan := func(r io.Reader) {
		s := bufio.NewScanner(r)
		for s.Scan() {
			line := s.Text()
			m.appendLog("[login] " + line)
			if u := authURLRe.FindString(line); u != "" {
				m.mu.Lock()
				if m.loginCmd == cmd && m.loginURL == "" {
					m.loginURL = u
				}
				m.mu.Unlock()
				once.Do(func() { close(found) })
			}
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); scan(stdout) }()
	go func() { defer wg.Done(); scan(stderr) }()

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		wg.Wait()
		waitErr := cmd.Wait()
		cancel()
		if m.authenticated() {
			_ = os.Remove(prev)
			m.appendLog("[login] Cloudflare account authorized")
			m.finishLogin(cmd, "")
			if err := m.afterLogin(); err != nil {
				m.setErr(err.Error())
			}
			return
		}
		restoreCert(prev, m.certPath())
		msg := "login ended before a zone was authorized"
		if waitErr != nil {
			msg = fmt.Sprintf("%s (%v)", msg, waitErr)
		}
		m.finishLogin(cmd, msg)
	}()

	select {
	case <-found:
	case <-exited:
	case <-time.After(loginURLWait):
	case <-ctx.Done():
	}
	return m.Status(ctx), nil
}

func restoreCert(prev, cert string) {
	if _, err := os.Stat(prev); err == nil {
		_ = os.Rename(prev, cert)
	}
}

// finishLogin clears the login process (if it is still the current one) and records errMsg.
func (m *Manager) finishLogin(cmd *exec.Cmd, errMsg string) {
	m.mu.Lock()
	if cmd == nil || m.loginCmd == cmd {
		m.loginCmd, m.loginRunning, m.loginURL = nil, false, ""
		if errMsg != "" {
			m.lastErr = errMsg
		}
	}
	m.mu.Unlock()
	if errMsg != "" {
		m.appendLog("[error] " + errMsg)
	}
}

// afterLogin learns the authorized zone, makes sure the node has a tunnel in that account and applies the
// saved routes.
func (m *Manager) afterLogin() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	zone, err := m.zoneName(ctx)
	if err != nil {
		m.appendLog("[login] could not read the authorized zone: " + err.Error())
	}
	m.mu.Lock()
	if zone != "" && zone != m.st.Zone {
		m.st.Zone = zone
		// Records made for another zone do not count for this one.
		for i := range m.st.Routes {
			m.st.Routes[i].DNSConfigured, m.st.Routes[i].DNSMessage = false, ""
		}
	}
	err = m.save()
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("save tunnel state: %w", err)
	}
	return m.reconcile(ctx)
}

// ─── Tunnel and routes ──────────────────────────────────────────────────────

// Apply makes the routes the node's tunnel serves exactly routes. Without a Cloudflare login they are only
// saved, and applied once the user logs in.
func (m *Manager) Apply(ctx context.Context, routes []Route) (Status, error) {
	if err := ValidateRoutes(routes); err != nil {
		return m.Status(ctx), err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	old := make(map[string]Route, len(m.st.Routes))
	for _, r := range m.st.Routes {
		old[r.Hostname] = r
	}
	next := make([]Route, 0, len(routes))
	for _, r := range routes {
		nr := Route{Hostname: r.Hostname, Port: r.Port}
		if prev, ok := old[r.Hostname]; ok {
			nr.DNSConfigured, nr.DNSMessage = prev.DNSConfigured, prev.DNSMessage
			delete(old, r.Hostname)
		}
		next = append(next, nr)
	}
	m.st.Routes = next
	tunnelID := m.st.TunnelID
	err := m.save()
	m.mu.Unlock()
	if err != nil {
		return m.Status(ctx), fmt.Errorf("save tunnel state: %w", err)
	}

	if !m.authenticated() {
		return m.Status(ctx), nil
	}
	// Removed hostnames stop resolving to this tunnel.
	for host, r := range old {
		if !r.DNSConfigured || tunnelID == "" {
			continue
		}
		if err := m.deleteTunnelCNAME(ctx, host, tunnelID); err != nil {
			m.appendLog(fmt.Sprintf("[dns] could not remove the record of %s: %v", host, err))
		} else {
			m.appendLog("[dns] removed the record of " + host)
		}
	}
	if err := m.reconcile(ctx); err != nil {
		m.setErr(err.Error())
		return m.Status(ctx), err
	}
	return m.Status(ctx), nil
}

// reconcile creates the tunnel if needed, points every route not yet configured at it, writes config.yml
// and (re)starts cloudflared. The caller holds opMu.
func (m *Manager) reconcile(ctx context.Context) error {
	bin, err := m.binary()
	if err != nil {
		return fmt.Errorf("could not install cloudflared: %w", err)
	}
	if !m.authenticated() {
		return ErrNotConnected
	}
	id, err := m.ensureTunnel(ctx, bin)
	if err != nil {
		return err
	}

	m.mu.Lock()
	routes := append([]Route{}, m.st.Routes...)
	zone := m.st.Zone
	m.mu.Unlock()
	for i, r := range routes {
		if r.DNSConfigured {
			continue
		}
		if zone != "" && !InZone(r.Hostname, zone) {
			routes[i].DNSMessage = fmt.Sprintf("%s is not in the authorized zone %s", r.Hostname, zone)
			continue
		}
		out, err := m.run(ctx, bin, "tunnel", "route", "dns", "--overwrite-dns", id, r.Hostname)
		routes[i].DNSConfigured = err == nil
		routes[i].DNSMessage = lastLine(out)
		if err != nil && routes[i].DNSMessage == "" {
			routes[i].DNSMessage = err.Error()
		}
	}

	m.mu.Lock()
	// Keep the results for routes that are still wanted (Apply holds opMu, so the list did not change).
	byHost := make(map[string]Route, len(routes))
	for _, r := range routes {
		byHost[r.Hostname] = r
	}
	for i, r := range m.st.Routes {
		if got, ok := byHost[r.Hostname]; ok {
			m.st.Routes[i] = got
		}
	}
	saveErr := m.save()
	cfg, cfgErr := BuildConfig(id, m.credsPath(id), m.st.Routes)
	m.mu.Unlock()
	if saveErr != nil {
		return fmt.Errorf("save tunnel state: %w", saveErr)
	}
	if cfgErr != nil {
		return cfgErr
	}
	if err := os.WriteFile(m.configPath(), []byte(cfg), 0o600); err != nil {
		return fmt.Errorf("write config.yml: %w", err)
	}
	m.setErr("")
	m.startRunning()
	return nil
}

// ensureTunnel returns the node's tunnel in the logged-in account, creating it when the node has none or
// its tunnel belongs to another account.
func (m *Manager) ensureTunnel(ctx context.Context, bin string) (string, error) {
	m.mu.Lock()
	id, name := m.st.TunnelID, m.st.TunnelName
	m.mu.Unlock()
	if m.hasCredentials(id) {
		if _, err := m.run(ctx, bin, "tunnel", "info", id); err == nil {
			return id, nil
		}
		m.appendLog("[tunnel] the saved tunnel is not in this Cloudflare account; creating a new one")
	}
	if name == "" {
		host, _ := os.Hostname()
		label := strings.Trim(tunnelNameCleaner.ReplaceAllString(strings.ToLower(host), "-"), "-")
		if label == "" {
			label = "node"
		}
		name = "autohost-" + label
	}
	createName := name
	out, err := m.run(ctx, bin, "tunnel", "create", createName)
	if err != nil && strings.Contains(strings.ToLower(out), "already exist") {
		createName = fmt.Sprintf("%s-%d", name, time.Now().Unix()%100000)
		out, err = m.run(ctx, bin, "tunnel", "create", createName)
	}
	if err != nil {
		return "", fmt.Errorf("create tunnel: %s", firstNonEmpty(lastLine(out), err.Error()))
	}
	newID := uuidRe.FindString(out)
	if newID == "" || !m.hasCredentials(newID) {
		return "", fmt.Errorf("create tunnel: could not find the new tunnel's credentials")
	}

	m.mu.Lock()
	if old := m.st.TunnelID; old != "" && old != newID {
		_ = os.Remove(m.credsPath(old))
	}
	m.st.TunnelID, m.st.TunnelName = newID, createName
	for i := range m.st.Routes {
		m.st.Routes[i].DNSConfigured, m.st.Routes[i].DNSMessage = false, ""
	}
	err = m.save()
	m.mu.Unlock()
	if err != nil {
		return "", fmt.Errorf("save tunnel state: %w", err)
	}
	m.appendLog(fmt.Sprintf("[tunnel] created %s (%s)", createName, newID))
	return newID, nil
}

// run executes a short cloudflared command, logging its output.
func (m *Manager) run(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = m.env()
	cmd.Dir = m.dir
	out, err := cmd.CombinedOutput()
	tag := strings.Join(args[:min(3, len(args))], " ")
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		m.appendLog("[" + tag + "] " + line)
	}
	return string(out), err
}

// Disconnect stops the tunnel, removes the DNS records of its routes and the tunnel itself from the
// Cloudflare account (best effort), and forgets the login. The routes are dropped too: the API sends them
// again after the next login.
func (m *Manager) Disconnect(ctx context.Context) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.loginCmd != nil && m.loginCmd.Process != nil {
		_ = m.loginCmd.Process.Kill()
	}
	m.loginCmd, m.loginRunning, m.loginURL = nil, false, ""
	m.mu.Unlock()
	m.stopRunning()

	m.mu.Lock()
	st := m.st
	m.mu.Unlock()
	if m.authenticated() && st.TunnelID != "" {
		for _, r := range st.Routes {
			if r.DNSConfigured {
				if err := m.deleteTunnelCNAME(ctx, r.Hostname, st.TunnelID); err != nil {
					m.appendLog(fmt.Sprintf("[dns] could not remove the record of %s: %v", r.Hostname, err))
				}
			}
		}
		if bin, err := m.binary(); err == nil {
			_, _ = m.run(ctx, bin, "tunnel", "cleanup", st.TunnelID)
			if _, err := m.run(ctx, bin, "tunnel", "delete", "-f", st.TunnelID); err != nil {
				m.appendLog("[tunnel] could not delete the tunnel from the Cloudflare account; delete it in the dashboard")
			}
		}
	}
	if st.TunnelID != "" {
		_ = os.Remove(m.credsPath(st.TunnelID))
	}
	_ = os.Remove(m.certPath())
	_ = os.Remove(m.certPath() + ".prev")
	_ = os.Remove(m.configPath())

	m.mu.Lock()
	m.st = state{Routes: []Route{}}
	m.lastErr = ""
	err := m.save()
	m.mu.Unlock()
	m.appendLog("[tunnel] Cloudflare disconnected")
	return m.Status(ctx), err
}

// ─── Process supervision ────────────────────────────────────────────────────

func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// startRunning (re)starts `cloudflared tunnel run` with the current config.yml.
func (m *Manager) startRunning() {
	m.mu.Lock()
	m.runWanted, m.restart = true, true
	if m.runCmd != nil && m.runCmd.Process != nil {
		_ = m.runCmd.Process.Kill()
	}
	start := !m.supervising
	m.supervising = true
	m.mu.Unlock()
	if start {
		go m.supervise()
	}
	m.poke()
}

func (m *Manager) stopRunning() {
	m.mu.Lock()
	m.runWanted = false
	cmd := m.runCmd
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	m.mu.Unlock()
	m.poke()
	// Wait for the process to go, so a following disconnect does not race its connections.
	for i := 0; i < 50; i++ {
		m.mu.Lock()
		gone := m.runCmd == nil
		m.mu.Unlock()
		if gone {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// supervise keeps cloudflared running while it is wanted, restarting it with a growing pause when it exits
// on its own.
func (m *Manager) supervise() {
	backoff := minBackoff
	for {
		m.mu.Lock()
		wanted, id := m.runWanted, m.st.TunnelID
		m.restart = false
		m.mu.Unlock()
		if !wanted || id == "" {
			<-m.wake
			continue
		}
		started := time.Now()
		err := m.runOnce(id)

		m.mu.Lock()
		restart, wanted := m.restart, m.runWanted
		m.mu.Unlock()
		if restart || !wanted {
			backoff = minBackoff
			continue
		}
		if time.Since(started) > 5*time.Minute {
			backoff = minBackoff
		}
		m.setErr(fmt.Sprintf("cloudflared stopped (%v); restarting in %s", err, backoff))
		select {
		case <-m.wake:
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// runOnce runs `cloudflared tunnel run` until it exits.
func (m *Manager) runOnce(id string) error {
	bin, err := m.binary()
	if err != nil {
		return err
	}
	addr, err := freeLocalAddr()
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, "tunnel", "--no-autoupdate", "--metrics", addr, "--config", m.configPath(), "run", id)
	cmd.Env = m.env()
	cmd.Dir = m.dir
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()

	m.mu.Lock()
	if !m.runWanted || m.restart {
		m.mu.Unlock()
		return errors.New("restart requested")
	}
	if err := cmd.Start(); err != nil {
		m.mu.Unlock()
		return err
	}
	m.runCmd, m.metricsAddr = cmd, addr
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, r := range []io.Reader{stdout, stderr} {
		wg.Add(1)
		go func(r io.Reader) {
			defer wg.Done()
			s := bufio.NewScanner(r)
			for s.Scan() {
				m.appendLog(s.Text())
			}
		}(r)
	}
	wg.Wait()
	err = cmd.Wait()

	m.mu.Lock()
	if m.runCmd == cmd {
		m.runCmd, m.metricsAddr = nil, ""
	}
	m.mu.Unlock()
	return err
}

// freeLocalAddr picks a free loopback port for cloudflared's metrics server.
func freeLocalAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return "127.0.0.1:" + strconv.Itoa(l.Addr().(*net.TCPAddr).Port), nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
