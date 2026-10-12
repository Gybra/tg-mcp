package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ResolveRecipient finds a peer the bridge already knows, for freezing a draft.
// It never asks Telegram: recipients come from chats and contacts already read.
func (r *Runtime) ResolveRecipient(ctx context.Context, peerID string) (ResolvedPeer, error) {
	account := r.AccountID()
	if account == 0 {
		return ResolvedPeer{}, ErrClosed
	}
	p, err := r.knownPeer(ctx, peerID, true)
	if err != nil {
		return ResolvedPeer{}, err
	}
	return ResolvedPeer{Ref: p.Ref, AccountID: strconv.FormatInt(account, 10), PeerKind: p.Kind, Name: p.Name, Username: p.Username}, nil
}

// Send delivers a draft the approval manager has consumed, from the account it
// was approved for. Errors that do not wrap ErrSendFailed or ErrClosed leave it
// uncertain whether the message arrived. The message's random ID lets Telegram
// drop a duplicate if the request is resent at the protocol level.
func (r *Runtime) Send(ctx context.Context, draft FrozenDraft) (SendReceipt, error) {
	if !r.online() {
		return SendReceipt{}, ErrClosed
	}
	if strconv.FormatInt(r.AccountID(), 10) != draft.Payload.AccountID {
		return SendReceipt{}, userError(ErrSendFailed, "Another Telegram account is logged in now: this message was approved for a different account.")
	}
	peer := inputPeer(draft.Peer)
	var updates tg.UpdatesClass
	var err error
	if draft.Payload.Kind == "text" {
		updates, err = r.api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: peer, Message: draft.Payload.Message, RandomID: draft.RandomID})
	} else {
		media, uploadErr := r.uploadMedia(ctx, draft)
		if uploadErr != nil {
			return SendReceipt{}, userError(ErrSendFailed, "The file could not be uploaded to Telegram.")
		}
		updates, err = r.api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{Peer: peer, Media: media, RandomID: draft.RandomID})
	}
	if err != nil {
		return SendReceipt{}, sendError(err)
	}
	return SendReceipt{Status: "sent", MessageID: sentMessageID(updates, draft.RandomID)}, nil
}

// sendError tells a refusal by Telegram, after which nothing was sent, from an interrupted request.
func sendError(err error) error {
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return fmt.Errorf("%w: %w", ErrSendFailed, userError(ErrRateLimited,
			fmt.Sprintf("Telegram did not send the message: this account must wait %d seconds before sending again.", int(wait.Seconds()))))
	}
	if rpc, ok := tgerr.As(err); ok {
		return userError(ErrSendFailed, "Telegram refused the message ("+rpc.Type+").")
	}
	return err
}

// uploadMedia uploads the frozen attachment bytes; nothing is visible to anyone until the message is sent.
func (r *Runtime) uploadMedia(ctx context.Context, draft FrozenDraft) (tg.InputMediaClass, error) {
	a := draft.Payload.Attachment
	file, err := uploader.NewUploader(r.api).FromBytes(ctx, a.Name, draft.Media)
	if err != nil {
		return nil, err
	}
	mime, _, _ := strings.Cut(a.MIME, ";")
	switch {
	case draft.Payload.Kind == "voice":
		seconds, _ := AnalyzeOpus(draft.Media) // validated when the draft was frozen
		return &tg.InputMediaUploadedDocument{File: file, MimeType: mime,
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: int(seconds)}}}, nil
	case mime == "image/jpeg" || mime == "image/png":
		return &tg.InputMediaUploadedPhoto{File: file}, nil
	}
	return &tg.InputMediaUploadedDocument{File: file, MimeType: mime, ForceFile: true,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: a.Name}}}, nil
}

func sentMessageID(updates tg.UpdatesClass, randomID int64) string {
	var list []tg.UpdateClass
	switch u := updates.(type) {
	case *tg.UpdateShortSentMessage:
		return strconv.Itoa(u.ID)
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	}
	for _, u := range list {
		if m, ok := u.(*tg.UpdateMessageID); ok && m.RandomID == randomID {
			return strconv.Itoa(m.ID)
		}
	}
	return ""
}

