package main

import (
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

const selfID = 1000001

func TestConvertPeers(t *testing.T) {
	users := []tg.UserClass{
		&tg.User{ID: selfID, AccessHash: 10, Self: true, FirstName: "Me"},
		&tg.User{ID: 1000002, AccessHash: 11, FirstName: "Ada", LastName: "Lovelace", Username: "ada", Phone: "15550000002", Contact: true},
		&tg.User{ID: 1000004, AccessHash: 14, FirstName: "Helper", Bot: true, Username: "helper_bot"},
		&tg.User{ID: 1000005, AccessHash: 15, Min: true, FirstName: "Min"},
		&tg.User{ID: 1000006, AccessHash: 16, Deleted: true},
		&tg.User{ID: 1000007, AccessHash: 17, FirstName: "Multi", Usernames: []tg.Username{{Username: "inactive"}, {Username: "multi", Active: true}}},
		&tg.UserEmpty{ID: 1000008},
	}
	chats := []tg.ChatClass{
		&tg.Chat{ID: 3000001, Title: "Book club"},
		&tg.ChatForbidden{ID: 3000002, Title: "Old group"},
		&tg.Channel{ID: 2000001, AccessHash: 21, Title: "Ada fans", Megagroup: true, Forum: true},
		&tg.Channel{ID: 2000002, AccessHash: 22, Title: "Supergroup", Megagroup: true, Username: "super"},
		&tg.Channel{ID: 2000003, AccessHash: 23, Title: "News", Broadcast: true},
		&tg.Channel{ID: 2000004, AccessHash: 24, Title: "Min channel", Broadcast: true, Min: true},
		&tg.ChannelForbidden{ID: 2000005, AccessHash: 25, Title: "Banned", Megagroup: true},
		&tg.ChatEmpty{ID: 3000003},
	}
	got := map[string]StoredPeer{}
	for _, p := range peersFromLists(users, chats) {
		got[p.PeerID] = p
	}
	want := map[string]StoredPeer{
		"user:1000001":    {PeerRef{"user", selfID, 10}, PeerRecord{"user:1000001", "saved_messages", "Saved Messages", "", "", false}},
		"user:1000002":    {PeerRef{"user", 1000002, 11}, PeerRecord{"user:1000002", "user", "Ada Lovelace", "ada", "15550000002", true}},
		"user:1000004":    {PeerRef{"user", 1000004, 14}, PeerRecord{"user:1000004", "bot", "Helper", "helper_bot", "", false}},
		"user:1000005":    {PeerRef{"user", 1000005, 0}, PeerRecord{"user:1000005", "user", "Min", "", "", false}},
		"user:1000006":    {PeerRef{"user", 1000006, 16}, PeerRecord{"user:1000006", "user", "Deleted Account", "", "", false}},
		"user:1000007":    {PeerRef{"user", 1000007, 17}, PeerRecord{"user:1000007", "user", "Multi", "multi", "", false}},
		"chat:3000001":    {PeerRef{"chat", 3000001, 0}, PeerRecord{"chat:3000001", "group", "Book club", "", "", false}},
		"chat:3000002":    {PeerRef{"chat", 3000002, 0}, PeerRecord{"chat:3000002", "group", "Old group", "", "", false}},
		"channel:2000001": {PeerRef{"channel", 2000001, 21}, PeerRecord{"channel:2000001", "forum", "Ada fans", "", "", false}},
		"channel:2000002": {PeerRef{"channel", 2000002, 22}, PeerRecord{"channel:2000002", "supergroup", "Supergroup", "super", "", false}},
		"channel:2000003": {PeerRef{"channel", 2000003, 23}, PeerRecord{"channel:2000003", "channel", "News", "", "", false}},
		"channel:2000004": {PeerRef{"channel", 2000004, 0}, PeerRecord{"channel:2000004", "channel", "Min channel", "", "", false}},
		"channel:2000005": {PeerRef{"channel", 2000005, 25}, PeerRecord{"channel:2000005", "supergroup", "Banned", "", "", false}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d peers, want %d: %+v", len(got), len(want), got)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s:\n got  %+v\n want %+v", id, got[id], w)
		}
	}

	entities := tg.Entities{
		Users:    map[int64]*tg.User{1000002: users[1].(*tg.User)},
		Chats:    map[int64]*tg.Chat{3000001: chats[0].(*tg.Chat)},
		Channels: map[int64]*tg.Channel{2000003: chats[4].(*tg.Channel)},
	}
	if peers := peersFromEntities(entities); len(peers) != 3 {
		t.Fatalf("peersFromEntities = %+v", peers)
	}
}

