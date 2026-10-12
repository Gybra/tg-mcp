package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testCredentials = `{"api_id":12345,"api_hash":"0123456789abcdef0123456789abcdef"}`

type cliHarness struct {
	cli      *CLI
	out      bytes.Buffer
	errOut   bytes.Buffer
	runner   *commandLog
	spawned  [][]string
	running  bool
	stopped  int
	console  *fakeConsole
	methods  []string
	answered []LoginAnswer
	logouts  int
}

func newCLIHarness(t *testing.T) *cliHarness {
	t.Helper()
	h := &cliHarness{runner: &commandLog{}, console: &fakeConsole{interactive: true}}
	home := t.TempDir()
	h.cli = &CLI{
		Stdin: strings.NewReader(""), Stdout: &h.out, Stderr: &h.errOut, Console: h.console,
		Command: func(ctx context.Context, name string, args ...string) error {
			for _, a := range args {
				if a == "bootstrap" || a == "kickstart" {
					h.running = true // the service manager starts the bridge
				}
			}
			return h.runner.run(ctx, name, args...)
		},
		Executable: filepath.Join(home, "bin", "telegram-mcp"),
		Service:    ServiceConfig{Platform: "darwin", BinaryPath: filepath.Join(home, "bin", "telegram-mcp"), Home: home, ConfigHome: filepath.Join(home, ".config"), UID: "501", TempDir: t.TempDir()},
		DataDir:    filepath.Join(home, "data"),
		Spawn: func(binary string, args ...string) error {
			h.spawned = append(h.spawned, append([]string{binary}, args...))
			h.running = true
			return nil
		},
		Status: func(context.Context) (APIStatus, error) {
			if !h.running {
				return APIStatus{}, ErrBridgeUnreachable
			}
			state := "not_logged_in"
			if hasSession(h.cli.DataDir) {
				state = "online"
			}
			return APIStatus{State: state, Connected: state == "online"}, nil
		},
		Shutdown: func(context.Context) error {
			if !h.running {
				return ErrBridgeUnreachable
			}
			h.running = false
			h.stopped++
			return nil
		},
		Login: func(_ context.Context, dataDir, method string, out func(LoginEvent), answer func() (LoginAnswer, error)) error {
			h.methods = append(h.methods, method)
			out(LoginEvent{Event: "qr", Modules: []string{"0000", "0110", "0110", "0000"}, ExpiresIn: 30})
			if method == "phone" {
				out(LoginEvent{Event: "need_phone"})
				a, err := answer()
				if err != nil {
					return err
				}
				h.answered = append(h.answered, a)
			}
			out(LoginEvent{Event: "logged_in", Message: "Logged in."})
			return os.WriteFile(filepath.Join(dataDir, "session.json"), []byte("{}"), 0o600)
		},
		Logout: func(context.Context, string) error {
			h.logouts++
			return nil
		},
		WaitStep: time.Millisecond,
	}
	return h
}

func (h *cliHarness) run(args ...string) int {
	h.out.Reset()
	h.errOut.Reset()
	return h.cli.Run(context.Background(), args)
}

func (h *cliHarness) configure(t *testing.T) {
	t.Helper()
	if err := SaveAppCredentials(h.cli.DataDir, strings.NewReader(testCredentials)); err != nil {
		t.Fatal(err)
	}
}

func TestCLIUsage(t *testing.T) {
	h := newCLIHarness(t)
	for _, args := range [][]string{nil, {"bogus"}, {"autostart"}, {"autostart", "maybe"}, {"logs", "-n", "x"}, {"start", "extra"},
		{"login", "--method", "fax"}, {"login", "--method"}, {"uninstall", "--force"}, {"status", "--json", "--json"}} {
		if code := h.run(args...); code != 2 || !strings.Contains(h.errOut.String(), "Usage") {
			t.Errorf("%q: exit %d, %q", args, code, h.errOut.String())
		}
	}
	if code := h.run("version"); code != 0 || strings.TrimSpace(h.out.String()) != version {
		t.Errorf("version: %d %q", code, h.out.String())
	}
}

