package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/telegram/updates"
	_ "modernc.org/sqlite" // pure Go: no C compiler needed on any platform
)

// The cache holds what the bridge has seen of the account, never an archive:
// at most maxCachedPerChat messages per chat, no self-destructing messages, and
// deletions are applied. Reads ask Telegram first and use it only when offline.
const storeSchema = `
CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS peers (
	peer_id TEXT PRIMARY KEY,
	type TEXT NOT NULL,
	id INTEGER NOT NULL,
	access_hash INTEGER NOT NULL DEFAULT 0,
	kind TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	username TEXT NOT NULL DEFAULT '',
	phone TEXT NOT NULL DEFAULT '',
	is_contact INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_peers_username ON peers(username COLLATE NOCASE);
CREATE INDEX IF NOT EXISTS idx_peers_phone ON peers(phone);
CREATE TABLE IF NOT EXISTS chats (
	chat_id TEXT PRIMARY KEY,
	archived INTEGER NOT NULL DEFAULT 0,
	unread_count INTEGER NOT NULL DEFAULT 0,
	top_message_id INTEGER NOT NULL DEFAULT 0,
	last_message_time INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages (
	chat_id TEXT NOT NULL,
	message_id INTEGER NOT NULL,
	sender_id TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL DEFAULT '',
	date INTEGER NOT NULL,
	edit_date INTEGER NOT NULL DEFAULT 0,
	outgoing INTEGER NOT NULL DEFAULT 0,
	media_type TEXT NOT NULL DEFAULT '',
	media_name TEXT NOT NULL DEFAULT '',
	media_mime TEXT NOT NULL DEFAULT '',
	media_size INTEGER NOT NULL DEFAULT 0,
	media_duration INTEGER NOT NULL DEFAULT 0,
	reply_to TEXT NOT NULL DEFAULT '',
	topic_id TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (chat_id, message_id)
);
CREATE INDEX IF NOT EXISTS idx_messages_date ON messages(date, chat_id, message_id);
CREATE INDEX IF NOT EXISTS idx_messages_id ON messages(message_id);
CREATE TABLE IF NOT EXISTS update_state (
	user_id INTEGER PRIMARY KEY,
	pts INTEGER NOT NULL,
	qts INTEGER NOT NULL,
	date INTEGER NOT NULL,
	seq INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS channel_pts (
	user_id INTEGER NOT NULL,
	channel_id INTEGER NOT NULL,
	pts INTEGER NOT NULL,
	PRIMARY KEY (user_id, channel_id)
);
`

const (
	maxCachedPerChat = 500
	storeFile        = "telegram.db"
)

