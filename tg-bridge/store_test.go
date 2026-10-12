package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/telegram/updates"
)

var ctx = context.Background()

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(privateDataDir(t))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.SetAccount(ctx, 1000001); err != nil {
		t.Fatal(err)
	}
	return store
}

// Fictional people and groups.
var (
	ada   = StoredPeer{Ref: PeerRef{Type: "user", ID: 1000002, AccessHash: 11}, PeerRecord: PeerRecord{PeerID: "user:1000002", Kind: "user", Name: "Ada Lovelace", Username: "adalove", Phone: "15550000002", IsContact: true}}
	adam  = StoredPeer{Ref: PeerRef{Type: "user", ID: 1000003, AccessHash: 12}, PeerRecord: PeerRecord{PeerID: "user:1000003", Kind: "user", Name: "Adam Smith", Username: "adamsmith"}}
	self  = StoredPeer{Ref: PeerRef{Type: "user", ID: 1000001, AccessHash: 10}, PeerRecord: PeerRecord{PeerID: "user:1000001", Kind: "saved_messages", Name: "Saved Messages"}}
	club  = StoredPeer{Ref: PeerRef{Type: "chat", ID: 3000001}, PeerRecord: PeerRecord{PeerID: "chat:3000001", Kind: "group", Name: "Book club"}}
	forum = StoredPeer{Ref: PeerRef{Type: "channel", ID: 2000001, AccessHash: 13}, PeerRecord: PeerRecord{PeerID: "channel:2000001", Kind: "forum", Name: "Ada fans"}}
)

func at(minute int) time.Time { return time.Unix(1_800_000_000+int64(minute)*60, 0).UTC() }

func msg(chatID string, id int, minute int, sender, text string) CachedMessage {
	return CachedMessage{MessageRecord: MessageRecord{ChatID: chatID, MessageID: itoa(id), SenderID: sender, Text: text, Date: at(minute)}}
}

func outgoing(m CachedMessage) CachedMessage {
	m.Outgoing = true
	return m
}

func seedPeers(t *testing.T, store *Store) {
	t.Helper()
	if err := store.UpsertPeers(ctx, []StoredPeer{ada, adam, self, club, forum}); err != nil {
		t.Fatal(err)
	}
}

func messageIDs(messages []MessageRecord) string {
	var ids []string
	for _, m := range messages {
		ids = append(ids, m.ChatID+"/"+m.MessageID)
	}
	return strings.Join(ids, ",")
}

func TestStoreFilesArePrivate(t *testing.T) {
	dir := privateDataDir(t)
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertPeers(ctx, []StoredPeer{ada}); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
		assertPrivate(t, filepath.Join(dir, entry.Name()), false)
	}
	if !strings.Contains(strings.Join(names, ","), "telegram.db-wal") {
		t.Fatalf("expected a WAL sidecar, got %v", names)
	}
}

func TestStoreUpsertAndFind(t *testing.T) {
	store := openTestStore(t)
	seedPeers(t, store)
	got, err := store.Peer(ctx, "user:1000002")
	if err != nil || got != ada {
		t.Fatalf("Peer = %+v, %v", got, err)
	}
	if _, err := store.Peer(ctx, "user:1000009"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown peer: %v", err)
	}
	renamed := ada
	renamed.Name, renamed.Ref.AccessHash = "Ada King", 99
	store.UpsertPeers(ctx, []StoredPeer{renamed})
	if got, _ := store.Peer(ctx, "user:1000002"); got.Name != "Ada King" || got.Ref.AccessHash != 99 {
		t.Fatalf("update not stored: %+v", got)
	}
	// A peer seen without an access hash (for example in a message) keeps the hash already known.
	partial := renamed
	partial.Ref.AccessHash = 0
	store.UpsertPeers(ctx, []StoredPeer{partial})
	if got, _ := store.Peer(ctx, "user:1000002"); got.Ref.AccessHash != 99 {
		t.Fatalf("access hash lost: %+v", got)
	}

	found, err := store.FindPeers(ctx, "ada", true, 10)
	if err != nil || len(found) != 2 {
		t.Fatalf("FindPeers(ada) = %+v, %v", found, err)
	}
	for _, p := range found {
		if p.Ref.Type != "user" {
			t.Errorf("users only, got %s", p.PeerID)
		}
	}
	if found, _ := store.FindPeers(ctx, "5550000002", true, 10); len(found) != 1 || found[0].PeerID != "user:1000002" {
		t.Fatalf("phone search: %+v", found)
	}
	if found, _ := store.FindPeers(ctx, "100%_", true, 10); len(found) != 0 {
		t.Fatalf("LIKE wildcards must be literal: %+v", found)
	}
	if byName, _ := store.PeersByUsername(ctx, "ADALOVE"); len(byName) != 1 || byName[0].PeerID != "user:1000002" {
		t.Fatalf("username lookup is case-insensitive and exact: %+v", byName)
	}
	if byPhone, _ := store.PeersByPhone(ctx, "15550000002"); len(byPhone) != 1 {
		t.Fatalf("phone lookup: %+v", byPhone)
	}
	if byName, _ := store.PeersByUsername(ctx, "adalov"); len(byName) != 0 {
		t.Fatalf("username lookup must be exact: %+v", byName)
	}
}

