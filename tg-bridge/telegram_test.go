package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/log"
	"github.com/gotd/td/session"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func newTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	store := openTestStore(t)
	r := newRuntime(RuntimeConfig{DataDir: privateDataDir(t), Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}, store)
	r.accountID = selfID
	r.sleep = func(context.Context, time.Duration) error { return nil }
	return r
}

func TestSessionFilePrivate(t *testing.T) {
	dir := privateDataDir(t)
	s := sessionFile{dir: dir}
	if _, err := s.LoadSession(ctx); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	if err := s.StoreSession(ctx, []byte(`{"Version":1}`)); err != nil {
		t.Fatal(err)
	}
	assertPrivate(t, filepath.Join(dir, "session.json"), false)
	if data, err := s.LoadSession(ctx); err != nil || string(data) != `{"Version":1}` {
		t.Fatalf("LoadSession = %q, %v", data, err)
	}
	if !hasSession(dir) || hasSession(privateDataDir(t)) {
		t.Fatal("hasSession is wrong")
	}
}

func TestHandleNewEditDelete(t *testing.T) {
	r := newTestRuntime(t)
	entities := tg.Entities{Users: map[int64]*tg.User{1000002: {ID: 1000002, AccessHash: 11, FirstName: "Ada"}}}
	private := &tg.PeerUser{UserID: 1000002}
	date := int(at(1).Unix())
	r.onMessage(ctx, entities, &tg.Message{ID: 5, PeerID: private, Date: date, Message: "hello"})
	r.onMessage(ctx, tg.Entities{}, &tg.Message{ID: 9, PeerID: &tg.PeerChannel{ChannelID: 2000003}, Date: date + 60, Message: "post"})

	got, _ := r.store.Messages(ctx, MessageQuery{Limit: 10})
	if messageIDs(got) != "channel:2000003/9,user:1000002/5" || got[1].SenderName != "Ada" {
		t.Fatalf("after new messages: %s %+v", messageIDs(got), got)
	}
	if peer, err := r.store.Peer(ctx, "user:1000002"); err != nil || peer.Ref.AccessHash != 11 {
		t.Fatalf("entities not stored: %+v %v", peer, err)
	}
	if chat, err := r.store.Chat(ctx, "user:1000002", false); err != nil || !chat.LastMessageTime.Equal(at(1)) {
		t.Fatalf("chat not touched: %+v %v", chat, err)
	}

	r.onMessage(ctx, tg.Entities{}, &tg.Message{ID: 5, PeerID: private, Date: date, Message: "hello (edited)", EditDate: date + 120})
	if got, _ := r.store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 1}); got[0].Text != "hello (edited)" || got[0].EditDate == nil {
		t.Fatalf("edit not applied: %+v", got[0])
	}

	r.onDeletePrivate(ctx, []int{5})
	r.onDeleteChannel(ctx, 2000003, []int{9})
	if got, _ := r.store.Messages(ctx, MessageQuery{Limit: 10}); len(got) != 0 {
		t.Fatalf("deletions not applied: %s", messageIDs(got))
	}
}

func TestTooLongClearsCache(t *testing.T) {
	r := newTestRuntime(t)
	r.store.UpsertMessages(ctx, []CachedMessage{msg("channel:2000003", 1, 1, "channel:2000003", "a"), msg("user:1000002", 2, 2, "user:1000002", "b")})
	r.onChannelGap(2000003)
	if got, _ := r.store.Messages(ctx, MessageQuery{Limit: 10}); messageIDs(got) != "user:1000002/2" {
		t.Fatalf("after channel gap: %s", messageIDs(got))
	}
	r.onCommonGap()
	if got, _ := r.store.Messages(ctx, MessageQuery{Limit: 10}); len(got) != 0 {
		t.Fatalf("after common gap: %s", messageIDs(got))
	}
}

