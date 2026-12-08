package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/term"
)

const (
	appName        = "tg-mcp"
	tokenFile      = "api-token"
	approverFile   = "approver.json"
	configFile     = "config.json"
	defaultAPIPort = 8081 // whatsapp-mcp uses 8080, so both bridges can run together
)

var (
	errUnsafePath    = errors.New("unsafe path: expected a private file or directory owned by the current user")
	errNoTerminal    = errors.New("this step needs an interactive terminal")
	errCancelled     = errors.New("cancelled")
	ErrNotConfigured = errors.New("not_configured")
	apiHashPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// TrustedConsole is the local terminal through which the user confirms
// destructive or account-changing steps of the command-line setup.
type TrustedConsole interface {
	IsInteractive() bool
	Confirm(question string) (bool, error)
	Prompt(question string, secret bool) (string, error) // secret input is not echoed
}

// ResolveDataDir returns the per-user directory holding the session, cache and credentials.
func ResolveDataDir(platform, home, localAppData, xdgDataHome string) (string, error) {
	if platform == "windows" {
		if !filepath.IsAbs(localAppData) {
			return "", errors.New("LOCALAPPDATA is not set to an absolute path")
		}
		return filepath.Join(localAppData, appName), nil
	}
	if !filepath.IsAbs(home) {
		return "", errors.New("the home directory is not an absolute path")
	}
	if platform == "darwin" {
		return filepath.Join(home, "Library", "Application Support", appName), nil
	}
	if filepath.IsAbs(xdgDataHome) {
		return filepath.Join(xdgDataHome, appName), nil
	}
	return filepath.Join(home, ".local", "share", appName), nil
}

func defaultDataDir() (string, error) {
	home, _ := os.UserHomeDir()
	return ResolveDataDir(runtime.GOOS, home, os.Getenv("LOCALAPPDATA"), os.Getenv("XDG_DATA_HOME"))
}

// EnsurePrivateDir creates path, or tightens an existing directory, so only the current user can access it.
func EnsurePrivateDir(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s", errUnsafePath, path)
	}
	return securePath(path, info)
}

// EnsurePrivateFile creates an empty file, or tightens an existing regular file, so only the current user can access it.
func EnsurePrivateFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		f.Close()
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	return checkPrivateFile(path)
}

func checkPrivateFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", errUnsafePath, path)
	}
	return securePath(path, info)
}

func readPrivateFile(path string, limit int64) ([]byte, error) {
	if err := checkPrivateFile(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s is larger than expected", path)
	}
	return data, err
}

// writePrivateFile writes data through a temporary file, so readers never see a
// partial file. Without replace it fails with fs.ErrExist instead of overwriting.
func writePrivateFile(path string, data []byte, replace bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := checkPrivateFile(tmp.Name()); err != nil {
		return err
	}
	if replace {
		return os.Rename(tmp.Name(), path)
	}
	return os.Link(tmp.Name(), path)
}

// LoadOrCreateToken returns the local API credential, creating it on first use.
func LoadOrCreateToken(dataDir string, random io.Reader) ([]byte, error) {
	path := filepath.Join(dataDir, tokenFile)
	data, err := readPrivateFile(path, 128)
	if errors.Is(err, fs.ErrNotExist) {
		token := make([]byte, 32)
		if _, err := io.ReadFull(random, token); err != nil {
			return nil, fmt.Errorf("generate API token: %w", err)
		}
		if err := writePrivateFile(path, []byte(hex.EncodeToString(token)), false); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		data, err = readPrivateFile(path, 128) // a concurrent setup may have created it first
	}
	if err != nil {
		return nil, err
	}
	return parseToken(path, data)
}

// LoadToken reads the existing API token without ever creating one.
func LoadToken(dataDir string) ([]byte, error) {
	path := filepath.Join(dataDir, tokenFile)
	data, err := readPrivateFile(path, 128)
	if err != nil {
		return nil, err
	}
	return parseToken(path, data)
}

func parseToken(path string, data []byte) ([]byte, error) {
	token, err := hex.DecodeString(string(data))
	if err != nil || len(token) != 32 {
		return nil, fmt.Errorf("the API token in %s is corrupt: remove it and run setup again", path)
	}
	return token, nil
}

// LoadApprover returns the enrolled approver's public lease, if it is well formed.
func LoadApprover(dataDir string) (ApproverLease, error) {
	data, err := readPrivateFile(filepath.Join(dataDir, approverFile), 1024)
	if err != nil {
		return ApproverLease{}, fmt.Errorf("%w: %v", ErrNotPaired, err)
	}
	var lease ApproverLease
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&lease); err != nil || decoder.More() {
		return ApproverLease{}, fmt.Errorf("%w: malformed approver lease", ErrNotPaired)
	}
	key, ok := decodeCanonicalB64(lease.PublicKeyB64)
	if !ok || len(key) != ed25519.PublicKeySize {
		return ApproverLease{}, fmt.Errorf("%w: approver lease is invalid", ErrNotPaired)
	}
	return lease, nil
}