// PeerRecord is a user, group or channel as shown to clients. It never includes the access hash.
type PeerRecord struct {
	PeerID    string `json:"peer_id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Username  string `json:"username,omitempty"`
	Phone     string `json:"phone,omitempty"`
	IsContact bool   `json:"is_contact"`
}

// StoredPeer is a PeerRecord with what the bridge needs to address it.
type StoredPeer struct {
	Ref PeerRef
	PeerRecord
}

// MessageRecord is one message as shown to clients; a message is identified by chat_id and message_id.
type MessageRecord struct {
	ChatID        string     `json:"chat_id"`
	ChatName      string     `json:"chat_name,omitempty"`
	MessageID     string     `json:"message_id"`
	SenderID      string     `json:"sender_id,omitempty"`
	SenderName    string     `json:"sender_name,omitempty"`
	Text          string     `json:"text"`
	MediaType     string     `json:"media_type,omitempty"`
	MediaName     string     `json:"media_name,omitempty"`
	MediaMIME     string     `json:"media_mime,omitempty"`
	MediaSize     int64      `json:"media_size,omitempty"`
	MediaDuration int        `json:"media_duration_seconds,omitempty"`
	Date          time.Time  `json:"date"`
	EditDate      *time.Time `json:"edit_date,omitempty"`
	Outgoing      bool       `json:"outgoing"`
	ReplyTo       string     `json:"reply_to_message_id,omitempty"`
	TopicID       string     `json:"topic_id,omitempty"`
}

// CachedMessage is a message to cache; Expiring messages (self-destructing) are never kept.
type CachedMessage struct {
	MessageRecord
	Expiring bool
}

type ChatRecord struct {
	ChatID          string         `json:"chat_id"`
	Kind            string         `json:"kind"`
	Name            string         `json:"name"`
	Username        string         `json:"username,omitempty"`
	Archived        bool           `json:"archived"`
	UnreadCount     int            `json:"unread_count"`
	LastMessageTime *time.Time     `json:"last_message_time"`
	LastMessage     *MessageRecord `json:"last_message,omitempty"`
}

// ChatState is a dialog as reported by Telegram.
type ChatState struct {
	ChatID          string
	Archived        bool
	UnreadCount     int
	TopMessageID    int
	LastMessageTime time.Time
}

type ChatQuery struct {
	Query           string
	IncludeArchived bool
	SortBy          string // last_active (default) or name
	IncludeLast     bool
	Offset, Limit   int
}

// CacheCursor continues a newest-first listing strictly after the given message.
type CacheCursor struct {
	Date      int64
	ChatID    string
	MessageID int
}

// CursorAfter returns the cursor continuing after m.
func CursorAfter(m MessageRecord) CacheCursor {
	id, _ := strconv.Atoi(m.MessageID)
	return CacheCursor{Date: m.Date.Unix(), ChatID: m.ChatID, MessageID: id}
}

type MessageQuery struct {
	ChatID, SenderID, Query string
	After, Before           time.Time // exclusive bounds; zero means unbounded
	Cursor                  *CacheCursor
	Limit                   int
}

type Store struct {
	db *sql.DB
}

// OpenStore opens telegram.db in the private data directory, creating it if needed.
func OpenStore(dataDir string) (*Store, error) {
	if err := EnsurePrivateDir(dataDir); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, storeFile)
	if err := EnsurePrivateFile(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteURI(path, "_pragma=busy_timeout(5000)"))
	if err != nil {
		return nil, fmt.Errorf("open cache database: %w", err)
	}
	if _, err := db.Exec(storeSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create cache tables: %w", err)
	}
	return &Store{db: db}, nil
}

// sqliteURI builds a file: URI, so paths with spaces or '?' are not misread as options.
func sqliteURI(path, query string) string {
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed // Windows drive paths
	}
	return (&url.URL{Scheme: "file", Path: slashed, RawQuery: query}).String()
}

func (s *Store) Close() error {
	return s.db.Close()
}

// SetAccount records the logged-in account. When it differs from the cached one,
// everything cached for the previous account is deleted, and changed is true.
func (s *Store) SetAccount(ctx context.Context, accountID int64) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'account_id'`).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	id := strconv.FormatInt(accountID, 10)
	if current == id {
		return false, nil
	}
	for _, table := range []string{"peers", "chats", "messages", "update_state", "channel_pts"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES ('account_id', ?)`, id); err != nil {
		return false, err
	}
	return current != "", tx.Commit()
}

// UpsertPeers stores peers. A zero access hash never replaces a known one.
func (s *Store) UpsertPeers(ctx context.Context, peers []StoredPeer) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, p := range peers {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO peers (peer_id, type, id, access_hash, kind, name, username, phone, is_contact)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(peer_id) DO UPDATE SET
			   access_hash = CASE WHEN excluded.access_hash != 0 THEN excluded.access_hash ELSE peers.access_hash END,
			   kind = excluded.kind, name = excluded.name, username = excluded.username,
			   phone = excluded.phone, is_contact = excluded.is_contact`,
			p.PeerID, p.Ref.Type, p.Ref.ID, p.Ref.AccessHash, p.Kind, p.Name, p.Username, p.Phone, p.IsContact)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

