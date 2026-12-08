package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const usageText = `Usage: tg-mcp [--instance NAME] <command>

--instance NAME selects another Telegram account, with its own data, port and
autostart; without it tg-mcp uses the default account.

Set up and run:
  setup               Store your Telegram API credentials, log in and choose autostart (interactive)
  start | stop | restart
  status [--json]     Show whether the bridge runs and Telegram is logged in
  logs [-n LINES]     Show the end of the bridge log (no message contents are logged)
  autostart enable|disable
                      Start the bridge when you log in, or stop doing so
  uninstall [--purge] [--logout] [--yes]
                      Stop the bridge and remove autostart; --logout also ends this
                      computer's Telegram session, --purge deletes all local data;
                      --yes skips the confirmations (the caller already asked)

Used by MCP clients and the Pi extension:
  mcp                 Serve the Telegram tools over stdin/stdout
  set-app             Store the api_id and api_hash read as JSON from stdin
  login [--json] [--method qr|phone]
                      Log this computer in to Telegram
  logout              End this computer's Telegram session and delete it locally
  pair-pi             Trust the public key read from stdin to approve outgoing messages
  bridge              Run the bridge in the foreground
  version
`

const appGuide = `To connect to Telegram, this computer needs your own API credentials. They are free:

  1. Open https://my.telegram.org in a browser and log in with your phone number.
     Telegram sends the login code to your Telegram app, not by SMS.
  2. Click "API development tools".
  3. Fill in the form: App title "tg-mcp", Short name "tgmcp",
     Platform "Desktop". URL and description can stay empty. Click "Create application".
  4. The page shows "App api_id" (a number) and "App api_hash" (32 letters and digits).

Keep them private: they stay in a private file on this computer.
`

// CLI holds everything a command touches, so tests can replace the OS-facing parts.
type CLI struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Console        TrustedConsole
	Command        CommandRunner
	Executable     string
	Service        ServiceConfig
	DataDir        string
	Instance       Instance
	Spawn          func(binary string, args ...string) error
	Status         func(ctx context.Context) (APIStatus, error) // nil: ask the bridge
	Shutdown       func(ctx context.Context) error              // nil: ask the bridge
	Login          func(ctx context.Context, dataDir, method string, out func(LoginEvent), answer func() (LoginAnswer, error)) error
	Logout         func(ctx context.Context, dataDir string) error
	StartTimeout   time.Duration
	WaitStep       time.Duration

	question string // what the last terminal login event asked for
}

// CLIStatus is printed by `status --json` for the Pi extension.
type CLIStatus struct {
	Version    string `json:"version"`
	Running    bool   `json:"running"`
	State      string `json:"state"`
	Connected  bool   `json:"connected"`
	Configured bool   `json:"configured"`
	LoggedIn   bool   `json:"logged_in"`
	ApproverID string `json:"approver_id"`
	Autostart  bool   `json:"autostart"`
	APIPort    int    `json:"api_port"`
	DataDir    string `json:"data_dir"`
	LogFile    string `json:"log_file"`
}

var errUsage = errors.New("usage")

func newCLI() *CLI {
	executable, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	home, _ := os.UserHomeDir()
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(configHome) {
		configHome = filepath.Join(home, ".config")
	}
	dataDir, _ := defaultDataDir()
	c := &CLI{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Console: newTerminalConsole(),
		Command: runCommand, Executable: executable, DataDir: dataDir, Spawn: spawnDetached,
		Service: ServiceConfig{Platform: runtime.GOOS, BinaryPath: executable, Home: home, ConfigHome: configHome, UID: strconv.Itoa(os.Getuid()), TempDir: os.TempDir()},
	}
	c.Login = func(ctx context.Context, dataDir, method string, out func(LoginEvent), answer func() (LoginAnswer, error)) error {
		return withLogger(dataDir, func(logger *slog.Logger) error { return loginAccount(ctx, dataDir, method, out, answer, logger) })
	}
	c.Logout = func(ctx context.Context, dataDir string) error {
		return withLogger(dataDir, func(logger *slog.Logger) error { return logoutAccount(ctx, dataDir, logger) })
	}
	return c
}

