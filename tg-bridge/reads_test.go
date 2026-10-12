package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
)

// onlineRuntime is a connected runtime whose Telegram API is a strict mock:
// every call must be expected, in order.
func onlineRuntime(t *testing.T) (*Runtime, *tgmock.Mock) {
	t.Helper()
	r := newTestRuntime(t)
	mock := tgmock.NewRequire(t)
	r.api = tg.NewClient(mock)
	seedPeers(t, r.store)
	r.markOnline()
	t.Cleanup(func() {
		if !mock.AllWereMet() {
			t.Error("expected Telegram calls were not made")
		}
	})
	return r, mock
}

func read[T any](t *testing.T, r *Runtime, tool, request string) T {
	t.Helper()
	result, err := r.Read(ctx, tool, json.RawMessage(request))
	if err != nil {
		t.Fatalf("%s %s: %v", tool, request, err)
	}
	typed, ok := result.(T)
	if !ok {
		t.Fatalf("%s returned %T", tool, result)
	}
	return typed
}

func readErr(r *Runtime, tool, request string) error {
	_, err := r.Read(ctx, tool, json.RawMessage(request))
	return err
}

func tgMsg(peer tg.PeerClass, id int, text string) *tg.Message {
	return &tg.Message{ID: id, PeerID: peer, Date: int(at(id).Unix()), Message: text}
}

var (
	adaPeer  = &tg.PeerUser{UserID: 1000002}
	adaInput = &tg.InputPeerUser{UserID: 1000002, AccessHash: 11}
	adaUser  = &tg.User{ID: 1000002, AccessHash: 11, FirstName: "Ada", LastName: "Lovelace", Username: "adalove", Phone: "15550000002", Contact: true}
	newsChan = &tg.Channel{ID: 2000003, AccessHash: 23, Title: "News", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}}
)

func sent(m *tg.Message) *tg.Message {
	m.Out = true
	return m
}

func ids(messages []MessageRecord) string {
	var out []string
	for _, m := range messages {
		out = append(out, m.MessageID)
	}
	return strings.Join(out, ",")
}

func TestListMessagesHistoryCursor(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesGetHistoryRequest)
		if req.Limit != 2 || req.OffsetID != 0 || req.Peer.String() != adaInput.String() {
			t.Errorf("first page request: %+v", req)
		}
	}).ThenResult(&tg.MessagesMessagesSlice{Count: 3, Messages: []tg.MessageClass{tgMsg(adaPeer, 9, "nine"), sent(tgMsg(adaPeer, 8, "eight"))}, Users: []tg.UserClass{adaUser, me}})
	expectMarkRead(t, mock, adaInput, 9)
	first := read[MessagesResult](t, r, "list_messages", `{"chat_id":"user:1000002","limit":2}`)
	if ids(first.Messages) != "9,8" || first.Source != "telegram" || first.NextCursor == "" || first.Messages[0].SenderName != "Ada Lovelace" || first.Messages[0].ChatName != "Ada Lovelace" {
		t.Fatalf("first page: %+v", first)
	}
	if !first.MarkedRead {
		t.Fatal("reading the latest messages of a chat must mark it read, like opening it")
	}
	if first.Messages[1].SenderName != "You" {
		t.Fatalf("own message sender: %+v", first.Messages[1])
	}
	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.MessagesGetHistoryRequest); req.OffsetID != 8 {
			t.Errorf("second page offset: %d", req.OffsetID)
		}
	}).ThenResult(&tg.MessagesMessagesSlice{Count: 3, Messages: []tg.MessageClass{tgMsg(adaPeer, 7, "seven")}})
	second := read[MessagesResult](t, r, "list_messages", `{"chat_id":"user:1000002","limit":2,"cursor":"`+first.NextCursor+`"}`)
	if ids(second.Messages) != "7" || second.NextCursor != "" || second.MarkedRead { // older pages mark nothing
		t.Fatalf("second page: %+v", second)
	}
	if cached, _ := r.store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 10}); ids(cached) != "9,8,7" {
		t.Fatalf("results not cached: %s", ids(cached))
	}
}