const peerColumns = `peer_id, type, id, access_hash, kind, name, username, phone, is_contact`

func (s *Store) queryPeers(ctx context.Context, query string, args ...any) ([]StoredPeer, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	peers := []StoredPeer{}
	for rows.Next() {
		var p StoredPeer
		if err := rows.Scan(&p.PeerID, &p.Ref.Type, &p.Ref.ID, &p.Ref.AccessHash, &p.Kind, &p.Name, &p.Username, &p.Phone, &p.IsContact); err != nil {
			return nil, err
		}
		peers = append(peers, p)
	}
	return peers, rows.Err()
}

// Peer returns a known peer, or ErrNotFound.
func (s *Store) Peer(ctx context.Context, peerID string) (StoredPeer, error) {
	peers, err := s.queryPeers(ctx, `SELECT `+peerColumns+` FROM peers WHERE peer_id = ?`, peerID)
	if err != nil {
		return StoredPeer{}, err
	}
	if len(peers) == 0 {
		return StoredPeer{}, ErrNotFound
	}
	return peers[0], nil
}

// FindPeers matches query as a literal substring of the name, username or phone number.
func (s *Store) FindPeers(ctx context.Context, query string, usersOnly bool, limit int) ([]StoredPeer, error) {
	where := `(name LIKE ? ESCAPE '\' OR username LIKE ? ESCAPE '\' OR phone LIKE ? ESCAPE '\')`
	if usersOnly {
		where += ` AND type = 'user'`
	}
	pattern := likePattern(query)
	return s.queryPeers(ctx, `SELECT `+peerColumns+` FROM peers WHERE `+where+` ORDER BY is_contact DESC, name COLLATE NOCASE, peer_id LIMIT ?`,
		pattern, pattern, pattern, limit)
}

// PeersByUsername returns the peers with exactly this username, ignoring case.
func (s *Store) PeersByUsername(ctx context.Context, username string) ([]StoredPeer, error) {
	return s.queryPeers(ctx, `SELECT `+peerColumns+` FROM peers WHERE username != '' AND username = ? COLLATE NOCASE`, username)
}

// PeersByPhone returns the users with exactly this phone number (digits only).
func (s *Store) PeersByPhone(ctx context.Context, phone string) ([]StoredPeer, error) {
	return s.queryPeers(ctx, `SELECT `+peerColumns+` FROM peers WHERE phone != '' AND phone = ?`, phone)
}

func (s *Store) UpsertChat(ctx context.Context, c ChatState) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO chats (chat_id, archived, unread_count, top_message_id, last_message_time) VALUES (?, ?, ?, ?, ?)`,
		c.ChatID, c.Archived, c.UnreadCount, c.TopMessageID, c.LastMessageTime.Unix())
	return err
}

// TouchChat records a message in a chat: it adds a chat not seen yet and moves
// the last message time forward, never back.
func (s *Store) TouchChat(ctx context.Context, chatID string, date time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chats (chat_id, last_message_time) VALUES (?, ?)
		 ON CONFLICT(chat_id) DO UPDATE SET last_message_time = MAX(chats.last_message_time, excluded.last_message_time)`,
		chatID, date.Unix())
	return err
}