// fakeDialogs answers messages.getDialogs from scripted results, one per call.
type fakeDialogs struct {
	results  []any // tg.MessagesDialogsClass or error
	requests []tg.MessagesGetDialogsRequest
}

func (f *fakeDialogs) MessagesGetDialogs(_ context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error) {
	f.requests = append(f.requests, *req)
	if len(f.results) == 0 {
		return &tg.MessagesDialogs{}, nil
	}
	next := f.results[0]
	f.results = f.results[1:]
	if err, ok := next.(error); ok {
		return nil, err
	}
	return next.(tg.MessagesDialogsClass), nil
}

func dialogPage(ids ...int64) *tg.MessagesDialogsSlice {
	page := &tg.MessagesDialogsSlice{Count: 3}
	for i, id := range ids {
		page.Dialogs = append(page.Dialogs, &tg.Dialog{Peer: &tg.PeerUser{UserID: id}, TopMessage: int(id % 100), UnreadCount: i})
		page.Messages = append(page.Messages, &tg.Message{ID: int(id % 100), PeerID: &tg.PeerUser{UserID: id}, Date: int(at(int(id % 100)).Unix()), Message: "top"})
		page.Users = append(page.Users, &tg.User{ID: id, AccessHash: id + 1, FirstName: "User"})
	}
	return page
}

func TestDialogSyncFloodWait(t *testing.T) {
	r := newTestRuntime(t)
	var slept []time.Duration
	r.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	saved := dialogPageSize
	dialogPageSize = 2
	t.Cleanup(func() { dialogPageSize = saved })

	api := &fakeDialogs{results: []any{
		tgerr.New(420, "FLOOD_WAIT_2"),
		dialogPage(1000020, 1000019),
		dialogPage(1000018),
		&tg.MessagesDialogs{Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 1000030}, TopMessage: 30, FolderID: 1}},
			Users: []tg.UserClass{&tg.User{ID: 1000030, AccessHash: 31, FirstName: "Archived"}}},
	}}
	if err := r.syncDialogs(ctx, api); err != nil {
		t.Fatalf("syncDialogs: %v", err)
	}
	if len(slept) != 1 || slept[0] != 2*time.Second {
		t.Fatalf("flood wait sleeps: %v", slept)
	}
	// Retry of the same page, then the next page continues after the last dialog.
	if len(api.requests) != 4 || api.requests[2].OffsetID != 19 {
		t.Fatalf("requests: %+v", api.requests)
	}
	if offset, ok := api.requests[2].OffsetPeer.(*tg.InputPeerUser); !ok || offset.UserID != 1000019 || offset.AccessHash != 1000020 {
		t.Fatalf("offset peer: %+v", api.requests[2].OffsetPeer)
	}
	if folder, _ := api.requests[3].GetFolderID(); folder != 1 {
		t.Fatalf("archive folder not synced: %+v", api.requests[3])
	}
	chats, _ := r.store.Chats(ctx, ChatQuery{Limit: 10, IncludeArchived: true})
	if len(chats) != 4 || !r.Status().SyncComplete {
		t.Fatalf("synced chats: %+v (complete %v)", chats, r.Status().SyncComplete)
	}
	archived, _ := r.store.Chat(ctx, "user:1000030", false)
	if !archived.Archived {
		t.Fatal("archived dialog not marked")
	}
	if top, _ := r.store.Messages(ctx, MessageQuery{ChatID: "user:1000020", Limit: 1}); len(top) != 1 {
		t.Fatal("top messages not cached")
	}

	long := newTestRuntime(t)
	long.sleep = func(context.Context, time.Duration) error { t.Fatal("slept through a long flood wait"); return nil }
	if err := long.syncDialogs(ctx, &fakeDialogs{results: []any{tgerr.New(420, "FLOOD_WAIT_900")}}); !errors.Is(err, ErrRateLimited) || long.Status().SyncComplete {
		t.Fatalf("long flood wait: %v, complete %v", err, long.Status().SyncComplete)
	}
}

