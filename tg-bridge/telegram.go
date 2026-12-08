package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/log"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// version is set at release time with -ldflags "-X main.version=..."
var version = "0.1.0-dev"

const (
	eventTimeout   = 30 * time.Second
	reconnectDelay = 30 * time.Second
	maxFloodWait   = 5 * time.Minute
	maxDialogs     = 10000
)

var (
	dialogPageSize = 100
	errNotLoggedIn = errors.New("not logged in to Telegram")
)

type RuntimeConfig struct {
	DataDir string
	App     AppConfig
	Logger  *slog.Logger
	Events  *EventHub // announces new messages and state changes; nil announces nothing
}

// Runtime owns the Telegram session. It keeps the cache up to date from
// Telegram's updates and sends only drafts the approval manager has consumed.
type Runtime struct {
	cfg     RuntimeConfig
	store   *Store
	logger  *slog.Logger
	client  *telegram.Client
	api     *tg.Client
	manager *updates.Manager

	// Network-facing operations, replaced in tests.
	run   func(ctx context.Context, f func(context.Context) error) error
	sleep func(ctx context.Context, d time.Duration) error

	mu           sync.Mutex
	state        string
	accountID    int64
	syncComplete bool
}

// newRuntime builds the runtime without a Telegram client.
func newRuntime(cfg RuntimeConfig, store *Store) *Runtime {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	cfg.Events.Publish(StateEvent{Type: "state", State: "offline"})
	return &Runtime{cfg: cfg, store: store, logger: logger, sleep: sleepContext, state: "offline"}
}

// NewRuntime prepares the Telegram client. Nothing connects until Run.
func NewRuntime(cfg RuntimeConfig, store *Store) *Runtime {
	r := newRuntime(cfg, store)
	gotdLogger := newGotdLogger(r.logger)
	dispatcher := tg.NewUpdateDispatcher()
	r.handleUpdates(dispatcher)
	r.manager = updates.New(updates.Config{
		Handler:               dispatcher,
		Storage:               store,
		AccessHasher:          store,
		OnTooLong:             r.onCommonGap,
		OnChannelTooLong:      r.onChannelGap,
		OnChannelInaccessible: r.onChannelGap,
		Logger:                gotdLogger,
	})
	r.client = telegram.NewClient(cfg.App.APIID, cfg.App.APIHash, telegram.Options{
		SessionStorage:    sessionFile{dir: cfg.DataDir},
		UpdateHandler:     r.manager,
		Logger:            gotdLogger,
		Device:            deviceConfig(),
		OnConnectionState: r.onConnectionState,
	})
	r.api = r.client.API()
	r.run = r.client.Run
	return r
}

// Run keeps the session connected until ctx ends. It never logs in: without a
// session it only reports not_logged_in. A session Telegram ended stays ended
// until the user logs in again.
func (r *Runtime) Run(ctx context.Context) error {
	if !hasSession(r.cfg.DataDir) {
		r.setState("not_logged_in")
		<-ctx.Done()
		r.setState("stopped")
		return nil
	}
	for {
		r.setState("connecting")
		err := r.run(ctx, r.session)
		switch {
		case ctx.Err() != nil:
			r.setState("stopped")
			return nil
		case sessionEnded(err):
			r.endSession()
			<-ctx.Done()
			return nil
		case errors.Is(err, errNotLoggedIn):
			r.setState("not_logged_in")
			<-ctx.Done()
			r.setState("stopped")
			return nil
		}
		r.setState("offline")
		r.logger.Warn("Telegram connection failed; retrying", "error", redact(err.Error()))
		if r.sleep(ctx, reconnectDelay) != nil {
			r.setState("stopped")
			return nil
		}
	}
}

// session runs while connected: it checks the authorization, then follows updates.
func (r *Runtime) session(ctx context.Context) error {
	status, err := r.client.Auth().Status(ctx)
	if err != nil {
		return err
	}
	if !status.Authorized || status.User == nil {
		return errNotLoggedIn
	}
	self := status.User
	if _, err := r.store.SetAccount(ctx, self.ID); err != nil {
		return err
	}
	if err := r.store.UpsertPeers(ctx, []StoredPeer{userPeer(self)}); err != nil {
		return err
	}
	r.setAccount(self.ID)
	r.markOnline()
	return r.manager.Run(ctx, r.api, self.ID, updates.AuthOptions{OnStart: func(ctx context.Context) {
		go func() {
			if err := r.syncDialogs(ctx, r.api); err != nil && ctx.Err() == nil {
				r.logger.Warn("chat list sync incomplete", "error", redact(err.Error()))
			}
		}()
	}})
}

