package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// The read tools ask Telegram when the bridge is connected and fall back to the
// local cache otherwise. Every result says where it came from; a cached answer
// can be incomplete, and an empty one never proves that no messages exist.

const (
	defaultLimit      = 20
	maxLimit          = 100
	maxContext        = 10
	maxContextMatches = 20 // each match with context costs one more Telegram request
	maxQueryBytes     = 1024
	shortFloodWait    = 5 * time.Second
)

var (
	usernamePattern = regexp.MustCompile(`^@([A-Za-z0-9_]{4,32})$`)
	phonePattern    = regexp.MustCompile(`^\+([1-9][0-9]{6,14})$`)

	errUnknownPeer = userError(ErrNotFound, "Unknown chat or contact: find its chat_id or peer_id with list_chats or search_contacts first.")
)

const (
	noteOffline   = "Telegram is not connected: showing only what is cached on this computer. Other messages may exist."
	noteCrossChat = "Telegram cannot list messages across all chats: showing messages cached on this computer, which may be incomplete. Pass chat_id or query to ask Telegram."
	noteSync      = "The chat list has not been fully read from Telegram yet: some chats may be missing."
	noteCommon    = "Only groups and channels you have in common with this contact are visible; Telegram does not reveal their other memberships."
)

// Request types of the read tools, also used as the MCP input schemas. Pointers tell
// an omitted field from an explicit zero or false; omitempty marks optional fields.
type (
	ContactFilter struct {
		Query string `json:"query" jsonschema:"text to match against names, usernames and phone numbers"`
	}
	MessageFilter struct {
		ChatID         string `json:"chat_id,omitempty" jsonschema:"only messages in this chat (chat_id from list_chats)"`
		Query          string `json:"query,omitempty" jsonschema:"only messages containing this text"`
		SenderID       string `json:"sender_id,omitempty" jsonschema:"only messages from this user (peer_id); needs chat_id"`
		After          string `json:"after,omitempty" jsonschema:"only messages after this ISO-8601 time or date"`
		Before         string `json:"before,omitempty" jsonschema:"only messages before this ISO-8601 time or date"`
		Cursor         string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page, with the same filters"`
		Limit          *int   `json:"limit,omitempty" jsonschema:"maximum number of matches, 1-100 (default 20)"`
		IncludeContext *bool  `json:"include_context,omitempty" jsonschema:"also return messages around each match (default false; at most 20 matches)"`
		ContextBefore  *int   `json:"context_before,omitempty" jsonschema:"messages before each match, 0-10 (default 1)"`
		ContextAfter   *int   `json:"context_after,omitempty" jsonschema:"messages after each match, 0-10 (default 1)"`
	}
	ChatFilter struct {
		Query              string `json:"query,omitempty" jsonschema:"only chats whose name or username contains this text"`
		SortBy             string `json:"sort_by,omitempty" jsonschema:"last_active (default) or name"`
		Cursor             string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page, with the same filters"`
		Limit              *int   `json:"limit,omitempty" jsonschema:"maximum number of chats, 1-100 (default 20)"`
		IncludeArchived    *bool  `json:"include_archived,omitempty" jsonschema:"also list archived chats (default false)"`
		IncludeLastMessage *bool  `json:"include_last_message,omitempty" jsonschema:"include each chat's latest cached message (default true)"`
	}
	ChatRequest struct {
		ChatID             string `json:"chat_id" jsonschema:"the chat's chat_id"`
		IncludeLastMessage *bool  `json:"include_last_message,omitempty" jsonschema:"include the latest message (default true)"`
	}
	DirectChatRequest struct {
		Contact string `json:"contact" jsonschema:"a user's peer_id (user:<id>), @username, or phone number with country code (+<digits>)"`
	}
	ContactChatsRequest struct {
		ContactID string `json:"contact_id" jsonschema:"the user's peer_id (user:<id>)"`
		Limit     *int   `json:"limit,omitempty" jsonschema:"maximum number of shared groups, 1-100 (default 20)"`
	}
	InteractionRequest struct {
		ContactID string `json:"contact_id" jsonschema:"the user's peer_id (user:<id>)"`
	}
	ContextRequest struct {
		ChatID    string `json:"chat_id" jsonschema:"the chat containing the message"`
		MessageID string `json:"message_id" jsonschema:"the message ID"`
		Before    *int   `json:"before,omitempty" jsonschema:"messages before, 0-10 (default 5)"`
		After     *int   `json:"after,omitempty" jsonschema:"messages after, 0-10 (default 5)"`
	}
)