func TestAccountSwitchClearsCache(t *testing.T) {
	store := openTestStore(t)
	seedPeers(t, store)
	store.UpsertChat(ctx, ChatState{ChatID: "user:1000002", TopMessageID: 1, LastMessageTime: at(1)})
	store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", 1, 1, "user:1000002", "hello")})
	store.SetState(ctx, 1000001, updates.State{Pts: 5, Qts: 1, Date: 2, Seq: 3})

	if changed, err := store.SetAccount(ctx, 1000001); err != nil || changed {
		t.Fatalf("same account: changed %v, %v", changed, err)
	}
	if _, err := store.Peer(ctx, "user:1000002"); err != nil {
		t.Fatal("same account must keep the cache")
	}
	if changed, err := store.SetAccount(ctx, 1000099); err != nil || !changed {
		t.Fatalf("other account: changed %v, %v", changed, err)
	}
	if _, err := store.Peer(ctx, "user:1000002"); !errors.Is(err, ErrNotFound) {
		t.Fatal("peers of the previous account are still served")
	}
	if messages, _ := store.Messages(ctx, MessageQuery{Limit: 10}); len(messages) != 0 {
		t.Fatal("messages of the previous account are still served")
	}
	if chats, _ := store.Chats(ctx, ChatQuery{Limit: 10}); len(chats) != 0 {
		t.Fatal("chats of the previous account are still served")
	}
	if _, found, _ := store.GetState(ctx, 1000001); found {
		t.Fatal("update state of the previous account is still stored")
	}
}

func TestTTLNotCached(t *testing.T) {
	store := openTestStore(t)
	expiring := msg("user:1000002", 2, 2, "user:1000002", "disappears")
	expiring.Expiring = true
	store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", 1, 1, "user:1000002", "stays"), expiring})
	messages, _ := store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 10})
	if messageIDs(messages) != "user:1000002/1" {
		t.Fatalf("self-destructing message cached: %s", messageIDs(messages))
	}
	// A message that becomes self-destructing after an edit is removed.
	edited := msg("user:1000002", 1, 1, "user:1000002", "now expiring")
	edited.Expiring = true
	store.UpsertMessages(ctx, []CachedMessage{edited})
	if messages, _ := store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 10}); len(messages) != 0 {
		t.Fatalf("edited expiring message still cached: %s", messageIDs(messages))
	}
}