// apiStatus and shutdown talk to the selected instance's bridge, unless a test replaced them.
func (c *CLI) apiStatus(ctx context.Context) (APIStatus, error) {
	if c.Status != nil {
		return c.Status(ctx)
	}
	client, err := c.client()
	if err != nil {
		return APIStatus{}, err
	}
	return client.Status(ctx)
}

func (c *CLI) shutdown(ctx context.Context) error {
	if c.Shutdown != nil {
		return c.Shutdown(ctx)
	}
	client, err := c.client()
	if err != nil {
		return err
	}
	return client.Shutdown(ctx)
}

// notSetUp names the setup command of the selected instance.
func (c *CLI) notSetUp() error {
	return fmt.Errorf("%w: run %s (in Pi, /telegram-setup)", errNotSetUp, c.Instance.Command("setup"))
}

// withLogger runs f with the bridge's private log, so a login run by hand logs where the bridge does.
func withLogger(dataDir string, f func(*slog.Logger) error) error {
	logFile, err := openLogFile(dataDir)
	if err != nil {
		return err
	}
	defer logFile.Close()
	return f(slog.New(slog.NewTextHandler(logFile, nil)))
}

// address is the configured API address, or the default one before setup.
func (c *CLI) address() string {
	app, _ := LoadAppConfig(c.DataDir)
	return app.Address()
}

func (c *CLI) client() (*BridgeClient, error) {
	token, err := LoadToken(c.DataDir)
	if err != nil {
		return nil, ErrBridgeUnreachable // never set up, so nothing can be running
	}
	return NewBridgeClient(c.address(), token), nil
}

// Run executes one command and returns the process exit code.
func (c *CLI) Run(ctx context.Context, args []string) int {
	if c.DataDir == "" {
		fmt.Fprintln(c.Stderr, "Error: cannot determine the data directory (is HOME or LOCALAPPDATA set?)")
		return 1
	}
	instance := *c // --instance applies to this run only
	err := instance.selectInstance(&args)
	if err == nil {
		err = instance.dispatch(ctx, args)
	}
	switch {
	case errors.Is(err, errUsage):
		fmt.Fprint(c.Stderr, usageText)
		return 2
	case err != nil:
		fmt.Fprintln(c.Stderr, "Error:", err)
		return 1
	}
	return 0
}

// flags parses boolean flags and "--name value" options; anything else is a usage error.
func flags(args []string, allowed ...string) (map[string]string, error) {
	set := map[string]string{}
	for i := 0; i < len(args); i++ {
		name := args[i]
		valued := false
		for _, a := range allowed {
			if a == name+"=" {
				valued = true
			} else if a != name {
				continue
			}
			if _, dup := set[name]; dup {
				return nil, errUsage
			}
			set[name] = ""
			if valued {
				if i+1 >= len(args) {
					return nil, errUsage
				}
				i++
				set[name] = args[i]
			}
			break
		}
		if _, ok := set[name]; !ok {
			return nil, errUsage
		}
	}
	return set, nil
}

// selectInstance consumes a leading --instance NAME and points the CLI at that instance.
func (c *CLI) selectInstance(args *[]string) error {
	if len(*args) == 0 || (*args)[0] != "--instance" {
		return nil
	}
	if len(*args) < 2 {
		return errUsage
	}
	instance, err := ParseInstance((*args)[1])
	if err != nil {
		return err
	}
	c.Instance, c.Service.Instance = instance, instance
	c.DataDir = instance.DataDir(c.DataDir)
	*args = (*args)[2:]
	return nil
}