// Results of the read tools. Source is "telegram" or "cache".
type (
	ContactsResult struct {
		Contacts []PeerRecord `json:"contacts"`
		Source   string       `json:"source"`
	}
	MessagesResult struct {
		Messages   []MessageRecord  `json:"messages"`
		NextCursor string           `json:"next_cursor,omitempty"`
		Source     string           `json:"source"`
		Note       string           `json:"note,omitempty"`
		MarkedRead bool             `json:"marked_read,omitempty" jsonschema:"the chat was marked read up to these messages, as opening it in a Telegram app does"`
		Sponsored  *SponsoredRecord `json:"sponsored,omitempty" jsonschema:"the sponsored message Telegram shows in this channel; show it with the channel's posts, labeled as sponsored"`
	}
	// SponsoredRecord is a sponsored message of a channel. Telegram's API terms require clients that show channel posts to show it too.
	SponsoredRecord struct {
		Title          string `json:"title"`
		Text           string `json:"text"`
		URL            string `json:"url,omitempty"`
		ButtonText     string `json:"button_text,omitempty"`
		SponsorInfo    string `json:"sponsor_info,omitempty"`
		AdditionalInfo string `json:"additional_info,omitempty"`
		Recommended    bool   `json:"recommended,omitempty"`
	}
	ChatsResult struct {
		Chats        []ChatRecord `json:"chats"`
		NextCursor   string       `json:"next_cursor,omitempty"`
		Source       string       `json:"source"`
		Note         string       `json:"note,omitempty"`
		SyncComplete bool         `json:"sync_complete"`
	}
	ChatResult struct {
		Chat   *ChatRecord `json:"chat" jsonschema:"the chat, or null if not found"`
		Source string      `json:"source"`
	}
	MessageResult struct {
		Message *MessageRecord `json:"message" jsonschema:"the message, or null if none"`
		Source  string         `json:"source"`
	}
	ContextResult struct {
		Message MessageRecord   `json:"message"`
		Before  []MessageRecord `json:"before"`
		After   []MessageRecord `json:"after"`
		Source  string          `json:"source"`
	}
)

// Read answers one of the eight read tools. Unknown tools or arguments fail with ErrInvalidRequest.
func (r *Runtime) Read(ctx context.Context, tool string, request json.RawMessage) (any, error) {
	switch tool {
	case "search_contacts":
		return readWith(request, func(f ContactFilter) (any, error) { return r.searchContacts(ctx, f) })
	case "list_messages":
		return readWith(request, func(f MessageFilter) (any, error) { return r.listMessages(ctx, f) })
	case "list_chats":
		return readWith(request, func(f ChatFilter) (any, error) { return r.listChats(ctx, f) })
	case "get_chat":
		return readWith(request, func(q ChatRequest) (any, error) { return r.getChat(ctx, q) })
	case "get_direct_chat_by_contact":
		return readWith(request, func(q DirectChatRequest) (any, error) { return r.directChat(ctx, q.Contact) })
	case "get_contact_chats":
		return readWith(request, func(q ContactChatsRequest) (any, error) { return r.contactChats(ctx, q) })
	case "get_last_interaction":
		return readWith(request, func(q InteractionRequest) (any, error) { return r.lastInteraction(ctx, q.ContactID) })
	case "get_message_context":
		return readWith(request, func(q ContextRequest) (any, error) { return r.messageContext(ctx, q) })
	}
	return nil, ErrInvalidRequest
}

func readWith[T any](request json.RawMessage, query func(T) (any, error)) (any, error) {
	var args T
	decoder := json.NewDecoder(bytes.NewReader(request))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return nil, ErrInvalidRequest
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, ErrInvalidRequest
	}
	return query(args)
}

func (r *Runtime) online() bool {
	return r.api != nil && r.Status().Connected
}

func sourceName(online bool) string {
	if online {
		return "telegram"
	}
	return "cache"
}

// telegramCall runs a read request, waits out one short FLOOD_WAIT, and maps Telegram's errors.
func (r *Runtime) telegramCall(ctx context.Context, call func() error) error {
	err := call()
	if wait, ok := tgerr.AsFloodWait(err); ok && wait <= shortFloodWait {
		if err := r.sleep(ctx, wait); err != nil {
			return err
		}
		err = call()
	}
	return readError(err)
}