func TestCLIStartStopRestart(t *testing.T) {
	h := newCLIHarness(t)
	if code := h.run("start"); code != 1 || !strings.Contains(h.errOut.String(), "telegram-mcp setup") || len(h.spawned) != 0 {
		t.Fatalf("start before setup: %d %q", code, h.errOut.String())
	}
	h.configure(t)
	if code := h.run("stop"); code != 0 || !strings.Contains(h.out.String(), "not running") {
		t.Fatalf("stop when stopped: %d %q", code, h.out.String())
	}
	if code := h.run("start"); code != 0 || len(h.spawned) != 1 || strings.Join(h.spawned[0][1:], " ") != "bridge" {
		t.Fatalf("start: %d %v %q", code, h.spawned, h.errOut.String())
	}
	if code := h.run("start"); code != 0 || len(h.spawned) != 1 || !strings.Contains(h.out.String(), "already running") {
		t.Fatal("a second start must not launch a second bridge")
	}
	if code := h.run("restart"); code != 0 || h.stopped != 1 || len(h.spawned) != 2 {
		t.Fatalf("restart: %d stopped %d spawned %d", code, h.stopped, len(h.spawned))
	}
	if code := h.run("stop"); code != 0 || h.running {
		t.Fatal("stop failed")
	}

	// With autostart on, start goes through the service manager instead.
	h.run("autostart", "enable")
	h.running = false
	h.runner.calls = nil
	h.cli.Spawn = func(string, ...string) error { t.Fatal("spawned directly although a service is installed"); return nil }
	h.cli.Command = func(ctx context.Context, name string, args ...string) error {
		h.runner.run(ctx, name, args...)
		if len(args) > 0 && args[0] == "kickstart" {
			h.running = true
		}
		return nil
	}
	if code := h.run("start"); code != 0 || !strings.Contains(strings.Join(h.runner.calls[len(h.runner.calls)-1], " "), "kickstart") {
		t.Fatalf("start with autostart: %d %v", code, h.runner.calls)
	}

	h.running = false
	h.cli.Command = h.runner.run // the service never comes up
	h.cli.StartTimeout = 20 * time.Millisecond
	if code := h.run("start"); code != 1 || !strings.Contains(h.errOut.String(), "telegram-mcp logs") {
		t.Fatalf("a bridge that never answers must fail with a hint: %d %q", code, h.errOut.String())
	}
}