func (s *Store) Chats(ctx context.Context, q ChatQuery) ([]ChatRecord, error) {
	var where []string
	var args []any
	if !q.IncludeArchived {
		where = append(where, "c.archived = 0")
	}
	if q.Query != "" {
		where = append(where, `(p.name LIKE ? ESCAPE '\' OR p.username LIKE ? ESCAPE '\')`)
		args = append(args, likePattern(q.Query), likePattern(q.Query))
	}
	query := `SELECT c.chat_id FROM chats c LEFT JOIN peers p ON p.peer_id = c.chat_id`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	if q.SortBy == "name" {
		query += " ORDER BY p.name COLLATE NOCASE, c.chat_id"
	} else {
		query += " ORDER BY c.last_message_time DESC, c.chat_id"
	}
	rows, err := s.db.QueryContext(ctx, query+" LIMIT ? OFFSET ?", append(args, q.Limit, q.Offset)...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	chats := []ChatRecord{}
	for _, id := range ids {
		chat, err := s.Chat(ctx, id, q.IncludeLast)
		if err != nil {
			return nil, err
		}
		chats = append(chats, *chat)
	}
	return chats, nil
}

// Chat returns one cached dialog, or ErrNotFound.
func (s *Store) Chat(ctx context.Context, chatID string, includeLast bool) (*ChatRecord, error) {
	chat := ChatRecord{ChatID: chatID}
	var last int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(p.kind, ''), COALESCE(p.name, ''), COALESCE(p.username, ''), c.archived, c.unread_count, c.last_message_time
		 FROM chats c LEFT JOIN peers p ON p.peer_id = c.chat_id WHERE c.chat_id = ?`, chatID).
		Scan(&chat.Kind, &chat.Name, &chat.Username, &chat.Archived, &chat.UnreadCount, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if last > 0 {
		t := time.Unix(last, 0).UTC()
		chat.LastMessageTime = &t
	}
	if includeLast {
		latest, err := s.Messages(ctx, MessageQuery{ChatID: chatID, Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(latest) > 0 {
			chat.LastMessage = &latest[0]
		}
	}
	return &chat, nil
}

// UpsertMessages caches messages, dropping self-destructing ones and keeping the
// newest maxCachedPerChat messages of each chat.
func (s *Store) UpsertMessages(ctx context.Context, messages []CachedMessage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	chats := map[string]bool{}
	for _, m := range messages {
		id, err := strconv.Atoi(m.MessageID)
		if err != nil {
			return ErrInvalidRequest
		}
		if m.Expiring {
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE chat_id = ? AND message_id = ?`, m.ChatID, id); err != nil {
				return err
			}
			continue
		}
		var edit int64
		if m.EditDate != nil {
			edit = m.EditDate.Unix()
		}
		_, err = tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO messages (chat_id, message_id, sender_id, text, date, edit_date, outgoing,
			   media_type, media_name, media_mime, media_size, media_duration, reply_to, topic_id)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.ChatID, id, m.SenderID, m.Text, m.Date.Unix(), edit, m.Outgoing,
			m.MediaType, m.MediaName, m.MediaMIME, m.MediaSize, m.MediaDuration, m.ReplyTo, m.TopicID)
		if err != nil {
			return err
		}
		chats[m.ChatID] = true
	}
	for chat := range chats {
		_, err := tx.ExecContext(ctx,
			`DELETE FROM messages WHERE chat_id = ? AND message_id NOT IN
			   (SELECT message_id FROM messages WHERE chat_id = ? ORDER BY message_id DESC LIMIT ?)`,
			chat, chat, maxCachedPerChat)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteMessages removes messages of one chat (channels and supergroups number messages per chat).
func (s *Store) DeleteMessages(ctx context.Context, chatID string, ids []int) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE chat_id = ? AND message_id = ?`, chatID, id); err != nil {
			return err
		}
	}
	return nil
}

// DeletePrivateMessages removes messages of private chats and basic groups, whose IDs are unique per account.
func (s *Store) DeletePrivateMessages(ctx context.Context, ids []int) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE message_id = ? AND chat_id NOT LIKE 'channel:%'`, id); err != nil {
			return err
		}
	}
	return nil
}

// ClearChat forgets a chat's cached messages, for example after a gap that cannot be recovered.
func (s *Store) ClearChat(ctx context.Context, chatID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE chat_id = ?`, chatID)
	return err
}

// ClearMessages forgets every cached message.
func (s *Store) ClearMessages(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM messages`)
	return err
}