func (c *CLI) dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	command, rest := args[0], args[1:]
	noArgs := func(run func() error) error {
		if len(rest) != 0 {
			return errUsage
		}
		return run()
	}
	switch command {
	case "version":
		return noArgs(func() error { fmt.Fprintln(c.Stdout, version); return nil })
	case "mcp":
		return noArgs(func() error { return c.mcp(ctx) })
	case "bridge":
		return noArgs(func() error { return runBridge(ctx, c.DataDir, c.Stderr, nil) })
	case "setup":
		return noArgs(func() error { return c.setup(ctx) })
	case "pair-pi":
		return noArgs(c.pairPi)
	case "set-app":
		return noArgs(func() error { return SaveAppCredentials(c.DataDir, c.Stdin, c.Instance.Name != "") })
	case "logout":
		return noArgs(func() error { return c.logout(ctx, false) })
	case "start":
		return noArgs(func() error { return c.start(ctx) })
	case "stop":
		return noArgs(func() error { return c.stop(ctx) })
	case "restart":
		return noArgs(func() error {
			if err := c.stop(ctx); err != nil {
				return err
			}
			return c.start(ctx)
		})
	case "status":
		set, err := flags(rest, "--json")
		if err != nil {
			return err
		}
		_, asJSON := set["--json"]
		return c.printStatus(ctx, asJSON)
	case "login":
		set, err := flags(rest, "--json", "--method=")
		if err != nil {
			return err
		}
		method, given := set["--method"]
		if !given {
			method = "qr"
		}
		if method != "qr" && method != "phone" {
			return errUsage
		}
		_, asJSON := set["--json"]
		return c.login(ctx, method, asJSON)
	case "logs":
		lines := 100
		if len(rest) == 2 && rest[0] == "-n" {
			n, err := strconv.Atoi(rest[1])
			if err != nil || n < 1 {
				return errUsage
			}
			lines = n
		} else if len(rest) != 0 {
			return errUsage
		}
		return c.logs(lines)
	case "autostart":
		if len(rest) != 1 || (rest[0] != "enable" && rest[0] != "disable") {
			return errUsage
		}
		return c.autostart(ctx, rest[0] == "enable")
	case "uninstall":
		set, err := flags(rest, "--purge", "--logout", "--yes")
		if err != nil {
			return err
		}
		_, purge := set["--purge"]
		_, logout := set["--logout"]
		_, yes := set["--yes"]
		return c.uninstall(ctx, purge, logout, yes)
	}
	return errUsage
}

func (c *CLI) mcp(ctx context.Context) error {
	token, err := LoadToken(c.DataDir)
	if err != nil {
		return c.notSetUp()
	}
	// The model is told to copy files to send into the outbox, so it must exist.
	if err := EnsurePrivateDir(filepath.Join(c.DataDir, outboxName)); err != nil {
		return err
	}
	return RunMCP(ctx, NewBridgeClient(c.address(), token), c.DataDir)
}

func (c *CLI) running(ctx context.Context) (APIStatus, bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := c.apiStatus(ctx)
	return status, err == nil
}

func (c *CLI) start(ctx context.Context) error {
	if _, ok := c.running(ctx); ok {
		fmt.Fprintln(c.Stdout, "The bridge is already running.")
		return nil
	}
	if _, err := LoadAppConfig(c.DataDir); err != nil {
		return c.notSetUp()
	}
	if _, err := LoadOrCreateToken(c.DataDir, rand.Reader); err != nil {
		return err
	}
	var err error
	if AutostartEnabled(ctx, c.Service, c.Command) {
		err = StartService(ctx, c.Service, c.Command)
	} else {
		err = c.Spawn(c.Executable, c.Instance.Args("bridge")...)
	}
	if err != nil {
		return err
	}
	if !c.waitFor(ctx, true) {
		return errors.New("the bridge did not start; see " + c.Instance.Command("logs"))
	}
	fmt.Fprintln(c.Stdout, "The bridge is running.")
	return nil
}