func readError(err error) error {
	if err == nil {
		return nil
	}
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return userError(ErrRateLimited, fmt.Sprintf("Telegram limits how fast this account can make requests: try again in %d seconds.", int(wait.Seconds())))
	}
	if tgerr.Is(err, "CHANNEL_PRIVATE", "CHANNEL_INVALID", "CHAT_ID_INVALID", "PEER_ID_INVALID", "USER_ID_INVALID", "MSG_ID_INVALID") {
		return userError(ErrNotFound, "This chat or message is not accessible to this account.")
	}
	if rpc, ok := tgerr.As(err); ok && rpc.Code == 400 {
		return ErrInvalidRequest
	}
	return err
}

// knownPeer returns a cached peer. Addressing a user or channel in a request also needs its access hash.
func (r *Runtime) knownPeer(ctx context.Context, peerID string, addressable bool) (StoredPeer, error) {
	if !peerIDPattern.MatchString(peerID) {
		return StoredPeer{}, ErrInvalidRequest
	}
	p, err := r.store.Peer(ctx, peerID)
	if err == ErrNotFound || (err == nil && addressable && p.Ref.Type != "chat" && p.Ref.AccessHash == 0) {
		return StoredPeer{}, errUnknownPeer
	}
	return p, err
}

// listCursor is the opaque next_cursor: Telegram's offsets, or the cache's position.
type listCursor struct {
	OffsetID int    `json:"o,omitempty"`
	Rate     int    `json:"r,omitempty"`
	PeerID   string `json:"p,omitempty"`
	Date     int64  `json:"d,omitempty"`
	Offset   int    `json:"n,omitempty"`
}

func encodeCursor(c listCursor) string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeCursor(s string) (listCursor, error) {
	var c listCursor
	if s == "" {
		return c, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(s) > 256 || decodeStrict(data, &c) != nil || c.OffsetID < 0 || c.Offset < 0 || c.Offset > maxLimit*1000 ||
		(c.PeerID != "" && !peerIDPattern.MatchString(c.PeerID)) {
		return listCursor{}, ErrInvalidRequest
	}
	return c, nil
}

func limitOf(limit *int) (int, error) {
	if limit == nil {
		return defaultLimit, nil
	}
	if *limit < 1 || *limit > maxLimit {
		return 0, ErrInvalidRequest
	}
	return *limit, nil
}

// contextSize returns the requested size, the default when omitted, or -1 when out of range.
func contextSize(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	if *value < 0 || *value > maxContext {
		return -1
	}
	return *value
}

// parseUserTime accepts ISO-8601 timestamps with or without a zone, and plain dates (UTC).
func parseUserTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if !utf8.ValidString(value) || len(value) > 64 {
		return time.Time{}, ErrInvalidRequest
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, nil
		}
	}
	return time.Time{}, ErrInvalidRequest
}

func unixOrZero(t time.Time) int {
	if t.IsZero() {
		return 0
	}
	return int(t.Unix())
}

// messagesFrom caches a page of messages with the peers that came with it and returns them as records.
func (r *Runtime) messagesFrom(ctx context.Context, res tg.MessagesMessagesClass) ([]MessageRecord, int, error) {
	records := []MessageRecord{}
	page, ok := res.AsModified()
	if !ok {
		return records, 0, nil
	}
	peers := peersFromLists(page.GetUsers(), page.GetChats())
	if err := r.store.UpsertPeers(ctx, peers); err != nil {
		return nil, 0, err
	}
	names := map[string]string{}
	for _, p := range peers {
		names[p.PeerID] = p.Name
	}
	var cached []CachedMessage
	for _, msg := range page.GetMessages() {
		m, ok := cachedMessage(msg, r.AccountID())
		if !ok {
			continue
		}
		cached = append(cached, m)
		rec := m.MessageRecord
		rec.ChatName, rec.SenderName = r.peerName(ctx, names, rec.ChatID), r.peerName(ctx, names, rec.SenderID)
		if rec.Outgoing {
			rec.SenderName = "You" // not the name of the user's Saved Messages chat
		}
		records = append(records, rec)
	}
	if err := r.store.UpsertMessages(ctx, cached); err != nil {
		return nil, 0, err
	}
	rate := 0
	if slice, ok := res.(*tg.MessagesMessagesSlice); ok {
		rate, _ = slice.GetNextRate()
	}
	return records, rate, nil
}