// PairApprover trusts publicKey to approve sends, replacing any earlier pairing.
// The Pi extension calls it through `tg-mcp pair-pi` after the user confirms
// in Pi. Any process running as the same user could write this file too, which
// is why the threat model excludes such processes.
func PairApprover(dataDir string, publicKey []byte) error {
	if len(publicKey) != ed25519.PublicKeySize {
		return errors.New("an approver public key is 32 bytes")
	}
	lease, err := json.Marshal(ApproverLease{PublicKeyB64: base64.StdEncoding.EncodeToString(publicKey)})
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Join(dataDir, approverFile), lease, true)
}

// RevokeApprover removes trust in the current approver. It never grants trust.
func RevokeApprover(dataDir string) error {
	err := os.Remove(filepath.Join(dataDir, approverFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// pairPiFromInput reads one base64 public key from input and pairs it, returning its fingerprint.
func pairPiFromInput(dataDir string, input io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(input, 256))
	if err != nil {
		return "", err
	}
	key, ok := decodeCanonicalB64(strings.TrimSpace(string(data)))
	if !ok || len(key) != ed25519.PublicKeySize {
		return "", errors.New("expected one base64 Ed25519 public key on standard input")
	}
	if err := EnsurePrivateDir(dataDir); err != nil {
		return "", err
	}
	if err := PairApprover(dataDir, key); err != nil {
		return "", err
	}
	return approverID(key), nil
}

// AppConfig holds the user's own Telegram API credentials from my.telegram.org
// and an optional port for the local API.
type AppConfig struct {
	APIID   int    `json:"api_id"`
	APIHash string `json:"api_hash"`
	APIPort int    `json:"api_port,omitempty"`
}

// Address is the loopback address of the bridge's API.
func (c AppConfig) Address() string {
	port := c.APIPort
	if port == 0 {
		port = defaultAPIPort
	}
	return "127.0.0.1:" + strconv.Itoa(port)
}

func (c AppConfig) validate() error {
	if c.APIID < 1 || c.APIID > math.MaxInt32 {
		return errors.New("api_id must be the number shown on my.telegram.org")
	}
	if !apiHashPattern.MatchString(c.APIHash) {
		return errors.New("api_hash must be the 32-character code shown on my.telegram.org")
	}
	if c.APIPort != 0 && (c.APIPort < 1024 || c.APIPort > 65535) {
		return errors.New("api_port must be between 1024 and 65535")
	}
	return nil
}

// decodeStrict decodes exactly one JSON value with no unknown fields.
func decodeStrict(data []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil || decoder.More() {
		return errors.New("malformed JSON")
	}
	return nil
}

// LoadAppConfig reads config.json; ErrNotConfigured means setup has not stored credentials yet.
func LoadAppConfig(dataDir string) (AppConfig, error) {
	path := filepath.Join(dataDir, configFile)
	data, err := readPrivateFile(path, 1024)
	if errors.Is(err, fs.ErrNotExist) {
		return AppConfig{}, ErrNotConfigured
	}
	if err != nil {
		return AppConfig{}, err
	}
	var cfg AppConfig
	if err := decodeStrict(data, &cfg); err != nil {
		return AppConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return AppConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// SaveAppCredentials stores the api_id and api_hash read as one JSON object from
// input, never from command arguments, keeping any custom port.
func SaveAppCredentials(dataDir string, input io.Reader, named bool) error {
	data, err := io.ReadAll(io.LimitReader(input, 1025))
	if err != nil {
		return err
	}
	if len(data) > 1024 {
		return errors.New("expected one small JSON object on standard input")
	}
	var creds struct {
		APIID   int    `json:"api_id"`
		APIHash string `json:"api_hash"`
	}
	if err := decodeStrict(data, &creds); err != nil {
		return errors.New(`expected {"api_id": <number>, "api_hash": "<32 characters>"} on standard input`)
	}
	if err := EnsurePrivateDir(dataDir); err != nil {
		return err
	}
	cfg, err := LoadAppConfig(dataDir)
	if err != nil && !errors.Is(err, ErrNotConfigured) {
		cfg = AppConfig{} // replacing a broken file: nothing worth keeping
	}
	cfg.APIID, cfg.APIHash = creds.APIID, creds.APIHash
	if err := cfg.validate(); err != nil {
		return err
	}
	save := func() error {
		encoded, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return writePrivateFile(filepath.Join(dataDir, configFile), encoded, true)
	}
	if named && cfg.APIPort == 0 { // a named instance must never fall back to the default port
		return allocatePort(dataDir, func(port int) error { cfg.APIPort = port; return save() })
	}
	return save()
}

type terminalConsole struct {
	in *bufio.Reader
}

func newTerminalConsole() *terminalConsole {
	return &terminalConsole{in: bufio.NewReaderSize(os.Stdin, 4096)}
}

func (c *terminalConsole) IsInteractive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func (c *terminalConsole) Confirm(question string) (bool, error) {
	fmt.Printf("%s Type \"yes\" to continue: ", question)
	answer, err := c.readLine()
	return answer == "yes", err
}

func (c *terminalConsole) Prompt(question string, secret bool) (string, error) {
	fmt.Printf("%s ", question)
	if !secret {
		return c.readLine()
	}
	data, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	return strings.TrimSpace(string(data)), err
}

func (c *terminalConsole) readLine() (string, error) {
	line, err := c.in.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return "", errors.New("input line too long")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(string(line)), nil
}