func (c *CLI) stop(ctx context.Context) error {
	if _, ok := c.running(ctx); !ok {
		fmt.Fprintln(c.Stdout, "The bridge is not running.")
		return nil
	}
	if err := c.shutdown(ctx); err != nil {
		return err
	}
	if !c.waitFor(ctx, false) {
		return errors.New("the bridge did not stop; see " + c.Instance.Command("logs"))
	}
	fmt.Fprintln(c.Stdout, "The bridge stopped.")
	return nil
}

// waitFor polls until the bridge is (or is no longer) reachable.
func (c *CLI) waitFor(ctx context.Context, up bool) bool {
	timeout, step := c.StartTimeout, c.WaitStep
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	if step == 0 {
		step = 200 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if _, ok := c.running(ctx); ok == up {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(step)
	}
}

func (c *CLI) status(ctx context.Context) CLIStatus {
	app, err := LoadAppConfig(c.DataDir)
	port := defaultAPIPort
	if app.APIPort != 0 {
		port = app.APIPort
	}
	s := CLIStatus{
		Version: version, DataDir: c.DataDir, LogFile: filepath.Join(c.DataDir, logFileName), APIPort: port,
		Configured: err == nil, Autostart: AutostartEnabled(ctx, c.Service, c.Command), State: "stopped",
	}
	if api, ok := c.running(ctx); ok {
		s.Running, s.State, s.Connected, s.ApproverID = true, api.State, api.Connected, api.ApproverID
		s.LoggedIn = hasSession(c.DataDir) && api.State != "not_logged_in" && api.State != "action_required"
	} else {
		s.LoggedIn = hasSession(c.DataDir)
	}
	return s
}

func (c *CLI) printStatus(ctx context.Context, asJSON bool) error {
	s := c.status(ctx)
	if asJSON {
		return json.NewEncoder(c.Stdout).Encode(s)
	}
	bridge := "not running (start it with " + c.Instance.Command("start") + ")"
	if s.Running {
		bridge = "running, " + strings.ReplaceAll(s.State, "_", " ")
	}
	account := "not logged in (run " + c.Instance.Command("setup") + ")"
	switch {
	case !s.Configured:
		account = "not set up (run " + c.Instance.Command("setup") + ")"
	case s.LoggedIn:
		account = "logged in"
	}
	autostart := "off"
	if s.Autostart {
		autostart = "on"
	}
	fmt.Fprintf(c.Stdout, "tg-mcp %s\nBridge:    %s\nTelegram:  %s\nAutostart: %s\nAPI:       127.0.0.1:%d\nData:      %s\nLog:       %s\n",
		s.Version, bridge, account, autostart, s.APIPort, s.DataDir, s.LogFile)
	return nil
}

func (c *CLI) logs(lines int) error {
	data, err := readPrivateFile(filepath.Join(c.DataDir, logFileName), maxLogBytes*2)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(c.Stdout, "No log yet.")
		return nil
	}
	if err != nil {
		return err
	}
	all := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	fmt.Fprintln(c.Stdout, strings.Join(all[max(0, len(all)-lines):], "\n"))
	return nil
}

func (c *CLI) autostart(ctx context.Context, enable bool) error {
	// Either way the service manager takes over, so stop a bridge started by hand first.
	if _, ok := c.running(ctx); ok {
		if err := c.stop(ctx); err != nil {
			return err
		}
	}
	if !enable {
		if err := DisableAutostart(ctx, c.Service, c.Command); err != nil {
			return err
		}
		fmt.Fprintln(c.Stdout, "Autostart is off and the bridge is stopped. Run "+c.Instance.Command("start")+" to run it until you log out.")
		return nil
	}
	if _, err := LoadOrCreateToken(c.DataDir, rand.Reader); err != nil {
		return err
	}
	if err := EnableAutostart(ctx, c.Service, c.Command); err != nil {
		return err
	}
	fmt.Fprintln(c.Stdout, "Autostart is on: the bridge starts when you log in, and runs now.")
	return nil
}

func (c *CLI) pairPi() error {
	id, err := pairPiFromInput(c.DataDir, c.Stdin)
	if err != nil {
		return err
	}
	return json.NewEncoder(c.Stdout).Encode(map[string]string{"approver_id": id})
}

