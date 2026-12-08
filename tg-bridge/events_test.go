package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func nextLine(t *testing.T, lines <-chan []byte) string {
	t.Helper()
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatal("subscription closed")
		}
		return string(line)
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
	return ""
}

func expectNoLine(t *testing.T, lines <-chan []byte) {
	t.Helper()
	select {
	case line := <-lines:
		t.Fatalf("unexpected event %s", line)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestEventHubLimits(t *testing.T) {
	hub := NewEventHub()
	var subs []Subscription
	var ends []func()
	for range maxEventSubscribers {
		sub, end, err := hub.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		subs, ends = append(subs, sub), append(ends, end)
	}
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrBusy) {
		t.Fatalf("subscriber over the limit: %v", err)
	}

	// A subscriber that stops reading is stopped instead of blocking the others...
	for range eventBuffer + 1 {
		hub.Publish(MessageEvent{Type: "message", MessageID: "M"})
	}
	for _, sub := range subs {
		select {
		case <-sub.Stop:
		default:
			t.Fatal("a full subscriber was not stopped")
		}
	}
	// ...but keeps its slot until its stream really ends.
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrBusy) {
		t.Fatalf("a stopped stream that is still open freed its slot: %v", err)
	}
	ends[0]()
	ends[0]() // idempotent
	sub, end, err := hub.Subscribe()
	if err != nil {
		t.Fatalf("an ended stream still holds its slot: %v", err)
	}
	end()

	hub.Close()
	select {
	case <-sub.Stop:
	default:
		t.Fatal("close did not stop the stream")
	}
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrClosed) {
		t.Fatalf("subscribe after close: %v", err)
	}
	var nilHub *EventHub
	nilHub.Publish(StateEvent{}) // must not panic
}

func TestEventHubStateSnapshot(t *testing.T) {
	hub := NewEventHub()
	if sub, end, _ := hub.Subscribe(); sub.State != nil {
		t.Fatalf("state before any announcement: %s", sub.State)
	} else {
		end()
	}
	hub.Publish(StateEvent{Type: "state", State: "offline"})
	hub.Publish(StateEvent{Type: "state", State: "online", Connected: true})
	hub.Publish(MessageEvent{Type: "message", MessageID: "M1"})
	// The snapshot is the latest state, and nothing older is queued behind it.
	sub, end, _ := hub.Subscribe()
	defer end()
	if string(sub.State) != `{"type":"state","state":"online","connected":true}`+"\n" {
		t.Fatalf("snapshot: %s", sub.State)
	}
	expectNoLine(t, sub.Lines)
}

func TestRuntimeAnnouncesNewMessagesAndStates(t *testing.T) {
	r := newTestRuntime(t)
	hub := NewEventHub()
	r.cfg.Events = hub
	sub, unsubscribe, err := hub.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	lines := sub.Lines

	r.markOnline()
	if got := nextLine(t, lines); got != `{"type":"state","state":"online","connected":true}`+"\n" {
		t.Fatalf("online: %s", got)
	}
	r.markOnline() // no change, no event
	expectNoLine(t, lines)

	// A new message is announced with its identifiers only, never its text.
	private := &tg.PeerUser{UserID: 1000002}
	date := int(at(1).Unix())
	r.onNewMessage(ctx, tg.Entities{}, &tg.Message{ID: 5, PeerID: private, Date: date, Message: "secret plans"})
	var message MessageEvent
	line := nextLine(t, lines)
	if strings.Contains(line, "secret plans") || json.Unmarshal([]byte(line), &message) != nil {
		t.Fatalf("message event: %s", line)
	}
	if message != (MessageEvent{Type: "message", ChatID: "user:1000002", MessageID: "5", Date: at(1), Outgoing: false}) {
		t.Fatalf("message event: %+v", message)
	}

	// Edits and service messages are not announced.
	r.onMessage(ctx, tg.Entities{}, &tg.Message{ID: 5, PeerID: private, Date: date, Message: "edited", EditDate: date + 60})
	r.onNewMessage(ctx, tg.Entities{}, &tg.MessageService{ID: 6, PeerID: private, Date: date})
	expectNoLine(t, lines)

	r.endSession()
	if got := nextLine(t, lines); got != `{"type":"state","state":"action_required","connected":false}`+"\n" {
		t.Fatalf("ended session: %s", got)
	}
	r.onConnectionState(2) // action_required sticks
	expectNoLine(t, lines)
}