func (r *Runtime) peerName(ctx context.Context, names map[string]string, id string) string {
	if name, ok := names[id]; ok {
		return name
	}
	if p, err := r.store.Peer(ctx, id); err == nil {
		return p.Name
	}
	return ""
}

func (r *Runtime) searchContacts(ctx context.Context, f ContactFilter) (ContactsResult, error) {
	query := strings.TrimSpace(f.Query)
	if query == "" || len(query) > maxQueryBytes {
		return ContactsResult{}, ErrInvalidRequest
	}
	online := r.online()
	var remote []string
	if online {
		var found *tg.ContactsFound
		err := r.telegramCall(ctx, func() (err error) {
			found, err = r.api.ContactsSearch(ctx, &tg.ContactsSearchRequest{Q: query, Limit: defaultLimit})
			return err
		})
		if err != nil {
			return ContactsResult{}, err
		}
		if err := r.store.UpsertPeers(ctx, peersFromLists(found.Users, found.Chats)); err != nil {
			return ContactsResult{}, err
		}
		for _, p := range append(found.MyResults, found.Results...) {
			if _, ok := p.(*tg.PeerUser); ok {
				remote = append(remote, peerID(p))
			}
		}
	}
	local, err := r.store.FindPeers(ctx, query, true, 50)
	if err != nil {
		return ContactsResult{}, err
	}
	contacts := []PeerRecord{}
	seen := map[string]bool{}
	add := func(p StoredPeer) {
		if !seen[p.PeerID] {
			seen[p.PeerID] = true
			contacts = append(contacts, p.PeerRecord)
		}
	}
	for _, p := range local {
		add(p)
	}
	for _, id := range remote {
		if p, err := r.store.Peer(ctx, id); err == nil {
			add(p)
		}
	}
	return ContactsResult{Contacts: contacts, Source: sourceName(online)}, nil
}

func (r *Runtime) listMessages(ctx context.Context, f MessageFilter) (MessagesResult, error) {
	limit, err := limitOf(f.Limit)
	before, after := contextSize(f.ContextBefore, 1), contextSize(f.ContextAfter, 1)
	withContext := f.IncludeContext != nil && *f.IncludeContext
	if err != nil || before < 0 || after < 0 || len(f.Query) > maxQueryBytes || (withContext && limit > maxContextMatches) {
		return MessagesResult{}, ErrInvalidRequest
	}
	cursor, err := decodeCursor(f.Cursor)
	if err != nil {
		return MessagesResult{}, err
	}
	since, errAfter := parseUserTime(f.After)
	until, errBefore := parseUserTime(f.Before)
	if errAfter != nil || errBefore != nil || (f.SenderID != "" && !peerIDPattern.MatchString(f.SenderID)) {
		return MessagesResult{}, ErrInvalidRequest
	}
	online := r.online()
	var chat, sender *StoredPeer
	if f.ChatID != "" {
		p, err := r.knownPeer(ctx, f.ChatID, online)
		if err != nil {
			return MessagesResult{}, err
		}
		chat = &p
	}
	if f.SenderID != "" {
		p, err := r.knownPeer(ctx, f.SenderID, online)
		if err != nil {
			return MessagesResult{}, userError(ErrNotFound, "Unknown sender: find the sender's peer_id with search_contacts first.")
		}
		sender = &p
	}
	switch {
	case !online:
		return r.cachedMessages(ctx, f, since, until, cursor, limit, noteOffline)
	case chat == nil && f.Query == "":
		return r.cachedMessages(ctx, f, since, until, cursor, limit, noteCrossChat)
	case chat == nil && sender != nil:
		return MessagesResult{}, userError(ErrInvalidRequest, "sender_id needs chat_id: Telegram filters by sender only within one chat.")
	}

	history := chat != nil && f.Query == "" && sender == nil && since.IsZero() && until.IsZero()
	var res tg.MessagesMessagesClass
	err = r.telegramCall(ctx, func() (err error) {
		switch {
		case history:
			res, err = r.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: inputPeer(chat.Ref), OffsetID: cursor.OffsetID, Limit: limit})
		case chat != nil:
			req := &tg.MessagesSearchRequest{Peer: inputPeer(chat.Ref), Q: f.Query, Filter: &tg.InputMessagesFilterEmpty{},
				MinDate: unixOrZero(since), MaxDate: unixOrZero(until), OffsetID: cursor.OffsetID, Limit: limit}
			if sender != nil {
				req.SetFromID(inputPeer(sender.Ref))
			}
			res, err = r.api.MessagesSearch(ctx, req)
		default:
			offsetPeer := tg.InputPeerClass(&tg.InputPeerEmpty{})
			if p, err := r.store.Peer(ctx, cursor.PeerID); cursor.PeerID != "" && err == nil {
				offsetPeer = inputPeer(p.Ref)
			}
			res, err = r.api.MessagesSearchGlobal(ctx, &tg.MessagesSearchGlobalRequest{Q: f.Query, Filter: &tg.InputMessagesFilterEmpty{},
				MinDate: unixOrZero(since), MaxDate: unixOrZero(until), OffsetRate: cursor.Rate, OffsetPeer: offsetPeer, OffsetID: cursor.OffsetID, Limit: limit})
		}
		return err
	})
	if err != nil {
		return MessagesResult{}, err
	}
	messages, rate, err := r.messagesFrom(ctx, res)
	if err != nil {
		return MessagesResult{}, err
	}
	result := MessagesResult{Messages: messages, Source: "telegram"}
	if len(messages) == limit {
		last := messages[len(messages)-1]
		next := listCursor{OffsetID: atoiOrZero(last.MessageID)}
		if chat == nil {
			next.Rate, next.PeerID = rate, last.ChatID
		}
		result.NextCursor = encodeCursor(next)
	}
	// Reading a chat's latest messages is opening it: mark it read and, for a channel, show its sponsored message.
	if history && cursor.OffsetID == 0 && len(messages) > 0 {
		latest := 0
		for _, m := range messages {
			latest = max(latest, atoiOrZero(m.MessageID))
		}
		result.MarkedRead = r.markRead(ctx, *chat, latest)
		if chat.Kind == "channel" {
			result.Sponsored = r.sponsored(ctx, *chat)
		}
	}
	if withContext {
		if result.Messages, err = r.withContext(ctx, messages, before, after); err != nil {
			return MessagesResult{}, err
		}
	}
	return result, nil
}