func TestListMessagesSearchInChat(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesSearchRequest)
		from, _ := req.GetFromID()
		_, emptyFilter := req.Filter.(*tg.InputMessagesFilterEmpty)
		if req.Q != "hello" || req.Peer.String() != adaInput.String() || from == nil || from.String() != adaInput.String() ||
			req.MinDate != int(at(1).Unix()) || req.MaxDate != int(at(30).Unix()) || req.Limit != 20 || !emptyFilter {
			t.Errorf("search request: %+v", req)
		}
	}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 5, "hello")}})
	res := read[MessagesResult](t, r, "list_messages",
		`{"chat_id":"user:1000002","query":"hello","sender_id":"user:1000002","after":"`+at(1).Format(time.RFC3339)+`","before":"`+at(30).Format(time.RFC3339)+`"}`)
	if ids(res.Messages) != "5" || res.NextCursor != "" {
		t.Fatalf("search: %+v", res)
	}
	if err := readErr(r, "list_messages", `{"chat_id":"user:1000002","sender_id":"user:1000077"}`); !errors.Is(err, ErrNotFound) || userMessage(err) == "" {
		t.Fatalf("unknown sender: %v", err)
	}
}

func TestListMessagesSearchGlobal(t *testing.T) {
	r, mock := onlineRuntime(t)
	page := &tg.MessagesMessagesSlice{Messages: []tg.MessageClass{tgMsg(&tg.PeerChannel{ChannelID: 2000003}, 40, "invoice ready")}, Chats: []tg.ChatClass{newsChan}}
	page.SetNextRate(1234)
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesSearchGlobalRequest)
		if req.Q != "invoice" || req.Limit != 1 || req.OffsetRate != 0 || req.OffsetID != 0 {
			t.Errorf("first global request: %+v", req)
		}
	}).ThenResult(page)
	first := read[MessagesResult](t, r, "list_messages", `{"query":"invoice","limit":1}`)
	if ids(first.Messages) != "40" || first.Messages[0].ChatName != "News" || first.NextCursor == "" {
		t.Fatalf("global search: %+v", first)
	}
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesSearchGlobalRequest)
		want := &tg.InputPeerChannel{ChannelID: 2000003, AccessHash: 23}
		if req.OffsetRate != 1234 || req.OffsetID != 40 || req.OffsetPeer.String() != want.String() {
			t.Errorf("next global request: %+v", req)
		}
	}).ThenResult(&tg.MessagesMessages{})
	if next := read[MessagesResult](t, r, "list_messages", `{"query":"invoice","limit":1,"cursor":"`+first.NextCursor+`"}`); len(next.Messages) != 0 || next.NextCursor != "" {
		t.Fatalf("last page: %+v", next)
	}
}

func TestListMessagesOfflineUsesCache(t *testing.T) {
	r := newTestRuntime(t)
	seedPeers(t, r.store)
	r.store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", 1, 1, "user:1000002", "cached")})
	res := read[MessagesResult](t, r, "list_messages", `{"chat_id":"user:1000002"}`)
	if ids(res.Messages) != "1" || res.Source != "cache" || !strings.Contains(res.Note, "not connected") {
		t.Fatalf("offline: %+v", res)
	}
}

func TestListMessagesWithoutChatOrQuery(t *testing.T) {
	r, _ := onlineRuntime(t) // no Telegram call expected
	r.store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", 1, 1, "user:1000002", "a"), msg("chat:3000001", 2, 2, "user:1000003", "b")})
	res := read[MessagesResult](t, r, "list_messages", `{"after":"`+at(0).Format(time.RFC3339)+`"}`)
	if ids(res.Messages) != "2,1" || res.Source != "cache" || res.Note == "" {
		t.Fatalf("cross-chat listing: %+v", res)
	}
}