func (c *CLI) login(ctx context.Context, method string, asJSON bool) error {
	if _, ok := c.running(ctx); ok {
		return errors.New("the bridge is running; stop it first with " + c.Instance.Command("stop"))
	}
	if _, err := LoadAppConfig(c.DataDir); err != nil {
		return errors.New("store the API credentials first: " + c.Instance.Command("setup") + ", or " + c.Instance.Command("set-app"))
	}
	if asJSON {
		encoder := json.NewEncoder(c.Stdout)
		answers := bufio.NewScanner(c.Stdin)
		return c.Login(ctx, c.DataDir, method, func(e LoginEvent) { encoder.Encode(e) }, func() (LoginAnswer, error) {
			if !answers.Scan() {
				return LoginAnswer{}, errCancelled
			}
			var a LoginAnswer
			if err := decodeStrict(bytes.TrimSpace(answers.Bytes()), &a); err != nil {
				return LoginAnswer{}, errors.New("unreadable answer")
			}
			return a, nil
		})
	}
	return c.Login(ctx, c.DataDir, method, c.printLoginEvent, c.askLoginAnswer)
}

func (c *CLI) printLoginEvent(e LoginEvent) {
	switch e.Event {
	case "qr":
		fmt.Fprintln(c.Stdout, "\nOn your phone open Telegram › Settings › Devices › Link Desktop Device, and scan:")
		fmt.Fprintln(c.Stdout, strings.Join(renderQR(e.Modules), "\n"))
		fmt.Fprintf(c.Stdout, "A new code appears in %d seconds if this one is not scanned.\n", e.ExpiresIn)
	case "code_sent":
		where := map[string]string{"app": "in your Telegram app on another device", "sms": "by SMS", "call": "by phone call", "email": "by email"}[e.CodeType]
		if where == "" {
			where = "by Telegram"
		}
		fmt.Fprintln(c.Stdout, "Telegram sent a login code "+where+".")
	case "need_phone", "need_code", "need_password":
		c.question = e.Event
		if e.Hint != "" {
			fmt.Fprintln(c.Stdout, "Password hint: "+e.Hint)
		}
	default:
		if e.Message != "" {
			fmt.Fprintln(c.Stdout, e.Message)
		}
	}
}

func (c *CLI) askLoginAnswer() (LoginAnswer, error) {
	switch c.question {
	case "need_phone":
		phone, err := c.Console.Prompt("Phone number with country code (for example +39 333 123 4567):", false)
		return LoginAnswer{Phone: phone}, err
	case "need_code":
		code, err := c.Console.Prompt("Login code:", false)
		return LoginAnswer{Code: code}, err
	default:
		password, err := c.Console.Prompt("Two-step verification password:", true)
		return LoginAnswer{Password: password}, err
	}
}

func (c *CLI) logout(ctx context.Context, confirmed bool) error {
	if !confirmed {
		if !c.Console.IsInteractive() {
			return errNoTerminal
		}
		ok, err := c.Console.Confirm("End this computer's Telegram session? You will need to log in again to use the bridge.")
		if err != nil || !ok {
			return errors.Join(err, errCancelled)
		}
	}
	if err := c.stop(ctx); err != nil {
		return err
	}
	if err := c.Logout(ctx, c.DataDir); err != nil {
		return err
	}
	fmt.Fprintln(c.Stdout, "This computer is logged out of Telegram.")
	return nil
}