const messageSelect = `SELECT m.chat_id, COALESCE(c.name, ''), m.message_id, m.sender_id,
	CASE WHEN m.outgoing THEN 'You' ELSE COALESCE(s.name, '') END, m.text, m.date, m.edit_date, m.outgoing,
	m.media_type, m.media_name, m.media_mime, m.media_size, m.media_duration, m.reply_to, m.topic_id
	FROM messages m LEFT JOIN peers s ON s.peer_id = m.sender_id LEFT JOIN peers c ON c.peer_id = m.chat_id`

// Messages lists cached messages newest first.
func (s *Store) Messages(ctx context.Context, q MessageQuery) ([]MessageRecord, error) {
	var where []string
	var args []any
	add := func(clause string, values ...any) {
		where, args = append(where, clause), append(args, values...)
	}
	if q.ChatID != "" {
		add("m.chat_id = ?", q.ChatID)
	}
	if q.SenderID != "" {
		add("m.sender_id = ?", q.SenderID)
	}
	if q.Query != "" {
		add(`m.text LIKE ? ESCAPE '\'`, likePattern(q.Query))
	}
	if !q.After.IsZero() {
		add("m.date > ?", q.After.Unix())
	}
	if !q.Before.IsZero() {
		add("m.date < ?", q.Before.Unix())
	}
	if c := q.Cursor; c != nil {
		add("(m.date, m.chat_id, m.message_id) < (?, ?, ?)", c.Date, c.ChatID, c.MessageID)
	}
	query := messageSelect
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	return s.queryMessages(ctx, query+" ORDER BY m.date DESC, m.chat_id DESC, m.message_id DESC LIMIT ?", append(args, q.Limit)...)
}

// Around returns a cached message with up to before earlier and after later messages, in chronological order.
func (s *Store) Around(ctx context.Context, chatID string, messageID, before, after int) (MessageRecord, []MessageRecord, []MessageRecord, error) {
	target, err := s.queryMessages(ctx, messageSelect+` WHERE m.chat_id = ? AND m.message_id = ?`, chatID, messageID)
	if err != nil {
		return MessageRecord{}, nil, nil, err
	}
	if len(target) == 0 {
		return MessageRecord{}, nil, nil, ErrNotFound
	}
	earlier, err := s.queryMessages(ctx, messageSelect+` WHERE m.chat_id = ? AND m.message_id < ? ORDER BY m.message_id DESC LIMIT ?`, chatID, messageID, before)
	if err != nil {
		return MessageRecord{}, nil, nil, err
	}
	for i, j := 0, len(earlier)-1; i < j; i, j = i+1, j-1 {
		earlier[i], earlier[j] = earlier[j], earlier[i]
	}
	later, err := s.queryMessages(ctx, messageSelect+` WHERE m.chat_id = ? AND m.message_id > ? ORDER BY m.message_id ASC LIMIT ?`, chatID, messageID, after)
	if err != nil {
		return MessageRecord{}, nil, nil, err
	}
	return target[0], earlier, later, nil
}