func TestPeerIDs(t *testing.T) {
	cases := map[string]tg.PeerClass{
		"user:5":    &tg.PeerUser{UserID: 5},
		"chat:6":    &tg.PeerChat{ChatID: 6},
		"channel:7": &tg.PeerChannel{ChannelID: 7},
		"":          nil,
	}
	for want, peer := range cases {
		if got := peerID(peer); got != want {
			t.Errorf("peerID(%v) = %q, want %q", peer, got, want)
		}
	}
	inputs := map[PeerRef]tg.InputPeerClass{
		{Type: "user", ID: selfID, AccessHash: 10}: &tg.InputPeerUser{UserID: selfID, AccessHash: 10},
		{Type: "chat", ID: 6}:                      &tg.InputPeerChat{ChatID: 6},
		{Type: "channel", ID: 7, AccessHash: 8}:    &tg.InputPeerChannel{ChannelID: 7, AccessHash: 8},
	}
	for ref, want := range inputs {
		if got := inputPeer(ref); got.String() != want.String() {
			t.Errorf("inputPeer(%+v) = %v, want %v", ref, got, want)
		}
	}
}

func document(mime string, size int64, attrs ...tg.DocumentAttributeClass) *tg.Document {
	return &tg.Document{ID: 1, MimeType: mime, Size: size, Attributes: attrs}
}

