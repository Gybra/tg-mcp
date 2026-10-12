package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeConsole struct {
	interactive bool
	answers     []bool   // answers to successive Confirm calls; missing answers are "no"
	inputs      []string // answers to successive Prompt calls; missing answers are empty
	prompts     []string
}

func (c *fakeConsole) Prompt(question string, _ bool) (string, error) {
	c.prompts = append(c.prompts, question)
	if len(c.inputs) == 0 {
		return "", nil
	}
	input := c.inputs[0]
	c.inputs = c.inputs[1:]
	return input, nil
}

func (c *fakeConsole) IsInteractive() bool { return c.interactive }

func (c *fakeConsole) Confirm(question string) (bool, error) {
	c.prompts = append(c.prompts, question)
	if len(c.answers) == 0 {
		return false, nil
	}
	answer := c.answers[0]
	c.answers = c.answers[1:]
	return answer, nil
}

func privateDataDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "Application Support", "telegram-mcp")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("EnsurePrivateDir: %v", err)
	}
	return dir
}

func newPublicKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestDataDirResolution(t *testing.T) {
	root := t.TempDir() // absolute on every OS, unlike "/home/ada" on Windows
	home, xdg, localAppData := filepath.Join(root, "home", "ada"), filepath.Join(root, "data", "xdg"), filepath.Join(root, "AppData", "Local")
	cases := []struct {
		platform, localAppData, xdg, want string
	}{
		{"darwin", "", "", filepath.Join(home, "Library", "Application Support", "telegram-mcp")},
		{"linux", "", "", filepath.Join(home, ".local", "share", "telegram-mcp")},
		{"linux", "", xdg, filepath.Join(xdg, "telegram-mcp")},
		{"linux", "", "relative/xdg", filepath.Join(home, ".local", "share", "telegram-mcp")},
		{"windows", localAppData, "", filepath.Join(localAppData, "telegram-mcp")},
	}
	for _, c := range cases {
		got, err := ResolveDataDir(c.platform, home, c.localAppData, c.xdg)
		if err != nil || got != c.want {
			t.Errorf("%s xdg=%q: got %q, %v; want %q", c.platform, c.xdg, got, err, c.want)
		}
	}
	for _, bad := range [][2]string{{"darwin", ""}, {"linux", "relative/home"}, {"windows", ""}} {
		if _, err := ResolveDataDir(bad[0], bad[1], "", ""); err == nil {
			t.Errorf("%s with home %q: expected an error", bad[0], bad[1])
		}
	}
}

func TestPermissionPrivateDirAndFile(t *testing.T) {
	dir := privateDataDir(t)
	assertPrivate(t, dir, true)
	file := filepath.Join(dir, "secret")
	if err := EnsurePrivateFile(file); err != nil {
		t.Fatalf("EnsurePrivateFile: %v", err)
	}
	assertPrivate(t, file, false)
	if err := EnsurePrivateFile(file); err != nil {
		t.Fatalf("EnsurePrivateFile on existing file: %v", err)
	}
}

func TestPermissionRejectsUnsafePaths(t *testing.T) {
	dir := privateDataDir(t)
	target := filepath.Join(dir, "target")
	os.WriteFile(target, []byte("x"), 0o600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := EnsurePrivateFile(link); err == nil {
		t.Error("symlinked file accepted")
	}
	if err := EnsurePrivateDir(link); err == nil {
		t.Error("symlinked directory accepted")
	}
	if err := EnsurePrivateFile(dir); err == nil {
		t.Error("directory accepted as a private file")
	}
	if err := EnsurePrivateDir(target); err == nil {
		t.Error("regular file accepted as a private directory")
	}
}

func TestTokenCreateAndReuse(t *testing.T) {
	dir := privateDataDir(t)
	first, err := LoadOrCreateToken(dir, rand.Reader)
	if err != nil || len(first) != 32 {
		t.Fatalf("first token: %d bytes, %v", len(first), err)
	}
	assertPrivate(t, filepath.Join(dir, "api-token"), false)
	second, err := LoadOrCreateToken(dir, rand.Reader)
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("rerun changed the token: %v", err)
	}

	corrupt := privateDataDir(t)
	os.WriteFile(filepath.Join(corrupt, "api-token"), []byte("short"), 0o600)
	if _, err := LoadOrCreateToken(corrupt, rand.Reader); err == nil {
		t.Fatal("corrupt token accepted")
	}
	if data, _ := os.ReadFile(filepath.Join(corrupt, "api-token")); string(data) != "short" {
		t.Fatal("corrupt token was overwritten instead of reported")
	}

	failing := privateDataDir(t)
	if _, err := LoadOrCreateToken(failing, iotestErrReader{}); err == nil {
		t.Fatal("token created without randomness")
	}
	if _, err := os.Stat(filepath.Join(failing, "api-token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a failed token creation left a file behind")
	}
}