// sessionEnded reports errors after which reconnecting cannot help: the session was revoked or the account is gone.
func sessionEnded(err error) bool {
	return tgerr.Is(err, "AUTH_KEY_UNREGISTERED", "AUTH_KEY_DUPLICATED", "SESSION_REVOKED", "SESSION_EXPIRED", "USER_DEACTIVATED", "USER_DEACTIVATED_BAN") ||
		auth.IsUnauthorized(err)
}

func (r *Runtime) Status() RuntimeStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return RuntimeStatus{State: r.state, Connected: r.state == "online", SyncComplete: r.syncComplete}
}

// AccountID is the logged-in user's ID, or 0 before the session is checked.
func (r *Runtime) AccountID() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.accountID
}

func (r *Runtime) setAccount(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accountID = id
}

// setState changes the state, except that an ended session stays visible until the user acts.
func (r *Runtime) setState(state string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != "action_required" {
		r.updateState(state)
	}
}

// updateState records and announces a state change. The caller holds r.mu, which keeps announcements in order.
func (r *Runtime) updateState(state string) {
	if r.state == state {
		return
	}
	r.state = state
	r.cfg.Events.Publish(StateEvent{Type: "state", State: state, Connected: state == "online"})
}

func (r *Runtime) markOnline() {
	r.setState("online")
}

func (r *Runtime) endSession() {
	r.mu.Lock()
	r.updateState("action_required")
	r.mu.Unlock()
	r.logger.Warn("Telegram ended this session (it may have been terminated from another device); log in again with tg-mcp setup or /telegram-setup")
}

func (r *Runtime) onConnectionState(state telegram.ConnectionState) {
	switch state {
	case telegram.ConnectionStateReady:
		if r.AccountID() != 0 {
			r.markOnline()
		}
	case telegram.ConnectionStateDisconnected:
		r.setState("offline")
	default:
		r.setState("connecting")
	}
}

func (r *Runtime) setSyncComplete(done bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncComplete = done
}

func (r *Runtime) handleUpdates(d tg.UpdateDispatcher) {
	d.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		r.onNewMessage(ctx, e, u.Message)
		return nil
	})
	d.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		r.onNewMessage(ctx, e, u.Message)
		return nil
	})
	d.OnEditMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditMessage) error {
		r.onMessage(ctx, e, u.Message)
		return nil
	})
	d.OnEditChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditChannelMessage) error {
		r.onMessage(ctx, e, u.Message)
		return nil
	})
	d.OnDeleteMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
		r.onDeletePrivate(ctx, u.Messages)
		return nil
	})
	d.OnDeleteChannelMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		r.onDeleteChannel(ctx, u.ChannelID, u.Messages)
		return nil
	})
}

// onMessage caches a new or edited message and the peers that came with it. Content is never logged.
func (r *Runtime) onMessage(ctx context.Context, e tg.Entities, msg tg.MessageClass) (CachedMessage, bool) {
	if err := r.store.UpsertPeers(ctx, peersFromEntities(e)); err != nil {
		r.logger.Warn("could not store contacts")
	}
	m, ok := cachedMessage(msg, r.AccountID())
	if !ok {
		return CachedMessage{}, false
	}
	if err := r.store.UpsertMessages(ctx, []CachedMessage{m}); err != nil {
		r.logger.Warn("could not store a message")
	}
	if err := r.store.TouchChat(ctx, m.ChatID, m.Date); err != nil {
		r.logger.Warn("could not store a chat")
	}
	return m, true
}

// onNewMessage caches a new message and announces it; edits are cached by onMessage only.
func (r *Runtime) onNewMessage(ctx context.Context, e tg.Entities, msg tg.MessageClass) {
	if m, ok := r.onMessage(ctx, e, msg); ok {
		r.cfg.Events.Publish(MessageEvent{Type: "message", ChatID: m.ChatID, MessageID: m.MessageID, Date: m.Date, Outgoing: m.Outgoing})
	}
}

func (r *Runtime) onDeletePrivate(ctx context.Context, ids []int) {
	if err := r.store.DeletePrivateMessages(ctx, ids); err != nil {
		r.logger.Warn("could not apply a deletion")
	}
}

func (r *Runtime) onDeleteChannel(ctx context.Context, channelID int64, ids []int) {
	if err := r.store.DeleteMessages(ctx, "channel:"+strconv.FormatInt(channelID, 10), ids); err != nil {
		r.logger.Warn("could not apply a deletion")
	}
}

// onCommonGap forgets cached messages when Telegram cannot replay what was
// missed, so the cache never pretends to be complete. Reads then ask Telegram.
func (r *Runtime) onCommonGap() {
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	defer cancel()
	if err := r.store.ClearMessages(ctx); err != nil {
		r.logger.Warn("could not reset the message cache")
	}
}