// markRead marks a chat read up to maxID, as a Telegram app does when the chat is opened:
// Telegram's API terms forbid clients that hide reads. A failure never fails the read itself.
func (r *Runtime) markRead(ctx context.Context, chat StoredPeer, maxID int) bool {
	var err error
	if chat.Ref.Type == "channel" {
		_, err = r.api.ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{
			Channel: &tg.InputChannel{ChannelID: chat.Ref.ID, AccessHash: chat.Ref.AccessHash}, MaxID: maxID})
	} else {
		_, err = r.api.MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{Peer: inputPeer(chat.Ref), MaxID: maxID})
	}
	if err != nil {
		r.logger.Warn("could not mark a chat as read", "error", redact(err.Error()))
		return false
	}
	return true
}

// sponsored returns the channel's sponsored message, if Telegram has one, and records that it was shown.
func (r *Runtime) sponsored(ctx context.Context, chat StoredPeer) *SponsoredRecord {
	res, err := r.api.MessagesGetSponsoredMessages(ctx, &tg.MessagesGetSponsoredMessagesRequest{Peer: inputPeer(chat.Ref)})
	if err != nil {
		r.logger.Warn("could not get the channel's sponsored message", "error", redact(err.Error()))
		return nil
	}
	list, ok := res.(*tg.MessagesSponsoredMessages)
	if !ok || len(list.Messages) == 0 {
		return nil
	}
	m := list.Messages[0]
	if _, err := r.api.MessagesViewSponsoredMessage(ctx, m.RandomID); err != nil {
		r.logger.Warn("could not record the sponsored message as viewed", "error", redact(err.Error()))
	}
	return &SponsoredRecord{Title: m.Title, Text: m.Message, URL: m.URL, ButtonText: m.ButtonText,
		SponsorInfo: m.SponsorInfo, AdditionalInfo: m.AdditionalInfo, Recommended: m.Recommended}
}

func (r *Runtime) cachedMessages(ctx context.Context, f MessageFilter, since, until time.Time, cursor listCursor, limit int, note string) (MessagesResult, error) {
	q := MessageQuery{ChatID: f.ChatID, SenderID: f.SenderID, Query: f.Query, After: since, Before: until, Limit: limit}
	if cursor.PeerID != "" {
		q.Cursor = &CacheCursor{Date: cursor.Date, ChatID: cursor.PeerID, MessageID: cursor.OffsetID}
	}
	messages, err := r.store.Messages(ctx, q)
	if err != nil {
		return MessagesResult{}, err
	}
	result := MessagesResult{Messages: messages, Source: "cache", Note: note}
	if len(messages) == limit {
		c := CursorAfter(messages[len(messages)-1])
		result.NextCursor = encodeCursor(listCursor{OffsetID: c.MessageID, PeerID: c.ChatID, Date: c.Date})
	}
	return result, nil
}