func (s *Store) queryMessages(ctx context.Context, query string, args ...any) ([]MessageRecord, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []MessageRecord{}
	for rows.Next() {
		var m MessageRecord
		var id, date, edit int64
		if err := rows.Scan(&m.ChatID, &m.ChatName, &id, &m.SenderID, &m.SenderName, &m.Text, &date, &edit, &m.Outgoing,
			&m.MediaType, &m.MediaName, &m.MediaMIME, &m.MediaSize, &m.MediaDuration, &m.ReplyTo, &m.TopicID); err != nil {
			return nil, err
		}
		m.MessageID = strconv.FormatInt(id, 10)
		m.Date = time.Unix(date, 0).UTC()
		if edit > 0 {
			t := time.Unix(edit, 0).UTC()
			m.EditDate = &t
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// likePattern matches query as a literal, case-insensitive substring in a LIKE ... ESCAPE '\' clause.
func likePattern(query string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query)
	return "%" + escaped + "%"
}

func itoa(n int) string { return strconv.Itoa(n) }

// The update state storage used by gotd's updates manager, which recovers missed updates after reconnecting.

func (s *Store) GetState(ctx context.Context, userID int64) (updates.State, bool, error) {
	var st updates.State
	err := s.db.QueryRowContext(ctx, `SELECT pts, qts, date, seq FROM update_state WHERE user_id = ?`, userID).Scan(&st.Pts, &st.Qts, &st.Date, &st.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return updates.State{}, false, nil
	}
	return st, err == nil, err
}

func (s *Store) SetState(ctx context.Context, userID int64, st updates.State) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO update_state (user_id, pts, qts, date, seq) VALUES (?, ?, ?, ?, ?)`,
		userID, st.Pts, st.Qts, st.Date, st.Seq)
	return err
}

var errNoUpdateState = errors.New("no update state for this account")

// setStateFields updates columns of an existing state; gotd requires an error when there is none.
func (s *Store) setStateFields(ctx context.Context, userID int64, set string, values ...any) error {
	res, err := s.db.ExecContext(ctx, `UPDATE update_state SET `+set+` WHERE user_id = ?`, append(values, userID)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoUpdateState
	}
	return nil
}

func (s *Store) SetPts(ctx context.Context, userID int64, pts int) error {
	return s.setStateFields(ctx, userID, "pts = ?", pts)
}

func (s *Store) SetQts(ctx context.Context, userID int64, qts int) error {
	return s.setStateFields(ctx, userID, "qts = ?", qts)
}

func (s *Store) SetDate(ctx context.Context, userID int64, date int) error {
	return s.setStateFields(ctx, userID, "date = ?", date)
}

func (s *Store) SetSeq(ctx context.Context, userID int64, seq int) error {
	return s.setStateFields(ctx, userID, "seq = ?", seq)
}

func (s *Store) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	return s.setStateFields(ctx, userID, "date = ?, seq = ?", date, seq)
}

func (s *Store) GetChannelPts(ctx context.Context, userID, channelID int64) (int, bool, error) {
	var pts int
	err := s.db.QueryRowContext(ctx, `SELECT pts FROM channel_pts WHERE user_id = ? AND channel_id = ?`, userID, channelID).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return pts, err == nil, err
}

func (s *Store) SetChannelPts(ctx context.Context, userID, channelID int64, pts int) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO channel_pts (user_id, channel_id, pts) VALUES (?, ?, ?)`, userID, channelID, pts)
	return err
}

func (s *Store) ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error {
	rows, err := s.db.QueryContext(ctx, `SELECT channel_id, pts FROM channel_pts WHERE user_id = ?`, userID)
	if err != nil {
		return err
	}
	type channel struct {
		id  int64
		pts int
	}
	var channels []channel
	for rows.Next() {
		var c channel
		if err := rows.Scan(&c.id, &c.pts); err != nil {
			rows.Close()
			return err
		}
		channels = append(channels, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range channels { // rows closed first: f may write to the database
		if err := f(ctx, c.id, c.pts); err != nil {
			return err
		}
	}
	return nil
}

// Channel access hashes live with the peers; the cache only holds the current account's.

func (s *Store) GetChannelAccessHash(ctx context.Context, _, channelID int64) (int64, bool, error) {
	var hash int64
	err := s.db.QueryRowContext(ctx, `SELECT access_hash FROM peers WHERE peer_id = ? AND access_hash != 0`, "channel:"+strconv.FormatInt(channelID, 10)).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return hash, err == nil, err
}

func (s *Store) SetChannelAccessHash(ctx context.Context, _, channelID, accessHash int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO peers (peer_id, type, id, access_hash) VALUES (?, 'channel', ?, ?)
		 ON CONFLICT(peer_id) DO UPDATE SET access_hash = excluded.access_hash`,
		"channel:"+strconv.FormatInt(channelID, 10), channelID, accessHash)
	return err
}