func TestAPIEventStream(t *testing.T) {
	a := newAPITest(t)
	hub := NewEventHub()
	cfg := APIConfig{Address: testAddress, Token: make([]byte, 32), Status: func() RuntimeStatus { return RuntimeStatus{State: "online", Connected: true} }, Events: hub}
	for i := range cfg.Token {
		cfg.Token[i] = byte(i + 1)
	}
	handler := NewAPI(cfg, a.manager, fakeFreeze, a.sender, a.reads)
	server := httptest.NewUnstartedServer(handler)
	server.Config = newHTTPServer(handler)
	// Short server timeouts prove the stream outlives them.
	server.Config.ReadTimeout, server.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	server.Start()
	defer server.Close()

	req, _ := http.NewRequestWithContext(context.Background(), "GET", server.URL+"/api/events", nil)
	req.Host = testAddress
	req.Header.Set("Authorization", "Bearer "+a.token)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("events: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(res.Body)
	if first, _ := reader.ReadString('\n'); first != `{"type":"state","state":"online","connected":true}`+"\n" {
		t.Fatalf("first event: %q", first)
	}
	time.Sleep(500 * time.Millisecond)
	hub.Publish(MessageEvent{Type: "message", ChatID: "user:1000002", MessageID: "7", Date: at(1)})
	if line, err := reader.ReadString('\n'); err != nil || !strings.Contains(line, `"message_id":"7"`) {
		t.Fatalf("event after the server timeouts: %q %v", line, err)
	}
	hub.Close()
	if _, err := reader.ReadString('\n'); err == nil {
		t.Fatal("stream still open after the hub closed")
	}
}

func TestAPIEventStreamUnavailable(t *testing.T) {
	a := newAPITest(t) // no hub configured
	if rec := a.request("GET", "/api/events", ""); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "offline" {
		t.Fatalf("events without a hub: %d %s", rec.Code, rec.Body)
	}
}

func TestEventStreamDoesNotDelayShutdown(t *testing.T) {
	a := newAPITest(t)
	hub := NewEventHub()
	token := make([]byte, 32)
	for i := range token {
		token[i] = byte(i + 1)
	}
	handler := NewAPI(APIConfig{Address: testAddress, Token: token, Events: hub}, a.manager, fakeFreeze, a.sender, a.reads)
	l, err := listenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	context.AfterFunc(ctx, hub.Close) // as runBridge does
	done := make(chan error, 1)
	go func() { done <- RunHTTP(ctx, l, handler) }()

	req, _ := http.NewRequest("GET", "http://"+l.Addr().String()+"/api/events", nil)
	req.Host = testAddress
	req.Header.Set("Authorization", "Bearer "+a.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	if line, _ := reader.ReadString('\n'); !strings.Contains(line, `"type":"state"`) {
		t.Fatalf("stream not open: %q", line)
	}
	start := time.Now()
	cancel()
	// The stream itself must end, not only the listener.
	eof := make(chan error, 1)
	go func() { _, err := reader.ReadString('\n'); eof <- err }()
	select {
	case err := <-eof:
		if err == nil || time.Since(start) > 2*time.Second {
			t.Fatalf("stream after cancellation: %v after %s", err, time.Since(start))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event stream stayed open after the bridge stopped")
	}
	select {
	case err := <-done:
		if err != nil || time.Since(start) > 2*time.Second {
			t.Fatalf("RunHTTP: %v after %s", err, time.Since(start))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunHTTP did not stop")
	}
}