// withContext replaces each match by the messages around it, in chronological order, without duplicates.
func (r *Runtime) withContext(ctx context.Context, matches []MessageRecord, before, after int) ([]MessageRecord, error) {
	out := []MessageRecord{}
	seen := map[string]bool{}
	for _, match := range matches {
		_, around, err := r.history(ctx, match.ChatID, atoiOrZero(match.MessageID), before, after)
		if err != nil {
			return nil, err
		}
		for _, m := range around {
			if key := m.ChatID + "/" + m.MessageID; !seen[key] {
				seen[key] = true
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// history asks Telegram for a message with up to before older and after newer
// messages, returned oldest first, together with the target if it still exists.
func (r *Runtime) history(ctx context.Context, chatID string, messageID, before, after int) (*MessageRecord, []MessageRecord, error) {
	chat, err := r.knownPeer(ctx, chatID, true)
	if err != nil {
		return nil, nil, err
	}
	var res tg.MessagesMessagesClass
	err = r.telegramCall(ctx, func() (err error) {
		res, err = r.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: inputPeer(chat.Ref), OffsetID: messageID, AddOffset: -(after + 1), Limit: before + after + 1})
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	messages, _, err := r.messagesFrom(ctx, res)
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(messages, func(a, b MessageRecord) int { return atoiOrZero(a.MessageID) - atoiOrZero(b.MessageID) })
	var target *MessageRecord
	for i := range messages {
		if messages[i].MessageID == strconv.Itoa(messageID) {
			target = &messages[i]
		}
	}
	return target, messages, nil
}

func (r *Runtime) listChats(ctx context.Context, f ChatFilter) (ChatsResult, error) {
	limit, err := limitOf(f.Limit)
	if err != nil || len(f.Query) > maxQueryBytes || (f.SortBy != "" && f.SortBy != "last_active" && f.SortBy != "name") {
		return ChatsResult{}, ErrInvalidRequest
	}
	cursor, err := decodeCursor(f.Cursor)
	if err != nil {
		return ChatsResult{}, err
	}
	chats, err := r.store.Chats(ctx, ChatQuery{
		Query: f.Query, SortBy: f.SortBy, Offset: cursor.Offset, Limit: limit,
		IncludeArchived: f.IncludeArchived != nil && *f.IncludeArchived,
		IncludeLast:     f.IncludeLastMessage == nil || *f.IncludeLastMessage,
	})
	if err != nil {
		return ChatsResult{}, err
	}
	status := r.Status()
	result := ChatsResult{Chats: chats, Source: "cache", SyncComplete: status.SyncComplete}
	if !status.SyncComplete {
		result.Note = noteSync
	}
	if len(chats) == limit {
		result.NextCursor = encodeCursor(listCursor{Offset: cursor.Offset + limit})
	}
	return result, nil
}

func (r *Runtime) getChat(ctx context.Context, q ChatRequest) (ChatResult, error) {
	online := r.online()
	peer, err := r.knownPeer(ctx, q.ChatID, online)
	if err == errUnknownPeer {
		return ChatResult{Source: sourceName(online)}, nil
	}
	if err != nil {
		return ChatResult{}, err
	}
	if online {
		var dialogs *tg.MessagesPeerDialogs
		err := r.telegramCall(ctx, func() (err error) {
			dialogs, err = r.api.MessagesGetPeerDialogs(ctx, []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: inputPeer(peer.Ref)}})
			return err
		})
		if err != nil {
			return ChatResult{}, err
		}
		if _, err := r.storeDialogs(ctx, dialogs); err != nil {
			return ChatResult{}, err
		}
	}
	chat, err := r.chatRecord(ctx, peer, q.IncludeLastMessage == nil || *q.IncludeLastMessage)
	return ChatResult{Chat: chat, Source: sourceName(online)}, err
}

// chatRecord returns the cached dialog for a peer, or a record built from the peer when it has none.
func (r *Runtime) chatRecord(ctx context.Context, p StoredPeer, includeLast bool) (*ChatRecord, error) {
	chat, err := r.store.Chat(ctx, p.PeerID, includeLast)
	if err == ErrNotFound {
		return &ChatRecord{ChatID: p.PeerID, Kind: p.Kind, Name: p.Name, Username: p.Username}, nil
	}
	return chat, err
}

// directChat finds the private chat with exactly one user; it never picks among similar contacts.
func (r *Runtime) directChat(ctx context.Context, contact string) (ChatResult, error) {
	online := r.online()
	peer, source, err := r.resolveContact(ctx, contact, online)
	if err != nil {
		return ChatResult{}, err
	}
	chat, err := r.chatRecord(ctx, peer, true)
	return ChatResult{Chat: chat, Source: source}, err
}

func (r *Runtime) resolveContact(ctx context.Context, contact string, online bool) (StoredPeer, string, error) {
	switch {
	case strings.HasPrefix(contact, "user:"):
		p, err := r.knownPeer(ctx, contact, false)
		return p, "cache", err
	case usernamePattern.MatchString(contact):
		name := usernamePattern.FindStringSubmatch(contact)[1]
		matches, err := r.store.PeersByUsername(ctx, name)
		if err != nil || len(matches) > 0 {
			return pickUser(matches, err)
		}
		if !online {
			return StoredPeer{}, "", userError(ErrNotFound, "No known contact has this username, and Telegram is not connected to look it up.")
		}
		var resolved *tg.ContactsResolvedPeer
		err = r.telegramCall(ctx, func() (err error) {
			resolved, err = r.api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: name})
			return err
		})
		if tgerr.Is(err, "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID") {
			return StoredPeer{}, "", userError(ErrNotFound, "No Telegram account has this username.")
		}
		return r.resolvedUser(ctx, resolved, err)
	case phonePattern.MatchString(contact):
		phone := phonePattern.FindStringSubmatch(contact)[1]
		matches, err := r.store.PeersByPhone(ctx, phone)
		if err != nil || len(matches) > 0 {
			return pickUser(matches, err)
		}
		hidden := userError(ErrNotFound, "No Telegram account with this phone number is visible to you; the owner's privacy settings may hide it.")
		if !online {
			return StoredPeer{}, "", hidden
		}
		var resolved *tg.ContactsResolvedPeer
		err = r.telegramCall(ctx, func() (err error) {
			resolved, err = r.api.ContactsResolvePhone(ctx, phone)
			return err
		})
		if err != nil && (tgerr.Is(err, "PHONE_NOT_OCCUPIED", "PHONE_NUMBER_INVALID") || err == ErrInvalidRequest) {
			return StoredPeer{}, "", hidden
		}
		return r.resolvedUser(ctx, resolved, err)
	}
	return StoredPeer{}, "", userError(ErrInvalidRequest, "Pass a user's peer_id (user:<id>), an @username or a phone number with country code (+<digits>). To find someone by name, use search_contacts.")
}