func TestConvertMessages(t *testing.T) {
	date := int(at(1).Unix())
	private := &tg.PeerUser{UserID: 1000002}
	cases := map[string]struct {
		msg  tg.MessageClass
		want CachedMessage
	}{
		"incoming private text": {
			&tg.Message{ID: 5, PeerID: private, Date: date, Message: "Hello"},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "5", SenderID: "user:1000002", Text: "Hello", Date: at(1)}},
		},
		"outgoing private": {
			&tg.Message{ID: 6, PeerID: private, Date: date, Message: "Hi", Out: true, EditDate: date + 60},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "6", SenderID: "user:1000001", Text: "Hi", Date: at(1), EditDate: ptr(at(2)), Outgoing: true}},
		},
		"group reply in topic": {
			&tg.Message{ID: 7, PeerID: &tg.PeerChannel{ChannelID: 2000001}, FromID: &tg.PeerUser{UserID: 1000003}, Date: date, Message: "in a topic",
				ReplyTo: &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 40, ReplyToTopID: 30}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "channel:2000001", MessageID: "7", SenderID: "user:1000003", Text: "in a topic", Date: at(1), ReplyTo: "40", TopicID: "30"}},
		},
		"topic root reply": {
			&tg.Message{ID: 8, PeerID: &tg.PeerChannel{ChannelID: 2000001}, Date: date, ReplyTo: &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 30}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "channel:2000001", MessageID: "8", SenderID: "channel:2000001", Date: at(1), ReplyTo: "30", TopicID: "30"}},
		},
		"voice": {
			&tg.Message{ID: 9, PeerID: private, Date: date, Media: &tg.MessageMediaDocument{Voice: true,
				Document: document("audio/ogg", 2048, &tg.DocumentAttributeAudio{Voice: true, Duration: 7})}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "9", SenderID: "user:1000002", Date: at(1),
				MediaType: "voice", MediaMIME: "audio/ogg", MediaSize: 2048, MediaDuration: 7}},
		},
		"audio file": {
			&tg.Message{ID: 10, PeerID: private, Date: date, Message: "song", Media: &tg.MessageMediaDocument{
				Document: document("audio/mpeg", 4096, &tg.DocumentAttributeAudio{Duration: 200}, &tg.DocumentAttributeFilename{FileName: "song.mp3"})}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "10", SenderID: "user:1000002", Text: "song", Date: at(1),
				MediaType: "audio", MediaName: "song.mp3", MediaMIME: "audio/mpeg", MediaSize: 4096, MediaDuration: 200}},
		},
		"video note": {
			&tg.Message{ID: 11, PeerID: private, Date: date, Media: &tg.MessageMediaDocument{Round: true,
				Document: document("video/mp4", 999, &tg.DocumentAttributeVideo{RoundMessage: true, Duration: 4.2})}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "11", SenderID: "user:1000002", Date: at(1),
				MediaType: "video_note", MediaMIME: "video/mp4", MediaSize: 999, MediaDuration: 5}},
		},
		"document": {
			&tg.Message{ID: 12, PeerID: private, Date: date, Media: &tg.MessageMediaDocument{
				Document: document("application/pdf", 100, &tg.DocumentAttributeFilename{FileName: "report.pdf"})}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "12", SenderID: "user:1000002", Date: at(1),
				MediaType: "document", MediaName: "report.pdf", MediaMIME: "application/pdf", MediaSize: 100}},
		},
		"sticker": {
			&tg.Message{ID: 13, PeerID: private, Date: date, Media: &tg.MessageMediaDocument{
				Document: document("image/webp", 50, &tg.DocumentAttributeSticker{Alt: "🙂"})}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "13", SenderID: "user:1000002", Date: at(1),
				MediaType: "sticker", MediaMIME: "image/webp", MediaSize: 50}},
		},
		"photo": {
			&tg.Message{ID: 14, PeerID: private, Date: date, Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1}}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "14", SenderID: "user:1000002", Date: at(1),
				MediaType: "photo", MediaMIME: "image/jpeg"}},
		},
		"link preview is not media": {
			&tg.Message{ID: 15, PeerID: private, Date: date, Message: "https://example.com", Media: &tg.MessageMediaWebPage{}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "15", SenderID: "user:1000002", Text: "https://example.com", Date: at(1)}},
		},
		"poll": {
			&tg.Message{ID: 16, PeerID: private, Date: date, Media: &tg.MessageMediaPoll{}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "16", SenderID: "user:1000002", Date: at(1), MediaType: "other"}},
		},
		"self-destructing message": {
			&tg.Message{ID: 17, PeerID: private, Date: date, Message: "gone soon", TTLPeriod: 86400},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "17", SenderID: "user:1000002", Text: "gone soon", Date: at(1)}, Expiring: true},
		},
		"view-once photo": {
			&tg.Message{ID: 18, PeerID: private, Date: date, Media: &tg.MessageMediaPhoto{TTLSeconds: 10}},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "user:1000002", MessageID: "18", SenderID: "user:1000002", Date: at(1), MediaType: "photo", MediaMIME: "image/jpeg"}, Expiring: true},
		},
		"channel post": {
			&tg.Message{ID: 19, PeerID: &tg.PeerChannel{ChannelID: 2000003}, Post: true, Date: date, Message: "news"},
			CachedMessage{MessageRecord: MessageRecord{ChatID: "channel:2000003", MessageID: "19", SenderID: "channel:2000003", Text: "news", Date: at(1)}},
		},
	}
	for name, c := range cases {
		got, ok := cachedMessage(c.msg, selfID)
		if !ok || !equalCached(got, c.want) {
			t.Errorf("%s:\n got  %+v (ok %v)\n want %+v", name, got, ok, c.want)
		}
	}
	for name, skipped := range map[string]tg.MessageClass{
		"empty":   &tg.MessageEmpty{ID: 1},
		"service": &tg.MessageService{ID: 2, PeerID: private, Date: date, Action: &tg.MessageActionChatCreate{}},
	} {
		if _, ok := cachedMessage(skipped, selfID); ok {
			t.Errorf("%s message converted", name)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func equalCached(a, b CachedMessage) bool {
	if (a.EditDate == nil) != (b.EditDate == nil) || (a.EditDate != nil && !a.EditDate.Equal(*b.EditDate)) {
		return false
	}
	a.EditDate, b.EditDate = nil, nil
	return a.Date.Equal(b.Date) && func() bool { a.Date, b.Date = time.Time{}, time.Time{}; return a == b }()
}
