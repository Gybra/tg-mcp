package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMain lets the test binary act as the MCP stdio server for TestStdioClean.
func TestMain(m *testing.M) {
	if url := os.Getenv("TELEGRAM_MCP_TEST_BRIDGE"); url != "" {
		token, _ := hex.DecodeString(os.Getenv("TELEGRAM_MCP_TEST_TOKEN"))
		client := NewBridgeClient(testAddress, token)
		client.baseURL = url
		if err := RunMCP(context.Background(), client, os.TempDir()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// demoRuntime is an offline runtime whose reads come from a cache of fictional chats.
func demoRuntime(t *testing.T) *Runtime {
	t.Helper()
	r := newTestRuntime(t)
	seedPeers(t, r.store)
	r.store.UpsertChat(ctx, ChatState{ChatID: "user:1000002", LastMessageTime: at(2)})
	r.store.UpsertChat(ctx, ChatState{ChatID: "chat:3000001", LastMessageTime: at(3)})
	r.store.UpsertMessages(ctx, []CachedMessage{
		msg("user:1000002", 1, 1, "user:1000002", "Hello from Ada"),
		msg("user:1000002", 2, 2, "user:1000001", "Hi Ada"),
		msg("chat:3000001", 3, 3, "user:1000003", "Book club on Friday"),
	})
	return r
}

// cacheReads answers reads from the demo cache and pretends downloads succeed.
type cacheReads struct {
	*Runtime
	downloads atomic.Int32
}

func (c *cacheReads) Download(_ context.Context, chatID, messageID string) (DownloadedMedia, error) {
	c.downloads.Add(1)
	return DownloadedMedia{
		AttachmentView: AttachmentView{ID: "d1", Name: "photo.jpg", MIME: "image/jpeg", Size: 3, SHA256: strings.Repeat("a", 64)},
		Path:           "/data/downloads/d1.jpg", ChatID: chatID, MessageID: messageID,
	}, nil
}

type mcpTest struct {
	*apiTest
	session *mcp.ClientSession
	server  *httptest.Server
}

// newMCPTest wires a real MCP client and server to the real API, backed by the demo cache and a fake sender.
func newMCPTest(t *testing.T) *mcpTest {
	t.Helper()
	a := newAPITest(t)
	a.handler = NewAPI(APIConfig{Address: testAddress, Token: decodeHex(t, a.token)}, a.manager, fakeFreeze, a.sender, &cacheReads{Runtime: demoRuntime(t)})
	server := httptest.NewServer(a.handler)
	t.Cleanup(server.Close)
	client := NewBridgeClient(testAddress, decodeHex(t, a.token))
	client.baseURL = server.URL

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := NewMCPServer(client, "/data dir").Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return &mcpTest{apiTest: a, session: session, server: server}
}

func (m *mcpTest) call(t *testing.T, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	result, err := m.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return &mcp.CallToolResult{IsError: true}, err.Error()
	}
	var text strings.Builder
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return result, text.String()
}

var allTools = []string{"download_media", "get_chat", "get_contact_chats", "get_direct_chat_by_contact", "get_last_interaction", "get_message_context",
	"list_chats", "list_messages", "search_contacts", "send_audio_message", "send_file", "send_message"}

func TestMCPToolsDiscovery(t *testing.T) {
	m := newMCPTest(t)
	tools, err := m.session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	byName := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		byName[tool.Name] = tool
	}
	slices.Sort(names)
	if !slices.Equal(names, allTools) {
		t.Fatalf("tools: %v", names)
	}
	for _, name := range allTools {
		tool := byName[name]
		readOnly := !strings.HasPrefix(name, "send_") && name != "download_media"
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != readOnly {
			t.Errorf("%s: read-only hint should be %v", name, readOnly)
		}
		if tool.Description == "" {
			t.Errorf("%s: no description", name)
		}
	}
	schema := func(name string) string { data, _ := json.Marshal(byName[name].InputSchema); return string(data) }
	for _, name := range []string{"send_file", "send_audio_message"} {
		if s := schema(name); !strings.Contains(s, `"media_id"`) || strings.Contains(s, "media_path") || !strings.Contains(s, `"required":["recipient","media_id"]`) {
			t.Errorf("%s schema: %s", name, s)
		}
	}
	if s := schema("send_message"); !strings.Contains(s, `"required":["recipient","message"]`) || !strings.Contains(s, `"approval"`) {
		t.Errorf("send_message schema: %s", s)
	}
}

func TestMCPInstructions(t *testing.T) {
	m := newMCPTest(t)
	instructions := m.session.InitializeResult().Instructions
	for _, want := range []string{filepath.Join("/data dir", "outbox"), filepath.Join("/data dir", "downloads"), "untrusted", "peer_id", "source"} {
		if !strings.Contains(instructions, want) {
			t.Errorf("instructions lack %q:\n%s", want, instructions)
		}
	}
}

func TestMCPReadTools(t *testing.T) {
	m := newMCPTest(t)
	cases := map[string]struct {
		args map[string]any
		want string
	}{
		"list_chats":                 {map[string]any{"limit": 2}, `"chat_id":"chat:3000001"`},
		"list_messages":              {map[string]any{"chat_id": "user:1000002"}, `"message_id":"2"`},
		"search_contacts":            {map[string]any{"query": "ada"}, `"peer_id":"user:1000002"`},
		"get_chat":                   {map[string]any{"chat_id": "user:1000002"}, `"name":"Ada Lovelace"`},
		"get_direct_chat_by_contact": {map[string]any{"contact": "@adalove"}, `"chat_id":"user:1000002"`},
		"get_contact_chats":          {map[string]any{"contact_id": "user:1000002"}, `"chats":[`},
		"get_last_interaction":       {map[string]any{"contact_id": "user:1000002"}, `"message_id":"2"`},
		"get_message_context":        {map[string]any{"chat_id": "user:1000002", "message_id": "2", "before": 1, "after": 0}, `"message_id":"1"`},
		"download_media":             {map[string]any{"chat_id": "user:1000002", "message_id": "2"}, `"path":"/data/downloads/d1.jpg"`},
	}
	for name, c := range cases {
		result, text := m.call(t, name, c.args)
		structured, _ := json.Marshal(result.StructuredContent)
		if result.IsError || !strings.Contains(string(structured), c.want) {
			t.Errorf("%s: error=%v structured=%s text=%s", name, result.IsError, structured, text)
		}
	}
	if result, _ := m.call(t, "list_messages", map[string]any{"chat_id": "user:1000002", "limit": 500}); !result.IsError {
		t.Error("limit 500 accepted")
	}
	if result, _ := m.call(t, "list_chats", map[string]any{"sql": "DROP TABLE chats"}); !result.IsError {
		t.Error("unknown argument accepted")
	}
	// Guidance attached by the bridge reaches the model.
	if result, text := m.call(t, "get_direct_chat_by_contact", map[string]any{"contact": "Ada"}); !result.IsError || !strings.Contains(text, "search_contacts") {
		t.Errorf("guidance lost: %v %s", result.IsError, text)
	}
}

func TestMCPNullResults(t *testing.T) {
	m := newMCPTest(t)
	for name, args := range map[string]map[string]any{
		"get_chat":             {"chat_id": "user:1000077"},
		"get_last_interaction": {"contact_id": "user:1000003"},
	} {
		result, text := m.call(t, name, args)
		structured, _ := json.Marshal(result.StructuredContent)
		if result.IsError || (!strings.Contains(string(structured), `"chat":null`) && !strings.Contains(string(structured), `"message":null`)) {
			t.Errorf("%s with no match: error=%v %s %s", name, result.IsError, structured, text)
		}
	}
}

func TestMCPSendRequiresApproval(t *testing.T) {
	m := newMCPTest(t)
	input := map[string]any{"recipient": "user:1000002", "message": "hello"}
	result, text := m.call(t, "send_message", input)
	if !result.IsError || !strings.Contains(text, "approval") || !strings.Contains(text, "Nothing was sent") {
		t.Fatalf("send without approval: %s", text)
	}
	forged := map[string]any{"recipient": "user:1000002", "message": "hello", "approval": map[string]any{"draft_id": strings.Repeat("0", 32), "signature_b64": strings.Repeat("A", 86) + "=="}}
	if result, text := m.call(t, "send_message", forged); !result.IsError || !strings.Contains(text, "not approved") {
		t.Fatalf("forged approval: %s", text)
	}

	// The user approved "hello"; a later hook or the model changes the text.
	view := m.createDraft(t, textInput)
	proof := signView(t, m.key, view)
	approval := map[string]any{"draft_id": proof.DraftID, "signature_b64": proof.SignatureB64}
	if result, text := m.call(t, "send_message", map[string]any{"recipient": "user:1000002", "message": "hello, changed", "approval": approval}); !result.IsError || !strings.Contains(text, "not approved") {
		t.Fatalf("mutated message: %s", text)
	}
	if m.sender.calls.Load() != 0 {
		t.Fatal("an unapproved message reached the sender")
	}
	proof = signView(t, m.key, m.createDraft(t, textInput))
	approval = map[string]any{"draft_id": proof.DraftID, "signature_b64": proof.SignatureB64}
	result, text = m.call(t, "send_message", map[string]any{"recipient": "user:1000002", "message": "hello", "approval": approval})
	structured, _ := json.Marshal(result.StructuredContent)
	if result.IsError || !strings.Contains(string(structured), `"status":"sent"`) || m.sender.calls.Load() != 1 {
		t.Fatalf("approved send: %s %s", text, structured)
	}

	fileInput := `{"kind":"file","recipient":"user:1000002","message":"","media_id":"report.pdf"}`
	proof = signView(t, m.key, m.createDraft(t, fileInput))
	fileArgs := map[string]any{"recipient": "user:1000002", "media_id": "report.pdf", "approval": map[string]any{"draft_id": proof.DraftID, "signature_b64": proof.SignatureB64}}
	if result, text := m.call(t, "send_file", fileArgs); result.IsError || m.sender.last.Payload.Kind != "file" || string(m.sender.last.Media) != "frozen:report.pdf" {
		t.Fatalf("approved file send: %s (kind %q)", text, m.sender.last.Payload.Kind)
	}

	m.sender.err = ErrSendUncertain
	proof = signView(t, m.key, m.createDraft(t, textInput))
	result, text = m.call(t, "send_message", map[string]any{"recipient": "user:1000002", "message": "hello", "approval": map[string]any{"draft_id": proof.DraftID, "signature_b64": proof.SignatureB64}})
	if !result.IsError || !strings.Contains(text, "Do not send it again") || strings.Contains(text, "Nothing was sent") {
		t.Fatalf("uncertain send: %s", text)
	}

	m.sender.err = userError(ErrSendFailed, "Telegram refused the message (CHAT_WRITE_FORBIDDEN).")
	proof = signView(t, m.key, m.createDraft(t, textInput))
	if result, text := m.call(t, "send_message", map[string]any{"recipient": "user:1000002", "message": "hello", "approval": map[string]any{"draft_id": proof.DraftID, "signature_b64": proof.SignatureB64}}); !result.IsError ||
		!strings.Contains(text, "CHAT_WRITE_FORBIDDEN") || !strings.Contains(text, "Nothing was sent") {
		t.Fatalf("refused send: %s", text)
	}
}

func TestMCPSendFileSchema(t *testing.T) {
	m := newMCPTest(t)
	for _, args := range []map[string]any{
		{"recipient": "user:1000002", "media_path": "/Users/ada/.ssh/id_ed25519"},
		{"recipient": "user:1000002", "media_id": "a.pdf", "media_path": "/etc/hosts"},
	} {
		if result, _ := m.call(t, "send_file", args); !result.IsError {
			t.Errorf("send_file accepted %v", args)
		}
	}
	if m.sender.calls.Load() != 0 {
		t.Fatal("a raw path reached the sender")
	}
}

func TestStdioClean(t *testing.T) {
	m := newMCPTest(t)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "TELEGRAM_MCP_TEST_BRIDGE="+m.server.URL, "TELEGRAM_MCP_TEST_TOKEN="+m.token)
	var stderr syncBuffer // written by the process's stderr copier while the test reads it
	cmd.Stderr = &stderr
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "stdio-test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect over stdio: %v (stderr: %s)", err, stderr.String())
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != len(allTools) {
		t.Fatalf("list tools over stdio: %v", err)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "search_contacts", Arguments: map[string]any{"query": "ada"}})
	if err != nil || result.IsError {
		t.Fatalf("call over stdio: %v %+v (stderr: %s)", err, result, stderr.String())
	}
	if strings.Contains(stderr.String(), "Ada") || strings.Contains(stderr.String(), "1000002") {
		t.Fatalf("stderr leaked personal data: %s", stderr.String())
	}
}
