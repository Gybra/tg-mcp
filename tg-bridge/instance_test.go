package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseInstance(t *testing.T) {
	for _, name := range []string{"work", "a", "acme-2", "a-b-c", strings.Repeat("x", 32)} {
		if i, err := ParseInstance(name); err != nil || i.Name != name {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "default", "Work", "-a", "a-", "a_b", "a.b", "a--b", "../x", "a/b", strings.Repeat("x", 33), "работа"} {
		if _, err := ParseInstance(name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestInstanceNamesAndArgs(t *testing.T) {
	base := filepath.Join("data", appName)
	if (Instance{}).DataDir(base) != base || strings.Join((Instance{}).Args("bridge"), " ") != "bridge" {
		t.Fatal("the default instance must keep today's directory and arguments")
	}
	work := Instance{Name: "work"}
	if work.DataDir(base) != base+"-work" || strings.Join(work.Args("bridge"), " ") != "--instance work bridge" || work.Command("stop") != "tg-mcp --instance work stop" {
		t.Fatalf("instance names: %s %v %s", work.DataDir(base), work.Args("bridge"), work.Command("stop"))
	}
}

func saveInstance(t *testing.T, dir string, named bool) AppConfig {
	t.Helper()
	if err := SaveAppCredentials(dir, strings.NewReader(testCredentials), named); err != nil {
		t.Fatal(err)
	}
	app, err := LoadAppConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestInstancePortAllocation(t *testing.T) {
	base := filepath.Join(t.TempDir(), appName)
	if app := saveInstance(t, base, false); app.APIPort != 0 || app.Address() != "127.0.0.1:8081" {
		t.Fatalf("the default instance must keep the default port: %+v", app)
	}
	one := saveInstance(t, Instance{Name: "one"}.DataDir(base), true)
	if one.APIPort < firstInstPort || one.APIPort > lastInstPort {
		t.Fatalf("port of a named instance: %d", one.APIPort)
	}
	if again := saveInstance(t, Instance{Name: "one"}.DataDir(base), true); again.APIPort != one.APIPort {
		t.Fatalf("saving the credentials again moved the port: %d then %d", one.APIPort, again.APIPort)
	}

	// A port something else listens on is skipped, as is the port of another instance.
	busy := one.APIPort + 1
	l, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(busy))
	for err != nil {
		busy++
		l, err = net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(busy))
	}
	defer l.Close()
	two := saveInstance(t, Instance{Name: "two"}.DataDir(base), true)
	if two.APIPort == one.APIPort || two.APIPort == busy || two.APIPort < firstInstPort || two.APIPort > lastInstPort {
		t.Fatalf("allocated a taken port %d (one %d, busy %d)", two.APIPort, one.APIPort, busy)
	}
}

func TestInstancesAllocatingTogetherGetDistinctPorts(t *testing.T) {
	base := filepath.Join(t.TempDir(), appName)
	const n = 8
	ports := make(chan int, n)
	errs := make(chan error, n)
	for i := range n {
		go func() {
			dir := Instance{Name: "acct" + strconv.Itoa(i)}.DataDir(base)
			err := SaveAppCredentials(dir, strings.NewReader(testCredentials), true)
			app, _ := LoadAppConfig(dir)
			ports <- app.APIPort
			errs <- err
		}()
	}
	seen := map[int]bool{}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		port := <-ports
		if seen[port] {
			t.Fatalf("two instances got port %d", port)
		}
		seen[port] = true
	}
}

func TestInstanceServices(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		cfg := serviceConfig(t, platform)
		if platform == "windows" {
			cfg.BinaryPath = `C:\Tools\tg-mcp.exe`
		}
		cfg.Instance = Instance{Name: "work"}
		definition, err := GenerateService(cfg)
		if err != nil {
			t.Fatal(err)
		}
		text := string(definition)
		var want []string
		switch platform {
		case "darwin":
			want = []string{"<string>io.github.gybra.tg-mcp.work</string>", "<string>--instance</string>\n\t\t<string>work</string>\n\t\t<string>bridge</string>\n\t</array>",
				`Remove with: tg-mcp autostart disable, for instance "work"`}
			if err := xml.Unmarshal(definition, new(struct{})); err != nil {
				t.Fatalf("plist is not valid XML: %v", err)
			}
		case "linux":
			want = []string{" --instance work bridge\n", "Remove with: tg-mcp --instance work autostart disable"}
		case "windows":
			want = []string{"<Arguments>--instance work bridge</Arguments>", "Remove with: tg-mcp --instance work autostart disable"}
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s definition lacks %q:\n%s", platform, w, text)
			}
		}
		runner := &commandLog{}
		if err := EnableAutostart(context.Background(), cfg, runner.run); err != nil {
			t.Fatal(err)
		}
		if err := StartService(context.Background(), cfg, runner.run); err != nil {
			t.Fatal(err)
		}
		calls := ""
		for _, c := range runner.calls {
			calls += strings.Join(c, " ") + "\n"
		}
		names := map[string]string{"darwin": "gui/501/io.github.gybra.tg-mcp.work", "linux": "tg-mcp-work.service", "windows": "/TN tg-mcp-work "}
		if !strings.Contains(calls, names[platform]) || strings.Contains(calls, "tg-mcp.service") || strings.Contains(calls, "/TN tg-mcp ") {
			t.Errorf("%s service commands do not name the instance:\n%s", platform, calls)
		}
		if platform == "darwin" {
			path := filepath.Join(cfg.Home, "Library", "LaunchAgents", "io.github.gybra.tg-mcp.work.plist")
			if lint, err := exec.LookPath("plutil"); err == nil {
				if out, err := exec.Command(lint, "-lint", path).CombinedOutput(); err != nil {
					t.Fatalf("plutil rejects the LaunchAgent: %s", out)
				}
			}
			defaultCfg := cfg
			defaultCfg.Instance = Instance{}
			if AutostartEnabled(context.Background(), defaultCfg, runner.run) {
				t.Fatal("the instance's service was taken for the default one")
			}
		}
	}
}