func TestListMessagesValidation(t *testing.T) {
	r, _ := onlineRuntime(t)
	for _, bad := range []string{
		`{"chat_id":"user:1000002","limit":0}`,
		`{"chat_id":"user:1000002","limit":101}`,
		`{"chat_id":"user:1000002","cursor":"!!"}`,
		`{"chat_id":"1000002"}`,
		`{"query":"` + strings.Repeat("a", 1025) + `"}`,
		`{"chat_id":"user:1000002","after":"yesterday"}`,
		`{"chat_id":"user:1000002","include_context":true,"limit":21}`,
		`{"chat_id":"user:1000002","context_before":11}`,
		`{"chat_id":"user:1000002","unknown":1}`,
	} {
		if err := readErr(r, "list_messages", bad); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if err := readErr(r, "list_messages", `{"chat_id":"user:1000077"}`); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown chat: %v", err)
	}
	if err := readErr(r, "drop_tables", `{}`); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("unknown tool: %v", err)
	}
}

func TestListMessagesContext(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) { _ = b.(*tg.MessagesSearchRequest) }).
		ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 5, "match")}})
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesGetHistoryRequest)
		if req.OffsetID != 5 || req.AddOffset != -2 || req.Limit != 3 {
			t.Errorf("context request: %+v", req)
		}
	}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 6, "after"), tgMsg(adaPeer, 5, "match"), tgMsg(adaPeer, 4, "before")}})
	res := read[MessagesResult](t, r, "list_messages", `{"chat_id":"user:1000002","query":"match","limit":1,"include_context":true,"context_before":1,"context_after":1}`)
	if ids(res.Messages) != "4,5,6" {
		t.Fatalf("with context: %s", ids(res.Messages))
	}
}

func TestListChatsFromCache(t *testing.T) {
	r := newTestRuntime(t)
	seedPeers(t, r.store)
	r.store.UpsertChat(ctx, ChatState{ChatID: "user:1000002", LastMessageTime: at(2)})
	r.store.UpsertChat(ctx, ChatState{ChatID: "chat:3000001", LastMessageTime: at(5)})
	first := read[ChatsResult](t, r, "list_chats", `{"limit":1}`)
	if len(first.Chats) != 1 || first.Chats[0].ChatID != "chat:3000001" || first.NextCursor == "" || first.Source != "cache" || first.Note == "" {
		t.Fatalf("first page: %+v", first)
	}
	second := read[ChatsResult](t, r, "list_chats", `{"limit":1,"cursor":"`+first.NextCursor+`"}`)
	if len(second.Chats) != 1 || second.Chats[0].ChatID != "user:1000002" {
		t.Fatalf("second page: %+v", second)
	}
	r.setSyncComplete(true)
	if done := read[ChatsResult](t, r, "list_chats", `{}`); !done.SyncComplete || done.Note != "" {
		t.Fatalf("after sync: %+v", done)
	}
	if err := readErr(r, "list_chats", `{"sort_by":"size"}`); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad sort: %v", err)
	}
}

func TestGetChatRefresh(t *testing.T) {
	r, mock := onlineRuntime(t)
	r.store.UpsertChat(ctx, ChatState{ChatID: "user:1000002", LastMessageTime: at(2)})
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesGetPeerDialogsRequest)
		if len(req.Peers) != 1 || req.Peers[0].(*tg.InputDialogPeer).Peer.String() != adaInput.String() {
			t.Errorf("peer dialogs request: %+v", req)
		}
	}).ThenResult(&tg.MessagesPeerDialogs{
		Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: adaPeer, TopMessage: 9, UnreadCount: 4}},
		Messages: []tg.MessageClass{tgMsg(adaPeer, 9, "latest")},
		Users:    []tg.UserClass{adaUser},
	})
	res := read[ChatResult](t, r, "get_chat", `{"chat_id":"user:1000002"}`)
	if res.Chat == nil || res.Chat.UnreadCount != 4 || res.Chat.LastMessage == nil || res.Chat.LastMessage.Text != "latest" || res.Source != "telegram" {
		t.Fatalf("get_chat: %+v", res)
	}
	if res := read[ChatResult](t, r, "get_chat", `{"chat_id":"user:1000077"}`); res.Chat != nil {
		t.Fatalf("unknown chat: %+v", res)
	}
}