func (r *Runtime) onChannelGap(channelID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	defer cancel()
	if err := r.store.ClearChat(ctx, "channel:"+strconv.FormatInt(channelID, 10)); err != nil {
		r.logger.Warn("could not reset a chat's cache")
	}
}

type dialogsAPI interface {
	MessagesGetDialogs(ctx context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error)
}

// dialogOffset is where the next page of the dialog list starts.
type dialogOffset struct {
	topID, date int
	ref         PeerRef
}

// syncDialogs reads the chat list, main then archived, to learn chats and their
// access hashes. It never downloads message history.
func (r *Runtime) syncDialogs(ctx context.Context, api dialogsAPI) error {
	r.setSyncComplete(false)
	total := 0
	for _, folder := range []int{0, 1} {
		req := &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: dialogPageSize}
		req.SetFolderID(folder)
		for total < maxDialogs {
			res, err := api.MessagesGetDialogs(ctx, req)
			if wait, ok := tgerr.AsFloodWait(err); ok {
				if wait > maxFloodWait {
					return fmt.Errorf("%w: Telegram asked to wait %s", ErrRateLimited, wait)
				}
				if err := r.sleep(ctx, wait); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			page, ok := res.AsModified()
			if !ok {
				break
			}
			last, err := r.storeDialogs(ctx, page)
			if err != nil {
				return err
			}
			total += len(page.GetDialogs())
			_, complete := res.(*tg.MessagesDialogs)
			if complete || last == nil || len(page.GetDialogs()) < req.Limit {
				break
			}
			req.OffsetID, req.OffsetDate, req.OffsetPeer = last.topID, last.date, inputPeer(last.ref)
		}
	}
	r.setSyncComplete(true)
	return nil
}

// dialogData is a page of dialogs with the peers and top messages that come with it.
type dialogData interface {
	GetDialogs() []tg.DialogClass
	GetMessages() []tg.MessageClass
	GetChats() []tg.ChatClass
	GetUsers() []tg.UserClass
}

// storeDialogs caches dialogs with their peers and top messages and returns the last dialog's offset.
func (r *Runtime) storeDialogs(ctx context.Context, page dialogData) (*dialogOffset, error) {
	peers := peersFromLists(page.GetUsers(), page.GetChats())
	if err := r.store.UpsertPeers(ctx, peers); err != nil {
		return nil, err
	}
	refs := map[string]PeerRef{}
	for _, p := range peers {
		refs[p.PeerID] = p.Ref
	}
	dates := map[string]int{}
	var top []CachedMessage
	for _, msg := range page.GetMessages() {
		if m, ok := msg.(*tg.Message); ok {
			dates[peerID(m.PeerID)+"/"+strconv.Itoa(m.ID)] = m.Date
		}
		if m, ok := cachedMessage(msg, r.AccountID()); ok {
			top = append(top, m)
		}
	}
	if err := r.store.UpsertMessages(ctx, top); err != nil {
		return nil, err
	}
	var last *dialogOffset
	for _, d := range page.GetDialogs() {
		dialog, ok := d.(*tg.Dialog)
		if !ok {
			continue
		}
		chatID := peerID(dialog.Peer)
		date := dates[chatID+"/"+strconv.Itoa(dialog.TopMessage)]
		state := ChatState{ChatID: chatID, Archived: dialog.FolderID == 1, UnreadCount: dialog.UnreadCount, TopMessageID: dialog.TopMessage, LastMessageTime: time.Unix(int64(date), 0)}
		if err := r.store.UpsertChat(ctx, state); err != nil {
			return nil, err
		}
		last = &dialogOffset{topID: dialog.TopMessage, date: date, ref: refs[chatID]}
	}
	return last, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var sensitiveText = regexp.MustCompile(`[0-9]{6,}|[A-Za-z0-9+/_=-]{24,}`)

// redact removes numbers that could be IDs or phone numbers, and token-like strings.
func redact(s string) string {
	return sensitiveText.ReplaceAllString(s, "[redacted]")
}

// gotdLogger passes gotd's warnings and errors to slog, redacted. Info and debug
// output, which includes usernames, is dropped.
type gotdLogger struct {
	logger *slog.Logger
}

func newGotdLogger(logger *slog.Logger) log.Logger {
	return gotdLogger{logger: logger}
}

func (g gotdLogger) Enabled(_ context.Context, level log.Level) bool {
	return level >= log.LevelWarn
}

func (g gotdLogger) Log(ctx context.Context, level log.Level, msg string, attrs ...log.Attr) {
	if level < log.LevelWarn {
		return
	}
	var b strings.Builder
	b.WriteString(msg)
	for _, a := range attrs {
		fmt.Fprintf(&b, " %s=%s", a.Key, a.Value.String())
	}
	g.logger.Log(ctx, slog.Level(level), redact(b.String()), "module", "gotd")
}