func (c *CLI) setup(ctx context.Context) error {
	if !c.Console.IsInteractive() {
		return errors.New("setup needs an interactive terminal (in Pi, use /telegram-setup)")
	}
	if err := EnsurePrivateDir(c.DataDir); err != nil {
		return err
	}
	if _, err := LoadOrCreateToken(c.DataDir, rand.Reader); err != nil {
		return err
	}
	if _, err := LoadAppConfig(c.DataDir); err != nil {
		if err := c.askCredentials(); err != nil {
			return err
		}
	}
	status := c.status(ctx)
	if !status.LoggedIn {
		ok, err := c.Console.Confirm("Log this computer in to your Telegram account now? It will appear in your Telegram apps under Settings › Devices.")
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(c.Stdout, "Not logged in yet: run "+c.Instance.Command("setup")+" again when you are ready.")
			return nil
		}
		if status.Running { // a bridge without a session holds the port
			if err := c.stop(ctx); err != nil {
				return err
			}
		}
		choice, err := c.Console.Prompt("Log in with a QR code scanned by your phone (q), or with your phone number and a code (p)? [q/p]", false)
		if err != nil {
			return err
		}
		method := "qr"
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(choice)), "p") {
			method = "phone"
		}
		if err := c.login(ctx, method, false); err != nil {
			return err
		}
		status = c.status(ctx)
	}
	if !status.Autostart {
		ok, err := c.Console.Confirm("Start the bridge automatically when you log in to this computer? It keeps running in the background until you stop it.")
		if err != nil {
			return err
		}
		if ok {
			if err := c.autostart(ctx, true); err != nil {
				return err
			}
		}
	}
	if err := c.start(ctx); err != nil {
		return err
	}
	fmt.Fprintf(c.Stdout, "\nTo use it from Pi: pi install npm:@gybra/pi-tg, then run /telegram-setup in Pi.\nOther MCP clients: run %q with the arguments %q over stdio.\n", c.Executable, strings.Join(c.Instance.Args("mcp"), " "))
	return nil
}

func (c *CLI) askCredentials() error {
	fmt.Fprint(c.Stdout, appGuide)
	id, err := c.Console.Prompt("App api_id:", false)
	if err != nil {
		return err
	}
	hash, err := c.Console.Prompt("App api_hash:", true)
	if err != nil {
		return err
	}
	apiID, err := strconv.Atoi(strings.TrimSpace(id))
	if err != nil {
		return errors.New("api_id must be the number shown on my.telegram.org")
	}
	creds, _ := json.Marshal(map[string]any{"api_id": apiID, "api_hash": strings.ToLower(strings.TrimSpace(hash))})
	if err := SaveAppCredentials(c.DataDir, bytes.NewReader(creds), c.Instance.Name != ""); err != nil {
		return err
	}
	fmt.Fprintln(c.Stdout, "API credentials saved.")
	return nil
}

func (c *CLI) uninstall(ctx context.Context, purge, logout, yes bool) error {
	if (purge || logout) && !yes && !c.Console.IsInteractive() {
		return errors.New("--purge and --logout need an interactive terminal to confirm, or --yes")
	}
	if err := c.stop(ctx); err != nil {
		return err
	}
	if err := DisableAutostart(ctx, c.Service, c.Command); err != nil {
		return err
	}
	fmt.Fprintln(c.Stdout, "Bridge stopped and autostart removed.")
	if logout {
		if err := c.logout(ctx, yes); err != nil {
			return err
		}
	}
	if purge {
		if !yes {
			ok, err := c.Console.Confirm("Delete " + c.DataDir + ", including the Telegram session, API credentials and cached messages?")
			if err != nil {
				return err
			}
			if !ok {
				fmt.Fprintln(c.Stdout, "Data kept.")
				return nil
			}
		}
		if err := os.RemoveAll(c.DataDir); err != nil {
			return err
		}
		fmt.Fprintln(c.Stdout, "Local data deleted.")
	} else {
		fmt.Fprintln(c.Stdout, "Data kept in "+c.DataDir+" (delete it with "+c.Instance.Command("uninstall", "--purge")+").")
	}
	if !logout {
		fmt.Fprintln(c.Stdout, "The Telegram session was not ended: end it in Telegram under Settings › Devices, or with "+c.Instance.Command("logout")+".")
	}
	fmt.Fprintln(c.Stdout, "The executable "+c.Executable+" was not removed.")
	return nil
}