func TestGetDirectChat(t *testing.T) {
	r, mock := onlineRuntime(t)
	for request, want := range map[string]string{
		`{"contact":"user:1000002"}`: "user:1000002",
		`{"contact":"@ADALOVE"}`:     "user:1000002",
		`{"contact":"+15550000002"}`: "user:1000002",
	} {
		if res := read[ChatResult](t, r, "get_direct_chat_by_contact", request); res.Chat == nil || res.Chat.ChatID != want || res.Chat.Name != "Ada Lovelace" {
			t.Errorf("%s: %+v", request, res)
		}
	}

	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.ContactsResolveUsernameRequest); req.Username != "remote_user" {
			t.Errorf("resolve request: %+v", req)
		}
	}).ThenResult(&tg.ContactsResolvedPeer{Peer: &tg.PeerUser{UserID: 1000009}, Users: []tg.UserClass{&tg.User{ID: 1000009, AccessHash: 19, FirstName: "Remote", Username: "remote_user"}}})
	if res := read[ChatResult](t, r, "get_direct_chat_by_contact", `{"contact":"@remote_user"}`); res.Chat == nil || res.Chat.ChatID != "user:1000009" {
		t.Fatalf("resolved username: %+v", res)
	}
	if p, err := r.store.Peer(ctx, "user:1000009"); err != nil || p.Ref.AccessHash != 19 {
		t.Fatal("resolved user not stored")
	}

	mock.ExpectFunc(func(b bin.Encoder) { _ = b.(*tg.ContactsResolveUsernameRequest) }).
		ThenResult(&tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: 2000003}, Chats: []tg.ChatClass{newsChan}})
	if err := readErr(r, "get_direct_chat_by_contact", `{"contact":"@news"}`); !errors.Is(err, ErrInvalidRequest) || userMessage(err) == "" {
		t.Fatalf("username of a channel: %v", err)
	}

	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.ContactsResolvePhoneRequest); req.Phone != "15550009999" {
			t.Errorf("resolve phone: %+v", req)
		}
	}).ThenRPCErr(&tgerr.Error{Code: 400, Message: "PHONE_NOT_OCCUPIED", Type: "PHONE_NOT_OCCUPIED"})
	if err := readErr(r, "get_direct_chat_by_contact", `{"contact":"+15550009999"}`); !errors.Is(err, ErrNotFound) || !strings.Contains(userMessage(err), "phone") {
		t.Fatalf("hidden phone: %v (%s)", err, userMessage(err))
	}

	twin := adam
	twin.Phone = "15550000002"
	r.store.UpsertPeers(ctx, []StoredPeer{twin})
	if err := readErr(r, "get_direct_chat_by_contact", `{"contact":"+15550000002"}`); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(userMessage(err), "peer_id") {
		t.Fatalf("ambiguous phone: %v (%s)", err, userMessage(err))
	}
	for _, bad := range []string{`{"contact":"Ada"}`, `{"contact":"chat:3000001"}`, `{"contact":""}`} {
		if err := readErr(r, "get_direct_chat_by_contact", bad); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestContactChatsPartial(t *testing.T) {
	r, mock := onlineRuntime(t)
	r.store.UpsertChat(ctx, ChatState{ChatID: "user:1000002", LastMessageTime: at(2)})
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesGetCommonChatsRequest)
		want := &tg.InputUser{UserID: 1000002, AccessHash: 11}
		if req.UserID.String() != want.String() || req.Limit != 20 {
			t.Errorf("common chats request: %+v", req)
		}
	}).ThenResult(&tg.MessagesChats{Chats: []tg.ChatClass{&tg.Chat{ID: 3000001, Title: "Book club", Photo: &tg.ChatPhotoEmpty{}}, newsChan}})
	res := read[ChatsResult](t, r, "get_contact_chats", `{"contact_id":"user:1000002"}`)
	var got []string
	for _, c := range res.Chats {
		got = append(got, c.ChatID)
	}
	if strings.Join(got, ",") != "user:1000002,chat:3000001,channel:2000003" || !strings.Contains(res.Note, "in common") {
		t.Fatalf("contact chats: %v %+v", got, res)
	}
	if err := readErr(r, "get_contact_chats", `{"contact_id":"chat:3000001"}`); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("group as contact: %v", err)
	}
}