func pickUser(matches []StoredPeer, err error) (StoredPeer, string, error) {
	if err != nil {
		return StoredPeer{}, "", err
	}
	var ids []string
	var users []StoredPeer
	for _, p := range matches {
		if p.Ref.Type == "user" {
			users = append(users, p)
			ids = append(ids, p.PeerID)
		}
	}
	switch len(users) {
	case 0:
		return StoredPeer{}, "", userError(ErrInvalidRequest, "This is a group or channel, not a person: use get_chat with its chat_id.")
	case 1:
		return users[0], "cache", nil
	}
	return StoredPeer{}, "", userError(ErrInvalidRequest, "Several contacts match ("+strings.Join(ids, ", ")+"): pass the peer_id of the right one.")
}

func (r *Runtime) resolvedUser(ctx context.Context, resolved *tg.ContactsResolvedPeer, err error) (StoredPeer, string, error) {
	if err != nil {
		return StoredPeer{}, "", err
	}
	if err := r.store.UpsertPeers(ctx, peersFromLists(resolved.Users, resolved.Chats)); err != nil {
		return StoredPeer{}, "", err
	}
	if _, ok := resolved.Peer.(*tg.PeerUser); !ok {
		return StoredPeer{}, "", userError(ErrInvalidRequest, "This is a group or channel, not a person: use get_chat with its chat_id.")
	}
	p, err := r.store.Peer(ctx, peerID(resolved.Peer))
	return p, "telegram", err
}