func TestRevokedSessionNeedsAction(t *testing.T) {
	r := newTestRuntime(t)
	sessionPath := filepath.Join(r.cfg.DataDir, "session.json")
	os.WriteFile(sessionPath, []byte(`{"Version":1}`), 0o600)
	var calls atomic.Int32
	r.run = func(ctx context.Context, f func(context.Context) error) error {
		calls.Add(1)
		return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	waitFor(t, func() bool { return r.Status().State == "action_required" })
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("reconnected %d times after the session ended", calls.Load())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if data, _ := os.ReadFile(sessionPath); string(data) != `{"Version":1}` {
		t.Fatal("the session file was modified")
	}
	if got := r.Status().State; got != "action_required" {
		t.Fatalf("state after stop: %s", got)
	}
}

func TestRuntimeRetriesTransientErrors(t *testing.T) {
	r := newTestRuntime(t)
	os.WriteFile(filepath.Join(r.cfg.DataDir, "session.json"), []byte(`{}`), 0o600)
	var calls atomic.Int32
	r.run = func(ctx context.Context, f func(context.Context) error) error {
		if calls.Add(1) == 1 {
			return errors.New("network unreachable")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	var slept atomic.Int32
	r.sleep = func(context.Context, time.Duration) error { slept.Add(1); return nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	waitFor(t, func() bool { return calls.Load() == 2 })
	cancel()
	<-done
	if slept.Load() != 1 || r.Status().State != "stopped" {
		t.Fatalf("slept %d, state %s", slept.Load(), r.Status().State)
	}
}

func TestRuntimeWithoutSession(t *testing.T) {
	r := newTestRuntime(t)
	r.run = func(context.Context, func(context.Context) error) error {
		t.Fatal("connected to Telegram without a session")
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	waitFor(t, func() bool { return r.Status().State == "not_logged_in" })
	cancel()
	<-done
}

func TestConnectionStates(t *testing.T) {
	r := newTestRuntime(t)
	r.onConnectionState(0) // connecting
	if r.Status().State != "connecting" {
		t.Fatalf("state %s", r.Status().State)
	}
	r.markOnline()
	if s := r.Status(); s.State != "online" || !s.Connected {
		t.Fatalf("state %+v", s)
	}
	r.onConnectionState(2) // disconnected
	if r.Status().State != "offline" {
		t.Fatalf("state %s", r.Status().State)
	}
	r.endSession()
	r.onConnectionState(0)
	if r.Status().State != "action_required" {
		t.Fatal("a reconnect attempt hid the ended session")
	}
}

func TestRedactingLogger(t *testing.T) {
	var buf syncBuffer
	logger := newGotdLogger(slog.New(slog.NewTextHandler(&buf, nil)))
	if logger.Enabled(ctx, log.LevelInfo) {
		t.Error("info enabled: gotd logs usernames at info level")
	}
	logger.Log(ctx, log.LevelInfo, "Got self", log.String("username", "ada"))
	logger.Log(ctx, log.LevelWarn, "send failed for 15550000002", log.Int64("peer", 1000002), log.String("token", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), log.Error(errors.New("rpc error")))
	out := buf.String()
	for _, secret := range []string{"ada", "15550000002", "1000002", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, "send failed") || !strings.Contains(out, "rpc error") {
		t.Errorf("useful context removed: %s", out)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewRuntimeDoesNotConnect(t *testing.T) {
	store := openTestStore(t)
	r := NewRuntime(RuntimeConfig{DataDir: privateDataDir(t), App: AppConfig{APIID: 12345, APIHash: strings.Repeat("a", 32)}}, store)
	if r.client == nil || r.api == nil || r.manager == nil || r.run == nil {
		t.Fatal("client not prepared")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Run(ctx); err != nil || r.Status().State != "stopped" {
		t.Fatalf("Run without a session: %v, %s", err, r.Status().State)
	}
}