func TestCLIInstance(t *testing.T) {
	h := newCLIHarness(t)
	if code := h.run("--instance"); code != 2 {
		t.Fatalf("--instance without a name: %d", code)
	}
	if code := h.run("--instance", "Bad Name", "status"); code != 1 || !strings.Contains(h.errOut.String(), "instance name") {
		t.Fatalf("invalid name: %d %q", code, h.errOut.String())
	}
	h.cli.Stdin = strings.NewReader(testCredentials)
	if code := h.run("--instance", "work", "set-app"); code != 0 {
		t.Fatalf("set-app: %d %q", code, h.errOut.String())
	}
	var s CLIStatus
	if code := h.run("--instance", "work", "status", "--json"); code != 0 || json.Unmarshal(h.out.Bytes(), &s) != nil {
		t.Fatalf("status: %d %q", code, h.out.String())
	}
	if s.APIPort < firstInstPort || s.APIPort > lastInstPort || !strings.HasSuffix(s.DataDir, "data-work") || !s.Configured {
		t.Fatalf("instance status: %+v", s)
	}
	if code := h.run("--instance", "work", "start"); code != 0 {
		t.Fatalf("start: %d %q", code, h.errOut.String())
	}
	if got := strings.Join(h.spawned[0][1:], " "); got != "--instance work bridge" {
		t.Fatalf("spawned %q", got)
	}
	if code := h.run("status", "--json"); code != 0 || json.Unmarshal(h.out.Bytes(), &s) != nil || s.Configured || !strings.HasSuffix(s.DataDir, "data") {
		t.Fatalf("--instance leaked into the next run: %q", h.out.String())
	}
}