var defaultExtension = map[string]string{
	"audio/ogg": ".ogg", "audio/mpeg": ".mp3", "audio/mp4": ".m4a", "video/mp4": ".mp4",
	"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp", "application/pdf": ".pdf",
}

// Download fetches a message again, for a current file reference, and streams
// its photo or document into the private downloads directory.
func (r *Runtime) Download(ctx context.Context, chatID, messageID string) (DownloadedMedia, error) {
	if !r.online() {
		return DownloadedMedia{}, ErrClosed
	}
	chat, err := r.knownPeer(ctx, chatID, true)
	if err != nil {
		return DownloadedMedia{}, err
	}
	id := atoiOrZero(messageID)
	msg, err := r.fetchMessage(ctx, chat, id)
	if err != nil {
		return DownloadedMedia{}, err
	}
	record, _ := cachedMessage(msg, r.AccountID())
	if record.Expiring {
		return DownloadedMedia{}, userError(ErrUnsupportedMedia, "Self-destructing media is not downloaded.")
	}
	location, size, ok := mediaLocation(msg.Media)
	if !ok {
		return DownloadedMedia{}, userError(ErrMediaNotFound, "This message has no downloadable photo or file.")
	}
	if size > maxDownloadBytes {
		return DownloadedMedia{}, userError(ErrUnsupportedMedia, fmt.Sprintf("Files larger than %d MiB are not downloaded.", maxDownloadBytes>>20))
	}
	name := record.MediaName
	if name == "" {
		name = record.MediaType + defaultExtension[record.MediaMIME]
	}
	reader, writer := io.Pipe()
	go func() {
		_, err := downloader.NewDownloader().Download(r.api, location).Stream(ctx, writer)
		writer.CloseWithError(err)
	}()
	media, err := SaveDownloadedMedia(r.cfg.DataDir, name, reader, maxDownloadBytes)
	reader.Close() // unblocks the download if saving stopped early
	if err != nil {
		if errors.Is(err, ErrUnsupportedMedia) {
			return DownloadedMedia{}, err
		}
		return DownloadedMedia{}, userError(ErrMediaNotFound, "The file could not be downloaded from Telegram.")
	}
	media.ChatID, media.MessageID, media.Duration = chatID, messageID, record.MediaDuration
	return media, nil
}

// fetchMessage reads one message of a chat. In private chats and basic groups
// message IDs are account-wide, so the result is checked against the chat.
func (r *Runtime) fetchMessage(ctx context.Context, chat StoredPeer, id int) (*tg.Message, error) {
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: id}}
	var res tg.MessagesMessagesClass
	err := r.telegramCall(ctx, func() (err error) {
		if chat.Ref.Type == "channel" {
			res, err = r.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: chat.Ref.ID, AccessHash: chat.Ref.AccessHash}, ID: ids})
		} else {
			res, err = r.api.MessagesGetMessages(ctx, ids)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if page, ok := res.AsModified(); ok {
		for _, m := range page.GetMessages() {
			if m, ok := m.(*tg.Message); ok && m.ID == id && peerID(m.PeerID) == chat.PeerID {
				return m, nil
			}
		}
	}
	return nil, userError(ErrMediaNotFound, "This message does not exist or was deleted.")
}

// mediaLocation returns where a message's photo (largest size) or document can be downloaded.
func mediaLocation(media tg.MessageMediaClass) (tg.InputFileLocationClass, int64, bool) {
	switch m := media.(type) {
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok {
			return nil, 0, false
		}
		return &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}, doc.Size, true
	case *tg.MessageMediaPhoto:
		photo, ok := m.Photo.(*tg.Photo)
		if !ok {
			return nil, 0, false
		}
		var best string
		var bestArea int
		var size int64
		for _, s := range photo.Sizes {
			switch s := s.(type) {
			case *tg.PhotoSize:
				if area := s.W * s.H; area > bestArea {
					best, bestArea, size = s.Type, area, int64(s.Size)
				}
			case *tg.PhotoSizeProgressive:
				if area := s.W * s.H; area > bestArea && len(s.Sizes) > 0 {
					best, bestArea, size = s.Type, area, int64(s.Sizes[len(s.Sizes)-1])
				}
			}
		}
		if best == "" {
			return nil, 0, false
		}
		return &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: best}, size, true
	}
	return nil, 0, false
}