// userPeerOf returns a cached user by peer_id; groups and channels are refused.
func (r *Runtime) userPeerOf(ctx context.Context, contactID string, addressable bool) (StoredPeer, error) {
	if !strings.HasPrefix(contactID, "user:") {
		return StoredPeer{}, userError(ErrInvalidRequest, "Pass a user's peer_id (user:<id>); use search_contacts to find it.")
	}
	return r.knownPeer(ctx, contactID, addressable)
}

func (r *Runtime) contactChats(ctx context.Context, q ContactChatsRequest) (ChatsResult, error) {
	limit, err := limitOf(q.Limit)
	if err != nil {
		return ChatsResult{}, err
	}
	online := r.online()
	user, err := r.userPeerOf(ctx, q.ContactID, online)
	if err != nil {
		return ChatsResult{}, err
	}
	private, err := r.chatRecord(ctx, user, false)
	if err != nil {
		return ChatsResult{}, err
	}
	result := ChatsResult{Chats: []ChatRecord{*private}, Source: sourceName(online), Note: noteCommon, SyncComplete: r.Status().SyncComplete}
	if !online {
		result.Note = noteOffline
		return result, nil
	}
	var res tg.MessagesChatsClass
	err = r.telegramCall(ctx, func() (err error) {
		res, err = r.api.MessagesGetCommonChats(ctx, &tg.MessagesGetCommonChatsRequest{
			UserID: &tg.InputUser{UserID: user.Ref.ID, AccessHash: user.Ref.AccessHash}, Limit: limit})
		return err
	})
	if err != nil {
		return ChatsResult{}, err
	}
	var chats []tg.ChatClass
	switch res := res.(type) {
	case *tg.MessagesChats:
		chats = res.Chats
	case *tg.MessagesChatsSlice:
		chats = res.Chats
	}
	peers := peersFromLists(nil, chats)
	if err := r.store.UpsertPeers(ctx, peers); err != nil {
		return ChatsResult{}, err
	}
	for _, p := range peers {
		chat, err := r.chatRecord(ctx, p, false)
		if err != nil {
			return ChatsResult{}, err
		}
		result.Chats = append(result.Chats, *chat)
	}
	return result, nil
}

func (r *Runtime) lastInteraction(ctx context.Context, contactID string) (MessageResult, error) {
	online := r.online()
	user, err := r.userPeerOf(ctx, contactID, online)
	if err != nil {
		return MessageResult{}, err
	}
	var messages []MessageRecord
	if online {
		var res tg.MessagesMessagesClass
		err = r.telegramCall(ctx, func() (err error) {
			res, err = r.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: inputPeer(user.Ref), Limit: 1})
			return err
		})
		if err == nil {
			messages, _, err = r.messagesFrom(ctx, res)
		}
	} else {
		messages, err = r.store.Messages(ctx, MessageQuery{ChatID: user.PeerID, Limit: 1})
	}
	if err != nil || len(messages) == 0 {
		return MessageResult{Source: sourceName(online)}, err
	}
	return MessageResult{Message: &messages[0], Source: sourceName(online)}, nil
}

func (r *Runtime) messageContext(ctx context.Context, q ContextRequest) (ContextResult, error) {
	before, after := contextSize(q.Before, 5), contextSize(q.After, 5)
	if before < 0 || after < 0 || !messageIDPattern.MatchString(q.MessageID) || !peerIDPattern.MatchString(q.ChatID) {
		return ContextResult{}, ErrInvalidRequest
	}
	id := atoiOrZero(q.MessageID)
	if !r.online() {
		if _, err := r.knownPeer(ctx, q.ChatID, false); err != nil {
			return ContextResult{}, err
		}
		target, older, newer, err := r.store.Around(ctx, q.ChatID, id, before, after)
		return ContextResult{Message: target, Before: older, After: newer, Source: "cache"}, err
	}
	target, around, err := r.history(ctx, q.ChatID, id, before, after)
	if err != nil {
		return ContextResult{}, err
	}
	if target == nil {
		return ContextResult{}, userError(ErrNotFound, "This message does not exist or was deleted.")
	}
	result := ContextResult{Message: *target, Before: []MessageRecord{}, After: []MessageRecord{}, Source: "telegram"}
	for _, m := range around {
		switch n := atoiOrZero(m.MessageID); {
		case n < id:
			result.Before = append(result.Before, m)
		case n > id:
			result.After = append(result.After, m)
		}
	}
	return result, nil
}

func atoiOrZero(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