func TestLastInteraction(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.MessagesGetHistoryRequest); req.Limit != 1 || req.Peer.String() != adaInput.String() {
			t.Errorf("last interaction request: %+v", req)
		}
	}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 12, "bye")}})
	if res := read[MessageResult](t, r, "get_last_interaction", `{"contact_id":"user:1000002"}`); res.Message == nil || res.Message.Text != "bye" || res.Source != "telegram" {
		t.Fatalf("last interaction: %+v", res)
	}
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenResult(&tg.MessagesMessages{})
	if res := read[MessageResult](t, r, "get_last_interaction", `{"contact_id":"user:1000002"}`); res.Message != nil {
		t.Fatalf("empty history: %+v", res)
	}
}

func TestMessageContextAround(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesGetHistoryRequest)
		if req.OffsetID != 50 || req.AddOffset != -3 || req.Limit != 5 {
			t.Errorf("context request: %+v", req)
		}
	}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 52, ""), tgMsg(adaPeer, 51, ""), tgMsg(adaPeer, 50, "target"), tgMsg(adaPeer, 49, ""), tgMsg(adaPeer, 48, "")}})
	res := read[ContextResult](t, r, "get_message_context", `{"chat_id":"user:1000002","message_id":"50","before":2,"after":2}`)
	if res.Message.Text != "target" || ids(res.Before) != "48,49" || ids(res.After) != "51,52" {
		t.Fatalf("context: %+v", res)
	}
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 49, "")}})
	if err := readErr(r, "get_message_context", `{"chat_id":"user:1000002","message_id":"50"}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted target: %v", err)
	}
}

func TestSearchContacts(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.ContactsSearchRequest); req.Q != "ada" || req.Limit != 20 {
			t.Errorf("contacts search: %+v", req)
		}
	}).ThenResult(&tg.ContactsFound{
		MyResults: []tg.PeerClass{adaPeer},
		Results:   []tg.PeerClass{&tg.PeerUser{UserID: 1000010}, &tg.PeerChannel{ChannelID: 2000003}},
		Users:     []tg.UserClass{adaUser, &tg.User{ID: 1000010, AccessHash: 20, FirstName: "Adalbert", Username: "adalbert"}},
		Chats:     []tg.ChatClass{newsChan},
	})
	res := read[ContactsResult](t, r, "search_contacts", `{"query":"ada"}`)
	var got []string
	for _, c := range res.Contacts {
		got = append(got, c.PeerID)
	}
	if strings.Join(got, ",") != "user:1000002,user:1000010,user:1000003" || res.Source != "telegram" { // contacts first, then by name
		t.Fatalf("contacts: %v", got)
	}
	if err := readErr(r, "search_contacts", `{"query":""}`); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty query: %v", err)
	}
}

func TestReadRateLimit(t *testing.T) {
	r, mock := onlineRuntime(t)
	var slept []time.Duration
	r.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenFlood(2)
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 1, "ok")}})
	expectMarkRead(t, mock, adaInput, 1)
	if res := read[MessagesResult](t, r, "list_messages", `{"chat_id":"user:1000002"}`); len(res.Messages) != 1 || len(slept) != 1 || slept[0] != 2*time.Second {
		t.Fatalf("short flood wait: %+v %v", res, slept)
	}
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenFlood(30)
	if err := readErr(r, "list_messages", `{"chat_id":"user:1000002"}`); !errors.Is(err, ErrRateLimited) || !strings.Contains(userMessage(err), "30") {
		t.Fatalf("long flood wait: %v (%s)", err, userMessage(err))
	}
}

func voiceMessage(peer tg.PeerClass, id int, ttl int) *tg.Message {
	m := tgMsg(peer, id, "")
	m.Media = &tg.MessageMediaDocument{Voice: true, TTLSeconds: ttl, Document: &tg.Document{
		ID: 501, AccessHash: 502, FileReference: []byte{1, 2}, Size: 5, MimeType: "audio/ogg",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 3}},
	}}
	return m
}

func TestDownloadRefetchesMessage(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesGetMessagesRequest)
		if len(req.ID) != 1 || req.ID[0].(*tg.InputMessageID).ID != 9 {
			t.Errorf("get messages: %+v", req)
		}
	}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{voiceMessage(adaPeer, 9, 0)}})
	mock.ExpectFunc(func(b bin.Encoder) {
		loc, ok := b.(*tg.UploadGetFileRequest).Location.(*tg.InputDocumentFileLocation)
		if !ok || loc.ID != 501 || loc.AccessHash != 502 || string(loc.FileReference) != "\x01\x02" {
			t.Errorf("file location: %+v", b)
		}
	}).ThenResult(&tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: []byte("OggS!")})
	media, err := r.Download(ctx, "user:1000002", "9")
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if media.Size != 5 || media.Duration != 3 || media.ChatID != "user:1000002" || media.MessageID != "9" ||
		filepath.Dir(media.Path) != filepath.Join(r.cfg.DataDir, "downloads") || !strings.HasSuffix(media.Path, ".ogg") {
		t.Fatalf("downloaded: %+v", media)
	}
	if data, _ := os.ReadFile(media.Path); string(data) != "OggS!" {
		t.Fatalf("file content %q", data)
	}

	photo := tgMsg(&tg.PeerChannel{ChannelID: 2000003}, 40, "")
	photo.Media = &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 601, AccessHash: 602, FileReference: []byte{3}, Sizes: []tg.PhotoSizeClass{
		&tg.PhotoSize{Type: "s", W: 90, H: 90, Size: 100}, &tg.PhotoSize{Type: "y", W: 1280, H: 960, Size: 4},
	}}}
	r.store.UpsertPeers(ctx, []StoredPeer{channelPeer(2000003, 23, "channel", "News", "")})
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.ChannelsGetMessagesRequest)
		if req.Channel.(*tg.InputChannel).ChannelID != 2000003 || req.ID[0].(*tg.InputMessageID).ID != 40 {
			t.Errorf("channel get messages: %+v", req)
		}
	}).ThenResult(&tg.MessagesChannelMessages{Messages: []tg.MessageClass{photo}})
	mock.ExpectFunc(func(b bin.Encoder) {
		loc, ok := b.(*tg.UploadGetFileRequest).Location.(*tg.InputPhotoFileLocation)
		if !ok || loc.ID != 601 || loc.ThumbSize != "y" {
			t.Errorf("photo location: %+v", b)
		}
	}).ThenResult(&tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: []byte{0xff, 0xd8, 0xff, 0xe0}})
	if media, err := r.Download(ctx, "channel:2000003", "40"); err != nil || media.Size != 4 || !strings.HasSuffix(media.Path, ".jpg") {
		t.Fatalf("photo: %+v %v", media, err)
	}
}

func TestDownloadRefusals(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{voiceMessage(adaPeer, 9, 10)}})
	if _, err := r.Download(ctx, "user:1000002", "9"); !errors.Is(err, ErrUnsupportedMedia) {
		t.Errorf("self-destructing media: %v", err)
	}
	big := voiceMessage(adaPeer, 10, 0)
	big.Media.(*tg.MessageMediaDocument).Document.(*tg.Document).Size = maxDownloadBytes + 1
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{big}})
	if _, err := r.Download(ctx, "user:1000002", "10"); !errors.Is(err, ErrUnsupportedMedia) {
		t.Errorf("oversized media: %v", err)
	}
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(adaPeer, 11, "text only")}})
	if _, err := r.Download(ctx, "user:1000002", "11"); !errors.Is(err, ErrMediaNotFound) {
		t.Errorf("no media: %v", err)
	}
	mock.ExpectFunc(func(b bin.Encoder) {}).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{&tg.MessageEmpty{ID: 12}}})
	if _, err := r.Download(ctx, "user:1000002", "12"); !errors.Is(err, ErrMediaNotFound) {
		t.Errorf("deleted message: %v", err)
	}
	r.setState("offline")
	if _, err := r.Download(ctx, "user:1000002", "9"); !errors.Is(err, ErrClosed) {
		t.Errorf("offline: %v", err)
	}
}

func expectMarkRead(t *testing.T, mock *tgmock.Mock, peer tg.InputPeerClass, maxID int) {
	t.Helper()
	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.MessagesReadHistoryRequest); req.Peer.String() != peer.String() || req.MaxID != maxID {
			t.Errorf("read history request: %+v", req)
		}
	}).ThenResult(&tg.MessagesAffectedMessages{Pts: 1, PtsCount: 1})
}

func TestChannelHistoryShowsSponsoredMessage(t *testing.T) {
	r, mock := onlineRuntime(t)
	r.store.UpsertPeers(ctx, []StoredPeer{channelPeer(2000003, 23, "channel", "News", "")})
	newsInput := &tg.InputPeerChannel{ChannelID: 2000003, AccessHash: 23}
	news := &tg.PeerChannel{ChannelID: 2000003}
	mock.ExpectFunc(func(b bin.Encoder) { _ = b.(*tg.MessagesGetHistoryRequest) }).
		ThenResult(&tg.MessagesChannelMessages{Messages: []tg.MessageClass{tgMsg(news, 41, "post two"), tgMsg(news, 40, "post one")}})
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.ChannelsReadHistoryRequest)
		if req.Channel.(*tg.InputChannel).ChannelID != 2000003 || req.MaxID != 41 {
			t.Errorf("channel read request: %+v", req)
		}
	}).ThenTrue()
	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.MessagesGetSponsoredMessagesRequest); req.Peer.String() != newsInput.String() {
			t.Errorf("sponsored request: %+v", req)
		}
	}).ThenResult(&tg.MessagesSponsoredMessages{Messages: []tg.SponsoredMessage{{
		RandomID: []byte{9, 9}, Title: "Ad title", Message: "Ad text", URL: "https://example.com/ad", ButtonText: "Open", SponsorInfo: "Sponsor Ltd", Recommended: true,
	}}})
	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.MessagesViewSponsoredMessageRequest); string(req.RandomID) != "\x09\x09" {
			t.Errorf("view request: %+v", req)
		}
	}).ThenTrue()
	res := read[MessagesResult](t, r, "list_messages", `{"chat_id":"channel:2000003"}`)
	want := &SponsoredRecord{Title: "Ad title", Text: "Ad text", URL: "https://example.com/ad", ButtonText: "Open", SponsorInfo: "Sponsor Ltd", Recommended: true}
	if ids(res.Messages) != "41,40" || !res.MarkedRead || res.Sponsored == nil || *res.Sponsored != *want {
		t.Fatalf("channel page: %+v %+v", res, res.Sponsored)
	}
}

func TestReadExtrasNeverFailTheRead(t *testing.T) {
	r, mock := onlineRuntime(t)
	r.store.UpsertPeers(ctx, []StoredPeer{channelPeer(2000003, 23, "channel", "News", "")})
	news := &tg.PeerChannel{ChannelID: 2000003}
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.MessagesChannelMessages{Messages: []tg.MessageClass{tgMsg(news, 41, "post")}})
	mock.ExpectFunc(func(bin.Encoder) {}).ThenRPCErr(&tgerr.Error{Code: 400, Message: "CHANNEL_PRIVATE", Type: "CHANNEL_PRIVATE"})
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.MessagesSponsoredMessagesEmpty{})
	res := read[MessagesResult](t, r, "list_messages", `{"chat_id":"channel:2000003"}`)
	if ids(res.Messages) != "41" || res.MarkedRead || res.Sponsored != nil {
		t.Fatalf("with failing extras: %+v", res)
	}
	// Searching, or reading an empty chat, marks nothing and asks for no ad.
	mock.ExpectFunc(func(b bin.Encoder) { _ = b.(*tg.MessagesSearchRequest) }).ThenResult(&tg.MessagesMessages{Messages: []tg.MessageClass{tgMsg(news, 41, "post")}})
	if res := read[MessagesResult](t, r, "list_messages", `{"chat_id":"channel:2000003","query":"post"}`); res.MarkedRead || res.Sponsored != nil {
		t.Fatalf("search: %+v", res)
	}
	mock.ExpectFunc(func(b bin.Encoder) { _ = b.(*tg.MessagesGetHistoryRequest) }).ThenResult(&tg.MessagesMessages{})
	if res := read[MessagesResult](t, r, "list_messages", `{"chat_id":"user:1000002"}`); res.MarkedRead {
		t.Fatalf("empty chat: %+v", res)
	}
}