func TestCacheBoundPerChat(t *testing.T) {
	store := openTestStore(t)
	var batch []CachedMessage
	for id := 1; id <= 600; id++ {
		batch = append(batch, msg("user:1000002", id, id, "user:1000002", "m"))
	}
	store.UpsertMessages(ctx, batch)
	store.UpsertMessages(ctx, []CachedMessage{msg("user:1000003", 1, 1, "user:1000003", "other chat")})
	all, _ := store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 100})
	var count int
	store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_id = 'user:1000002'`).Scan(&count)
	if count != maxCachedPerChat || all[0].MessageID != "600" {
		t.Fatalf("cached %d messages, newest %s; want %d, 600", count, all[0].MessageID, maxCachedPerChat)
	}
	var oldest int
	store.db.QueryRow(`SELECT MIN(message_id) FROM messages WHERE chat_id = 'user:1000002'`).Scan(&oldest)
	if oldest != 600-maxCachedPerChat+1 {
		t.Fatalf("oldest kept %d", oldest)
	}
	if other, _ := store.Messages(ctx, MessageQuery{ChatID: "user:1000003", Limit: 10}); len(other) != 1 {
		t.Fatal("pruning one chat touched another")
	}
}

func TestDeleteMessages(t *testing.T) {
	store := openTestStore(t)
	store.UpsertMessages(ctx, []CachedMessage{
		msg("user:1000002", 7, 1, "user:1000002", "private"),
		msg("chat:3000001", 8, 2, "user:1000002", "basic group"),
		msg("channel:2000001", 7, 3, "user:1000002", "channel, same id"),
		msg("channel:2000001", 9, 4, "user:1000002", "channel"),
	})
	// Private and basic-group deletions carry only message IDs, unique per account.
	store.DeletePrivateMessages(ctx, []int{7, 8})
	left, _ := store.Messages(ctx, MessageQuery{Limit: 10})
	if messageIDs(left) != "channel:2000001/9,channel:2000001/7" {
		t.Fatalf("after private delete: %s", messageIDs(left))
	}
	store.DeleteMessages(ctx, "channel:2000001", []int{9})
	if left, _ := store.Messages(ctx, MessageQuery{Limit: 10}); messageIDs(left) != "channel:2000001/7" {
		t.Fatalf("after channel delete: %s", messageIDs(left))
	}
	store.ClearChat(ctx, "channel:2000001")
	if left, _ := store.Messages(ctx, MessageQuery{Limit: 10}); len(left) != 0 {
		t.Fatalf("after clear: %s", messageIDs(left))
	}
}

func TestMessageQueries(t *testing.T) {
	store := openTestStore(t)
	seedPeers(t, store)
	store.UpsertMessages(ctx, []CachedMessage{
		msg("user:1000002", 1, 1, "user:1000002", "Hello Ada"),
		outgoing(msg("user:1000002", 2, 2, "user:1000001", "hi back")),
		msg("chat:3000001", 5, 3, "user:1000003", "Book 50% off"),
	})
	cases := map[string]struct {
		q    MessageQuery
		want string
	}{
		"newest first":   {MessageQuery{Limit: 10}, "chat:3000001/5,user:1000002/2,user:1000002/1"},
		"chat":           {MessageQuery{ChatID: "user:1000002", Limit: 10}, "user:1000002/2,user:1000002/1"},
		"text":           {MessageQuery{Query: "HELLO", Limit: 10}, "user:1000002/1"},
		"literal %":      {MessageQuery{Query: "50%", Limit: 10}, "chat:3000001/5"},
		"sender":         {MessageQuery{SenderID: "user:1000003", Limit: 10}, "chat:3000001/5"},
		"after":          {MessageQuery{After: at(1), Limit: 10}, "chat:3000001/5,user:1000002/2"},
		"before":         {MessageQuery{Before: at(2), Limit: 10}, "user:1000002/1"},
		"limit":          {MessageQuery{Limit: 1}, "chat:3000001/5"},
		"no match":       {MessageQuery{Query: "zzz", Limit: 10}, ""},
		"unknown chat":   {MessageQuery{ChatID: "user:42", Limit: 10}, ""},
		"after a cursor": {MessageQuery{Cursor: &CacheCursor{Date: at(3).Unix(), ChatID: "chat:3000001", MessageID: 5}, Limit: 10}, "user:1000002/2,user:1000002/1"},
	}
	for name, c := range cases {
		got, err := store.Messages(ctx, c.q)
		if err != nil || messageIDs(got) != c.want {
			t.Errorf("%s: %s, %v; want %s", name, messageIDs(got), err, c.want)
		}
	}
	got, _ := store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 1})
	// Your own messages say "You", not the name of your Saved Messages chat.
	if got[0].SenderName != "You" || got[0].ChatName != "Ada Lovelace" || got[0].Date != at(2) {
		t.Fatalf("message record: %+v", got[0])
	}
}

func TestHistoryCursorStable(t *testing.T) {
	store := openTestStore(t)
	for id := 1; id <= 5; id++ {
		store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", id, id, "user:1000002", "m")})
	}
	first, _ := store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 2})
	// New messages arrive between pages; the cursor must neither repeat nor skip.
	store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", 6, 6, "user:1000002", "new"), msg("user:1000002", 7, 7, "user:1000002", "new")})
	var pages []string
	pages = append(pages, messageIDs(first))
	cursor := CursorAfter(first[len(first)-1])
	for {
		page, err := store.Messages(ctx, MessageQuery{ChatID: "user:1000002", Limit: 2, Cursor: &cursor})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		pages = append(pages, messageIDs(page))
		cursor = CursorAfter(page[len(page)-1])
	}
	if got := strings.Join(pages, "|"); got != "user:1000002/5,user:1000002/4|user:1000002/3,user:1000002/2|user:1000002/1" {
		t.Fatalf("pages: %s", got)
	}
}

func TestMessagesAround(t *testing.T) {
	store := openTestStore(t)
	for id := 1; id <= 9; id++ {
		store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", id, id, "user:1000002", "m")})
	}
	target, before, after, err := store.Around(ctx, "user:1000002", 5, 2, 3)
	if err != nil || target.MessageID != "5" || messageIDs(before) != "user:1000002/3,user:1000002/4" || messageIDs(after) != "user:1000002/6,user:1000002/7,user:1000002/8" {
		t.Fatalf("Around: %+v %s %s %v", target, messageIDs(before), messageIDs(after), err)
	}
	if _, _, _, err := store.Around(ctx, "user:1000002", 42, 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing message: %v", err)
	}
}

func TestChatsListing(t *testing.T) {
	store := openTestStore(t)
	seedPeers(t, store)
	store.UpsertChat(ctx, ChatState{ChatID: "user:1000002", TopMessageID: 2, LastMessageTime: at(2), UnreadCount: 1})
	store.UpsertChat(ctx, ChatState{ChatID: "chat:3000001", TopMessageID: 5, LastMessageTime: at(5)})
	store.UpsertChat(ctx, ChatState{ChatID: "user:1000003", TopMessageID: 1, LastMessageTime: at(1), Archived: true})
	store.UpsertChat(ctx, ChatState{ChatID: "channel:2000001", TopMessageID: 9, LastMessageTime: at(9)})
	store.UpsertMessages(ctx, []CachedMessage{msg("user:1000002", 2, 2, "user:1000002", "latest from Ada")})

	ids := func(chats []ChatRecord) string {
		var out []string
		for _, c := range chats {
			out = append(out, c.ChatID)
		}
		return strings.Join(out, ",")
	}
	cases := map[string]struct {
		q    ChatQuery
		want string
	}{
		"active first":     {ChatQuery{Limit: 10}, "channel:2000001,chat:3000001,user:1000002"},
		"with archived":    {ChatQuery{Limit: 10, IncludeArchived: true}, "channel:2000001,chat:3000001,user:1000002,user:1000003"},
		"by name":          {ChatQuery{Limit: 10, SortBy: "name"}, "channel:2000001,user:1000002,chat:3000001"},
		"query":            {ChatQuery{Limit: 10, Query: "ada", IncludeArchived: true}, "channel:2000001,user:1000002,user:1000003"},
		"username query":   {ChatQuery{Limit: 10, Query: "adamsmith", IncludeArchived: true}, "user:1000003"},
		"second page":      {ChatQuery{Limit: 2, Offset: 2}, "user:1000002"},
		"past the end":     {ChatQuery{Limit: 2, Offset: 4}, ""},
		"archived skipped": {ChatQuery{Limit: 10, Query: "adam"}, ""},
	}
	for name, c := range cases {
		got, err := store.Chats(ctx, c.q)
		if err != nil || ids(got) != c.want {
			t.Errorf("%s: %s, %v; want %s", name, ids(got), err, c.want)
		}
	}
	chat, err := store.Chat(ctx, "user:1000002", true)
	if err != nil || chat.Name != "Ada Lovelace" || chat.Kind != "user" || chat.UnreadCount != 1 || chat.LastMessage == nil || chat.LastMessage.Text != "latest from Ada" {
		t.Fatalf("Chat = %+v, %v", chat, err)
	}
	if chat, _ := store.Chat(ctx, "user:1000002", false); chat.LastMessage != nil {
		t.Fatal("last message included when not requested")
	}
	if _, err := store.Chat(ctx, "user:42", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown chat: %v", err)
	}
	store.TouchChat(ctx, "user:1000003", at(20))
	if got, _ := store.Chats(ctx, ChatQuery{Limit: 1, IncludeArchived: true}); ids(got) != "user:1000003" {
		t.Fatalf("TouchChat did not move the chat up: %s", ids(got))
	}
	store.TouchChat(ctx, "user:1000003", at(0))
	if chat, _ := store.Chat(ctx, "user:1000003", false); !chat.LastMessageTime.Equal(at(20)) || !chat.Archived {
		t.Fatal("an older message moved the last message time back, or the chat state was reset")
	}
	// A message in a chat the dialog list has not shown yet adds the chat.
	store.TouchChat(ctx, "chat:3000009", at(30))
	if chat, err := store.Chat(ctx, "chat:3000009", false); err != nil || !chat.LastMessageTime.Equal(at(30)) {
		t.Fatalf("new chat not added: %+v %v", chat, err)
	}
}

func TestUpdateStateStorage(t *testing.T) {
	store := openTestStore(t)
	if err := store.SetPts(ctx, 1000001, 5); err == nil {
		t.Fatal("SetPts without a state must fail")
	}
	if _, found, err := store.GetState(ctx, 1000001); found || err != nil {
		t.Fatalf("empty state: %v %v", found, err)
	}
	store.SetState(ctx, 1000001, updates.State{Pts: 1, Qts: 2, Date: 3, Seq: 4})
	store.SetPts(ctx, 1000001, 10)
	store.SetQts(ctx, 1000001, 20)
	store.SetDateSeq(ctx, 1000001, 30, 40)
	if state, found, _ := store.GetState(ctx, 1000001); !found || state != (updates.State{Pts: 10, Qts: 20, Date: 30, Seq: 40}) {
		t.Fatalf("state = %+v", state)
	}
	store.SetDate(ctx, 1000001, 31)
	store.SetSeq(ctx, 1000001, 41)
	if state, _, _ := store.GetState(ctx, 1000001); state.Date != 31 || state.Seq != 41 {
		t.Fatalf("state = %+v", state)
	}

	store.SetChannelPts(ctx, 1000001, 2000001, 7)
	store.SetChannelPts(ctx, 1000001, 2000002, 8)
	store.SetChannelPts(ctx, 1000001, 2000001, 9)
	if pts, found, _ := store.GetChannelPts(ctx, 1000001, 2000001); !found || pts != 9 {
		t.Fatalf("channel pts = %d %v", pts, found)
	}
	seen := map[int64]int{}
	store.ForEachChannels(ctx, 1000001, func(_ context.Context, channelID int64, pts int) error {
		seen[channelID] = pts
		return nil
	})
	if len(seen) != 2 || seen[2000002] != 8 {
		t.Fatalf("ForEachChannels = %v", seen)
	}

	if _, found, _ := store.GetChannelAccessHash(ctx, 1000001, 2000001); found {
		t.Fatal("unknown channel has an access hash")
	}
	store.SetChannelAccessHash(ctx, 1000001, 2000001, 77)
	if hash, found, _ := store.GetChannelAccessHash(ctx, 1000001, 2000001); !found || hash != 77 {
		t.Fatalf("access hash = %d %v", hash, found)
	}
	seedPeers(t, store) // forum is channel 2000001 with hash 13
	if hash, _, _ := store.GetChannelAccessHash(ctx, 1000001, 2000001); hash != 13 {
		t.Fatalf("peer upsert did not update the channel hash: %d", hash)
	}
	if p, _ := store.Peer(ctx, "channel:2000001"); p.Name != "Ada fans" {
		t.Fatalf("channel peer = %+v", p)
	}
}