func TestCLIStatus(t *testing.T) {
	h := newCLIHarness(t)
	status := func() CLIStatus {
		t.Helper()
		if code := h.run("status", "--json"); code != 0 {
			t.Fatal(h.errOut.String())
		}
		var s CLIStatus
		if err := json.Unmarshal(h.out.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := status(); s.Running || s.Configured || s.LoggedIn || s.Autostart || s.APIPort != 8081 || s.State != "stopped" || s.DataDir != h.cli.DataDir || s.Version != version {
		t.Fatalf("fresh status: %+v", s)
	}
	h.configure(t)
	os.WriteFile(filepath.Join(h.cli.DataDir, "session.json"), []byte("{}"), 0o600)
	if s := status(); !s.Configured || !s.LoggedIn {
		t.Fatalf("configured, logged in: %+v", s)
	}
	h.running = true
	h.run("autostart", "enable")
	if s := status(); !s.Running || s.State != "online" || !s.Connected || !s.Autostart {
		t.Fatalf("running status: %+v", s)
	}
	os.Remove(filepath.Join(h.cli.DataDir, "session.json"))
	if s := status(); s.LoggedIn || s.State != "not_logged_in" {
		t.Fatalf("running without a session: %+v", s)
	}
	h.run("status")
	if !strings.Contains(h.out.String(), "not logged in") || strings.Contains(h.out.String(), "{") {
		t.Fatalf("text status: %q", h.out.String())
	}

	custom := newCLIHarness(t)
	EnsurePrivateDir(custom.cli.DataDir)
	os.WriteFile(filepath.Join(custom.cli.DataDir, "config.json"), []byte(strings.TrimSuffix(testCredentials, "}")+`,"api_port":18081}`), 0o600)
	custom.run("status", "--json")
	var s CLIStatus
	json.Unmarshal(custom.out.Bytes(), &s)
	if s.APIPort != 18081 {
		t.Fatalf("custom port: %+v", s)
	}
}

func TestCLILogs(t *testing.T) {
	h := newCLIHarness(t)
	if code := h.run("logs"); code != 0 || !strings.Contains(h.out.String(), "No log") {
		t.Fatalf("no log: %d %q", code, h.out.String())
	}
	EnsurePrivateDir(h.cli.DataDir)
	var lines []string
	for i := range 150 {
		lines = append(lines, "line "+strconv.Itoa(i))
	}
	os.WriteFile(filepath.Join(h.cli.DataDir, "bridge.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	h.run("logs", "-n", "3")
	if got := strings.Split(strings.TrimSpace(h.out.String()), "\n"); len(got) != 3 || got[2] != lines[149] {
		t.Fatalf("tail: %q", got)
	}
	h.run("logs")
	if got := strings.Split(strings.TrimSpace(h.out.String()), "\n"); len(got) != 100 {
		t.Fatalf("default tail: %d lines", len(got))
	}
}

func TestCLIAutostart(t *testing.T) {
	h := newCLIHarness(t)
	h.configure(t)
	if code := h.run("autostart", "enable"); code != 0 {
		t.Fatal(h.errOut.String())
	}
	if _, err := os.Stat(servicePath(h.cli.Service)); err != nil {
		t.Fatal("LaunchAgent not written")
	}
	if code := h.run("autostart", "disable"); code != 0 {
		t.Fatal(h.errOut.String())
	}
	if _, err := os.Stat(servicePath(h.cli.Service)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("LaunchAgent not removed")
	}
}

func TestCLIPairPi(t *testing.T) {
	h := newCLIHarness(t)
	pub := newPublicKey(t)
	h.cli.Stdin = strings.NewReader(base64.StdEncoding.EncodeToString(pub) + "\n")
	if code := h.run("pair-pi"); code != 0 {
		t.Fatal(h.errOut.String())
	}
	var out struct {
		ApproverID string `json:"approver_id"`
	}
	if json.Unmarshal(h.out.Bytes(), &out); out.ApproverID != approverID(pub) {
		t.Fatalf("output: %q", h.out.String())
	}
	if _, err := LoadApprover(h.cli.DataDir); err != nil {
		t.Fatal(err)
	}
	h.cli.Stdin = strings.NewReader("not a key")
	if code := h.run("pair-pi"); code != 1 {
		t.Fatal("bad key accepted")
	}
}

func TestCLISetApp(t *testing.T) {
	h := newCLIHarness(t)
	h.cli.Stdin = strings.NewReader(testCredentials + "\n")
	if code := h.run("set-app"); code != 0 {
		t.Fatal(h.errOut.String())
	}
	if cfg, err := LoadAppConfig(h.cli.DataDir); err != nil || cfg.APIID != 12345 {
		t.Fatalf("config: %+v %v", cfg, err)
	}
	h.cli.Stdin = strings.NewReader(`{"api_id":12345,"api_hash":"short"}`)
	if code := h.run("set-app"); code != 1 || strings.Contains(h.errOut.String(), "short") {
		t.Fatalf("invalid credentials: %d %q", code, h.errOut.String())
	}
}

func TestCLILogin(t *testing.T) {
	h := newCLIHarness(t)
	h.configure(t)
	h.cli.Stdin = strings.NewReader(`{"phone":"+15550000001"}` + "\n")
	if code := h.run("login", "--json", "--method", "phone"); code != 0 {
		t.Fatal(h.errOut.String())
	}
	var events []LoginEvent
	for _, line := range strings.Split(strings.TrimSpace(h.out.String()), "\n") {
		var e LoginEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("stdout must be JSON lines: %q", line)
		}
		events = append(events, e)
	}
	if len(events) != 3 || events[0].Event != "qr" || events[2].Event != "logged_in" || h.methods[0] != "phone" || h.answered[0].Phone != "+15550000001" {
		t.Fatalf("events: %+v, methods %v, answers %+v", events, h.methods, h.answered)
	}

	h.cli.Stdin = strings.NewReader(`{"phone":"+15550000001","admin":true}` + "\n")
	if code := h.run("login", "--json", "--method", "phone"); code != 1 {
		t.Fatal("an answer with unknown fields was accepted")
	}

	h.run("login")
	if h.methods[len(h.methods)-1] != "qr" || !strings.Contains(h.out.String(), "\x1b[30;47m") || !strings.Contains(h.out.String(), "Settings › Devices") {
		t.Fatalf("terminal login must draw the QR and explain where to scan it: %q", h.out.String())
	}

	h.running = true
	if code := h.run("login", "--json"); code != 1 || !strings.Contains(h.errOut.String(), "telegram-mcp stop") {
		t.Fatalf("login while the bridge runs must be refused: %d %q", code, h.errOut.String())
	}
	unconfigured := newCLIHarness(t)
	if code := unconfigured.run("login", "--json"); code != 1 || !strings.Contains(unconfigured.errOut.String(), "set-app") {
		t.Fatalf("login before the app credentials: %d %q", code, unconfigured.errOut.String())
	}
}

func TestCLISetup(t *testing.T) {
	h := newCLIHarness(t)
	h.console.inputs = []string{"12345", "0123456789abcdef0123456789abcdef", "q"}
	h.console.answers = []bool{true, true} // log in now, autostart
	if code := h.run("setup"); code != 0 {
		t.Fatalf("setup: %q", h.errOut.String())
	}
	if cfg, err := LoadAppConfig(h.cli.DataDir); err != nil || cfg.APIID != 12345 {
		t.Fatalf("credentials not saved: %v", err)
	}
	if !hasSession(h.cli.DataDir) || !AutostartEnabled(context.Background(), h.cli.Service, h.runner.run) || !h.running {
		t.Fatal("setup did not log in, enable autostart and start")
	}
	for _, want := range []string{"my.telegram.org", "API development tools", "pi install npm:pi-telegram"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("setup output lacks %q", want)
		}
	}
	token, _ := LoadToken(h.cli.DataDir)

	// Rerunning asks for nothing already done and keeps the token.
	h.console.inputs, h.console.answers, h.console.prompts = nil, []bool{true, true, true}, nil
	h.cli.Login = func(context.Context, string, string, func(LoginEvent), func() (LoginAnswer, error)) error {
		t.Fatal("setup logged in again on a computer already logged in")
		return nil
	}
	if code := h.run("setup"); code != 0 {
		t.Fatal(h.errOut.String())
	}
	if again, _ := LoadToken(h.cli.DataDir); !bytes.Equal(token, again) || len(h.console.prompts) != 0 {
		t.Fatalf("rerun: token kept %v, prompts %v", bytes.Equal(token, again), h.console.prompts)
	}

	h2 := newCLIHarness(t)
	h2.console.interactive = false
	if code := h2.run("setup"); code != 1 {
		t.Fatal("setup without a terminal must refuse")
	}
	h3 := newCLIHarness(t)
	h3.console.inputs = []string{"12345", "not a hash"}
	if code := h3.run("setup"); code != 1 || !strings.Contains(h3.errOut.String(), "api_hash") {
		t.Fatalf("invalid credentials: %d %q", code, h3.errOut.String())
	}
	h4 := newCLIHarness(t)
	h4.console.inputs = []string{"12345", "0123456789abcdef0123456789abcdef"}
	h4.console.answers = []bool{false} // not now
	if code := h4.run("setup"); code != 0 || hasSession(h4.cli.DataDir) || h4.running {
		t.Fatal("declined login was performed or the bridge started")
	}
}

func TestCLIUninstall(t *testing.T) {
	h := newCLIHarness(t)
	h.configure(t)
	h.run("autostart", "enable")
	os.WriteFile(filepath.Join(h.cli.DataDir, "session.json"), []byte("session"), 0o600)
	h.running = true
	if code := h.run("uninstall"); code != 0 {
		t.Fatal(h.errOut.String())
	}
	if h.running || AutostartEnabled(context.Background(), h.cli.Service, h.runner.run) || h.logouts != 0 {
		t.Fatal("uninstall left the bridge running, autostart enabled, or logged out")
	}
	if _, err := os.Stat(filepath.Join(h.cli.DataDir, "session.json")); err != nil {
		t.Fatal("uninstall without --purge deleted data")
	}
	if !strings.Contains(h.out.String(), "Settings › Devices") {
		t.Fatalf("uninstall must explain how to end the session on Telegram: %q", h.out.String())
	}
	h.console.answers = []bool{false}
	h.run("uninstall", "--purge")
	if _, err := os.Stat(h.cli.DataDir); err != nil {
		t.Fatal("purge without confirmation deleted data")
	}
	h.console.interactive = false
	if code := h.run("uninstall", "--purge"); code != 1 {
		t.Fatal("purge without a terminal or --yes must refuse")
	}
	if code := h.run("uninstall", "--logout", "--yes"); code != 0 || h.logouts != 1 {
		t.Fatalf("logout: %d, logouts %d", code, h.logouts)
	}
	if _, err := os.Stat(h.cli.DataDir); err != nil {
		t.Fatal("logout deleted the data directory")
	}
	if code := h.run("uninstall", "--purge", "--yes"); code != 0 || h.logouts != 1 {
		t.Fatalf("purge: %d %q, logouts %d", code, h.errOut.String(), h.logouts)
	}
	if _, err := os.Stat(h.cli.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("confirmed purge kept the data")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestBridgeDaemon(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	EnsurePrivateDir(dataDir)
	port := freePort(t)
	os.WriteFile(filepath.Join(dataDir, "config.json"), []byte(strings.TrimSuffix(testCredentials, "}")+`,"api_port":`+strconv.Itoa(port)+`}`), 0o600)
	var logs syncBuffer
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- runBridge(context.Background(), dataDir, &logs, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("bridge exited: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("bridge did not start")
	}
	token, err := LoadToken(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	address := "127.0.0.1:" + strconv.Itoa(port)
	client := NewBridgeClient(address, token)
	waitFor(t, func() bool {
		status, err := client.Status(context.Background())
		return err == nil && status.State == "not_logged_in"
	})
	if _, err := ListenLoopback(address); err == nil {
		t.Fatal("a second bridge could start alongside the first")
	}
	if err := client.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("bridge exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("bridge did not stop")
	}
	assertPrivate(t, filepath.Join(dataDir, "bridge.log"), false)
	if !strings.Contains(logs.String(), "bridge started") {
		t.Fatalf("logs: %q", logs.String())
	}
	if _, err := client.Status(context.Background()); !errors.Is(err, ErrBridgeUnreachable) {
		t.Fatalf("after stop: %v", err)
	}
	unconfigured := filepath.Join(t.TempDir(), "data")
	if err := runBridge(context.Background(), unconfigured, &logs, nil); err == nil || !strings.Contains(err.Error(), "setup") {
		t.Fatalf("a bridge without app credentials must refuse to start: %v", err)
	}
}