type iotestErrReader struct{}

func (iotestErrReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestPairMalformedLease(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(newPublicKey(t))
	cases := map[string]string{
		"older expiring format": `{"public_key_b64":"` + key + `","expires_at":1800000100}`,
		"unknown field":         `{"public_key_b64":"` + key + `","admin":true}`,
		"bad key":               `{"public_key_b64":"AAAA"}`,
		"trailing data":         `{"public_key_b64":"` + key + `"} {}`,
		"not json":              `public key`,
	}
	for name, content := range cases {
		dir := privateDataDir(t)
		os.WriteFile(filepath.Join(dir, "approver.json"), []byte(content), 0o600)
		if _, err := LoadApprover(dir); !errors.Is(err, ErrNotPaired) {
			t.Errorf("%s: got %v, want ErrNotPaired", name, err)
		}
	}
	if _, err := LoadApprover(privateDataDir(t)); !errors.Is(err, ErrNotPaired) {
		t.Errorf("missing lease: got %v", err)
	}
}

func TestTokenLoadOnly(t *testing.T) {
	dir := privateDataDir(t)
	if _, err := LoadToken(dir); err == nil {
		t.Fatal("LoadToken succeeded without a token")
	}
	if _, err := os.Stat(filepath.Join(dir, "api-token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("LoadToken created a token")
	}
	created, _ := LoadOrCreateToken(dir, rand.Reader)
	if loaded, err := LoadToken(dir); err != nil || !bytes.Equal(created, loaded) {
		t.Fatalf("LoadToken: %v", err)
	}
}

func TestPairApprover(t *testing.T) {
	pub := newPublicKey(t)
	dir := privateDataDir(t)
	if err := PairApprover(dir, pub); err != nil {
		t.Fatalf("PairApprover: %v", err)
	}
	assertPrivate(t, filepath.Join(dir, "approver.json"), false)
	lease, err := LoadApprover(dir)
	if err != nil || lease.PublicKeyB64 != base64.StdEncoding.EncodeToString(pub) {
		t.Fatalf("LoadApprover = %+v, %v", lease, err)
	}
	other := newPublicKey(t)
	if err := PairApprover(dir, other); err != nil {
		t.Fatal(err)
	}
	if lease, _ := LoadApprover(dir); lease.PublicKeyB64 != base64.StdEncoding.EncodeToString(other) {
		t.Fatal("a new pairing must replace the previous one")
	}
	if err := RevokeApprover(dir); err != nil {
		t.Fatalf("RevokeApprover: %v", err)
	}
	if _, err := LoadApprover(dir); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("after revoke: %v", err)
	}
	if err := RevokeApprover(dir); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	if err := PairApprover(privateDataDir(t), pub[:31]); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestPairFromInput(t *testing.T) {
	pub := newPublicKey(t)
	encoded := base64.StdEncoding.EncodeToString(pub)
	dir := filepath.Join(t.TempDir(), "new data dir")
	id, err := pairPiFromInput(dir, strings.NewReader("  "+encoded+"\n"))
	if err != nil || id != approverID(pub) {
		t.Fatalf("pairPiFromInput: %q %v", id, err)
	}
	if _, err := LoadApprover(dir); err != nil {
		t.Fatalf("lease not usable: %v", err)
	}
	for name, input := range map[string]string{
		"empty":      "",
		"not base64": "%%%",
		"31 bytes":   base64.StdEncoding.EncodeToString(pub[:31]),
		"unpadded":   strings.TrimRight(encoded, "="),
		"two keys":   encoded + "\n" + encoded,
		"huge":       strings.Repeat("A", 10000),
	} {
		if _, err := pairPiFromInput(privateDataDir(t), strings.NewReader(input)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAppConfigMissing(t *testing.T) {
	if _, err := LoadAppConfig(privateDataDir(t)); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("got %v, want ErrNotConfigured", err)
	}
}

func TestAppConfigValidation(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef"
	valid := map[string]string{
		"credentials only": `{"api_id":12345,"api_hash":"` + hash + `"}`,
		"custom port":      `{"api_id":12345,"api_hash":"` + hash + `","api_port":18081}`,
	}
	for name, content := range valid {
		dir := privateDataDir(t)
		os.WriteFile(filepath.Join(dir, "config.json"), []byte(content), 0o600)
		if cfg, err := LoadAppConfig(dir); err != nil || cfg.APIID != 12345 || cfg.APIHash != hash {
			t.Errorf("%s: %+v, %v", name, cfg, err)
		}
	}
	invalid := map[string]string{
		"zero id":        `{"api_id":0,"api_hash":"` + hash + `"}`,
		"negative id":    `{"api_id":-5,"api_hash":"` + hash + `"}`,
		"id overflow":    `{"api_id":2147483648,"api_hash":"` + hash + `"}`,
		"short hash":     `{"api_id":12345,"api_hash":"0123"}`,
		"uppercase hash": `{"api_id":12345,"api_hash":"` + strings.ToUpper(hash) + `"}`,
		"low port":       `{"api_id":12345,"api_hash":"` + hash + `","api_port":80}`,
		"high port":      `{"api_id":12345,"api_hash":"` + hash + `","api_port":70000}`,
		"unknown field":  `{"api_id":12345,"api_hash":"` + hash + `","phone":"x"}`,
		"trailing data":  `{"api_id":12345,"api_hash":"` + hash + `"} {}`,
		"not json":       `api_id=12345`,
	}
	for name, content := range invalid {
		dir := privateDataDir(t)
		os.WriteFile(filepath.Join(dir, "config.json"), []byte(content), 0o600)
		if _, err := LoadAppConfig(dir); err == nil || errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s: got %v, want a validation error", name, err)
		}
	}
}

func TestSaveAppCredentials(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef"
	dir := privateDataDir(t)
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"api_id":1,"api_hash":"`+strings.Repeat("f", 32)+`","api_port":18081}`), 0o600)
	if err := SaveAppCredentials(dir, strings.NewReader(`{"api_id":12345,"api_hash":"`+hash+`"}`+"\n")); err != nil {
		t.Fatalf("SaveAppCredentials: %v", err)
	}
	assertPrivate(t, filepath.Join(dir, "config.json"), false)
	cfg, err := LoadAppConfig(dir)
	if err != nil || cfg.APIID != 12345 || cfg.APIHash != hash || cfg.APIPort != 18081 {
		t.Fatalf("saved config = %+v, %v (the custom port must be kept)", cfg, err)
	}
	for name, input := range map[string]string{
		"empty":         "",
		"bad hash":      `{"api_id":12345,"api_hash":"nothex"}`,
		"port injected": `{"api_id":12345,"api_hash":"` + hash + `","api_port":9000}`,
		"huge":          strings.Repeat(" ", 4096) + `{"api_id":12345,"api_hash":"` + hash + `"}`,
	} {
		if err := SaveAppCredentials(dir, strings.NewReader(input)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if cfg, _ := LoadAppConfig(dir); cfg.APIID != 12345 {
		t.Fatal("a rejected input changed the saved credentials")
	}
}

func TestAppConfigAddress(t *testing.T) {
	if got := (AppConfig{}).Address(); got != "127.0.0.1:8081" {
		t.Fatalf("default address = %q", got)
	}
	if got := (AppConfig{APIPort: 18081}).Address(); got != "127.0.0.1:18081" {
		t.Fatalf("custom address = %q", got)
	}
}

func TestTokenKeepsSession(t *testing.T) {
	dir := privateDataDir(t)
	session := filepath.Join(dir, "session.json")
	os.WriteFile(session, []byte(`{"existing":"session"}`), 0o600)
	for range 2 {
		if _, err := LoadOrCreateToken(dir, rand.Reader); err != nil {
			t.Fatal(err)
		}
	}
	if data, _ := os.ReadFile(session); string(data) != `{"existing":"session"}` {
		t.Fatal("setup modified the Telegram session")
	}
}