// Two instances run side by side, and the CLI's own status and stop reach the selected one.
func TestInstanceBridgesRunSideBySide(t *testing.T) {
	base := filepath.Join(t.TempDir(), appName)
	type running struct {
		dir  string
		done chan error
	}
	var bridges []running
	for _, name := range []string{"one", "two"} {
		dir := Instance{Name: name}.DataDir(base)
		saveInstance(t, dir, true)
		ready, done := make(chan struct{}), make(chan error, 1)
		go func() { done <- runBridge(context.Background(), dir, io.Discard, func() { close(ready) }) }()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("%s exited: %v", name, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not start", name)
		}
		bridges = append(bridges, running{dir, done})
	}
	if c := newCLI(); c.Status != nil || c.Shutdown != nil {
		t.Fatal("newCLI's status and shutdown must follow --instance, not capture the default instance")
	}
	var out, errOut bytes.Buffer
	cli := &CLI{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut, DataDir: base, Command: (&commandLog{}).run,
		Service: ServiceConfig{Platform: "linux", Home: t.TempDir(), ConfigHome: t.TempDir()}, WaitStep: 10 * time.Millisecond}
	status := func(name string) CLIStatus {
		t.Helper()
		out.Reset()
		var s CLIStatus
		if code := cli.Run(context.Background(), []string{"--instance", name, "status", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &s) != nil {
			t.Fatalf("status: %d %q %q", code, out.String(), errOut.String())
		}
		return s
	}
	waitFor(t, func() bool { return status("one").State == "not_logged_in" })
	if s := status("one"); !s.Running || s.DataDir != bridges[0].dir {
		t.Fatalf("status of instance one: %+v", s)
	}
	if code := cli.Run(context.Background(), []string{"--instance", "one", "stop"}); code != 0 {
		t.Fatalf("stop: %q", errOut.String())
	}
	select {
	case err := <-bridges[0].done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("instance one did not stop")
	}
	if !status("two").Running {
		t.Fatal("stopping one stopped two")
	}
	cli.Run(context.Background(), []string{"--instance", "two", "stop"})
	<-bridges[1].done
}

// The default account's custom port and pattern characters in the parent directory must not hide used ports.
func TestInstancePortsSeeDefaultAndPatternCharacters(t *testing.T) {
	base := filepath.Join(t.TempDir(), "data[1]*?", appName)
	if err := EnsurePrivateDir(base); err != nil {
		t.Fatal(err)
	}
	custom := strings.TrimSuffix(testCredentials, "}") + `,"api_port":` + strconv.Itoa(firstInstPort) + `}`
	if err := writePrivateFile(filepath.Join(base, configFile), []byte(custom), true); err != nil {
		t.Fatal(err)
	}
	one := saveInstance(t, Instance{Name: "one"}.DataDir(base), true)
	two := saveInstance(t, Instance{Name: "two"}.DataDir(base), true)
	if one.APIPort == firstInstPort || two.APIPort == firstInstPort || one.APIPort == two.APIPort {
		t.Fatalf("ports reused: default %d, one %d, two %d", firstInstPort, one.APIPort, two.APIPort)
	}
}

func TestCLIHintsNameTheInstance(t *testing.T) {
	h := newCLIHarness(t)
	h.run("--instance", "work", "status")
	if out := h.out.String(); !strings.Contains(out, "tg-mcp --instance work start") || !strings.Contains(out, "tg-mcp --instance work setup") {
		t.Fatalf("status hints: %q", out)
	}
	if code := h.run("--instance", "work", "start"); code != 1 || !strings.Contains(h.errOut.String(), "run tg-mcp --instance work setup") {
		t.Fatalf("start before setup: %d %q", code, h.errOut.String())
	}
	if code := h.run("--instance", "work", "uninstall", "--yes"); code != 0 || !strings.Contains(h.out.String(), "tg-mcp --instance work uninstall --purge") {
		t.Fatalf("uninstall must point to this instance's purge, not the default one's: %d %q", code, h.out.String())
	}
	h.run("uninstall", "--yes")
	if !strings.Contains(h.out.String(), "(delete it with tg-mcp uninstall --purge)") {
		t.Fatalf("default hint changed: %q", h.out.String())
	}
}
