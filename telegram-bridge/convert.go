package main

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
)

// Conversions between Telegram's API types and the bridge's records.

func peerID(p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		return "user:" + strconv.FormatInt(p.UserID, 10)
	case *tg.PeerChat:
		return "chat:" + strconv.FormatInt(p.ChatID, 10)
	case *tg.PeerChannel:
		return "channel:" + strconv.FormatInt(p.ChannelID, 10)
	}
	return ""
}

func inputPeer(ref PeerRef) tg.InputPeerClass {
	switch ref.Type {
	case "user":
		return &tg.InputPeerUser{UserID: ref.ID, AccessHash: ref.AccessHash}
	case "chat":
		return &tg.InputPeerChat{ChatID: ref.ID}
	case "channel":
		return &tg.InputPeerChannel{ChannelID: ref.ID, AccessHash: ref.AccessHash}
	}
	return &tg.InputPeerEmpty{}
}

func peersFromEntities(e tg.Entities) []StoredPeer {
	var users []tg.UserClass
	var chats []tg.ChatClass
	for _, u := range e.Users {
		users = append(users, u)
	}
	for _, c := range e.Chats {
		chats = append(chats, c)
	}
	for _, c := range e.Channels {
		chats = append(chats, c)
	}
	return peersFromLists(users, chats)
}

// peersFromLists converts the users and chats that come with most API results.
// A "min" constructor's access hash cannot address the peer, so it is not stored.
func peersFromLists(users []tg.UserClass, chats []tg.ChatClass) []StoredPeer {
	var peers []StoredPeer
	for _, u := range users {
		if u, ok := u.(*tg.User); ok {
			peers = append(peers, userPeer(u))
		}
	}
	for _, c := range chats {
		switch c := c.(type) {
		case *tg.Chat:
			peers = append(peers, groupPeer(c.ID, c.Title))
		case *tg.ChatForbidden:
			peers = append(peers, groupPeer(c.ID, c.Title))
		case *tg.Channel:
			kind := channelKind(c.Broadcast, c.Forum)
			hash := c.AccessHash
			if c.Min {
				hash = 0
			}
			peers = append(peers, channelPeer(c.ID, hash, kind, c.Title, activeUsername(c.Username, c.Usernames)))
		case *tg.ChannelForbidden:
			peers = append(peers, channelPeer(c.ID, c.AccessHash, channelKind(c.Broadcast, false), c.Title, ""))
		}
	}
	return peers
}

func userPeer(u *tg.User) StoredPeer {
	p := StoredPeer{Ref: PeerRef{Type: "user", ID: u.ID, AccessHash: u.AccessHash}}
	p.PeerID = "user:" + strconv.FormatInt(u.ID, 10)
	p.Name = strings.TrimSpace(u.FirstName + " " + u.LastName)
	p.Username, p.Phone, p.IsContact = activeUsername(u.Username, u.Usernames), u.Phone, u.Contact
	switch {
	case u.Self:
		p.Kind, p.Name = "saved_messages", "Saved Messages"
	case u.Bot:
		p.Kind = "bot"
	default:
		p.Kind = "user"
	}
	if u.Deleted {
		p.Name = "Deleted Account"
	}
	if u.Min {
		p.Ref.AccessHash = 0
	}
	return p
}

func groupPeer(id int64, title string) StoredPeer {
	p := StoredPeer{Ref: PeerRef{Type: "chat", ID: id}}
	p.PeerID, p.Kind, p.Name = "chat:"+strconv.FormatInt(id, 10), "group", title
	return p
}

func channelPeer(id, hash int64, kind, title, username string) StoredPeer {
	p := StoredPeer{Ref: PeerRef{Type: "channel", ID: id, AccessHash: hash}}
	p.PeerID, p.Kind, p.Name, p.Username = "channel:"+strconv.FormatInt(id, 10), kind, title, username
	return p
}

func channelKind(broadcast, forum bool) string {
	switch {
	case broadcast:
		return "channel"
	case forum:
		return "forum"
	}
	return "supergroup"
}

// activeUsername returns the main username, or the first active collectible one.
func activeUsername(main string, all []tg.Username) string {
	if main != "" {
		return main
	}
	for _, u := range all {
		if u.Active {
			return u.Username
		}
	}
	return ""
}

// cachedMessage converts an ordinary message. Service messages (joins, pins…) and empty ones are skipped.
func cachedMessage(msg tg.MessageClass, selfID int64) (CachedMessage, bool) {
	m, ok := msg.(*tg.Message)
	if !ok {
		return CachedMessage{}, false
	}
	chat := peerID(m.PeerID)
	r := MessageRecord{
		ChatID: chat, MessageID: strconv.Itoa(m.ID), Text: m.Message,
		Date: time.Unix(int64(m.Date), 0).UTC(), Outgoing: m.Out,
	}
	switch {
	case m.FromID != nil:
		r.SenderID = peerID(m.FromID)
	case m.Out:
		r.SenderID = "user:" + strconv.FormatInt(selfID, 10)
	default: // private chats and channel posts: the peer itself
		r.SenderID = chat
	}
	if m.EditDate > 0 {
		edited := time.Unix(int64(m.EditDate), 0).UTC()
		r.EditDate = &edited
	}
	if reply, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && reply.ReplyToMsgID > 0 {
		r.ReplyTo = strconv.Itoa(reply.ReplyToMsgID)
		if reply.ForumTopic {
			topic := reply.ReplyToTopID
			if topic == 0 {
				topic = reply.ReplyToMsgID // a reply to the topic's first message
			}
			r.TopicID = strconv.Itoa(topic)
		}
	}
	expiring := m.TTLPeriod > 0
	switch media := m.Media.(type) {
	case nil, *tg.MessageMediaEmpty, *tg.MessageMediaWebPage:
	case *tg.MessageMediaPhoto:
		r.MediaType, r.MediaMIME = "photo", "image/jpeg"
		expiring = expiring || media.TTLSeconds > 0
	case *tg.MessageMediaDocument:
		if doc, ok := media.Document.(*tg.Document); ok {
			describeDocument(&r, doc)
		} else {
			r.MediaType = "document"
		}
		expiring = expiring || media.TTLSeconds > 0
	default:
		r.MediaType = "other"
	}
	return CachedMessage{MessageRecord: r, Expiring: expiring}, true
}

// describeDocument classifies a document from its attributes.
func describeDocument(r *MessageRecord, doc *tg.Document) {
	r.MediaType, r.MediaMIME, r.MediaSize = "document", doc.MimeType, doc.Size
	for _, attr := range doc.Attributes {
		switch a := attr.(type) {
		case *tg.DocumentAttributeFilename:
			r.MediaName = a.FileName
		case *tg.DocumentAttributeAudio:
			r.MediaType, r.MediaDuration = "audio", a.Duration
			if a.Voice {
				r.MediaType = "voice"
			}
		case *tg.DocumentAttributeVideo:
			r.MediaType, r.MediaDuration = "video", int(math.Ceil(a.Duration))
			if a.RoundMessage {
				r.MediaType = "video_note"
			}
		case *tg.DocumentAttributeSticker:
			r.MediaType = "sticker"
		}
	}
}
