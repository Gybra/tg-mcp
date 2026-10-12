package main

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func approvedText(text string) FrozenDraft {
	return FrozenDraft{
		Input:    SendInput{Kind: "text", Recipient: "user:1000002", Message: text},
		Payload:  ApprovalPayload{Version: 1, AccountID: "1000001", PeerID: "user:1000002", PeerKind: "user", Message: text, Kind: "text"},
		Peer:     PeerRef{Type: "user", ID: 1000002, AccessHash: 11},
		RandomID: 4242,
	}
}

func approvedMedia(kind, name, mime string, data []byte) FrozenDraft {
	d := approvedText("")
	d.Input.Kind, d.Input.MediaID, d.Payload.Kind = kind, name, kind
	d.Payload.Attachment = &AttachmentView{ID: name, Name: name, MIME: mime, Size: int64(len(data)), SHA256: sha256Hex(data)}
	d.Media = data
	return d
}

func TestSendTextExact(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesSendMessageRequest)
		if req.Message != "Ciao ⟨exact⟩\n" || req.RandomID != 4242 || req.Peer.String() != adaInput.String() || len(req.Entities) != 0 {
			t.Errorf("send request: %+v", req)
		}
	}).ThenResult(&tg.UpdateShortSentMessage{ID: 77, Date: int(at(1).Unix())})
	receipt, err := r.Send(ctx, approvedText("Ciao ⟨exact⟩\n"))
	if err != nil || receipt != (SendReceipt{Status: "sent", MessageID: "77"}) {
		t.Fatalf("Send = %+v, %v", receipt, err)
	}
}

func TestSendPhoto(t *testing.T) {
	r, mock := onlineRuntime(t)
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 1, 2, 3}
	mock.ExpectFunc(func(b bin.Encoder) {
		if req := b.(*tg.UploadSaveFilePartRequest); string(req.Bytes) != string(jpeg) {
			t.Errorf("uploaded bytes differ from the frozen ones")
		}
	}).ThenTrue()
	mock.ExpectFunc(func(b bin.Encoder) {
		req := b.(*tg.MessagesSendMediaRequest)
		if _, ok := req.Media.(*tg.InputMediaUploadedPhoto); !ok || req.RandomID != 4242 || req.Message != "" {
			t.Errorf("send media: %+v", req)
		}
	}).ThenResult(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: 78, RandomID: 4242}}})
	receipt, err := r.Send(ctx, approvedMedia("file", "photo.jpg", "image/jpeg", jpeg))
	if err != nil || receipt.MessageID != "78" {
		t.Fatalf("Send = %+v, %v", receipt, err)
	}
}

func TestSendFileAsDocument(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(b bin.Encoder) { _ = b.(*tg.UploadSaveFilePartRequest) }).ThenTrue()
	mock.ExpectFunc(func(b bin.Encoder) {
		media, ok := b.(*tg.MessagesSendMediaRequest).Media.(*tg.InputMediaUploadedDocument)
		if !ok || media.MimeType != "application/pdf" || !media.ForceFile || len(media.Attributes) != 1 ||
			media.Attributes[0].(*tg.DocumentAttributeFilename).FileName != "report.pdf" {
			t.Errorf("document media: %+v", b)
		}
	}).ThenResult(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: 79, RandomID: 4242}}})
	if _, err := r.Send(ctx, approvedMedia("file", "report.pdf", "application/pdf", []byte("%PDF-1.7"))); err != nil {
		t.Fatal(err)
	}
}

func TestSendVoiceAttributes(t *testing.T) {
	r, mock := onlineRuntime(t)
	voice := opusSample(48000*3, 312)
	mock.ExpectFunc(func(b bin.Encoder) { _ = b.(*tg.UploadSaveFilePartRequest) }).ThenTrue()
	mock.ExpectFunc(func(b bin.Encoder) {
		media, ok := b.(*tg.MessagesSendMediaRequest).Media.(*tg.InputMediaUploadedDocument)
		if !ok || media.MimeType != "audio/ogg" || len(media.Attributes) != 1 {
			t.Fatalf("voice media: %+v", b)
		}
		audio, ok := media.Attributes[0].(*tg.DocumentAttributeAudio)
		if !ok || !audio.Voice || audio.Duration != 3 {
			t.Errorf("voice attribute: %+v", media.Attributes[0])
		}
	}).ThenResult(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: 80, RandomID: 4242}}})
	if _, err := r.Send(ctx, approvedMedia("voice", "memo.ogg", opusMIME, voice)); err != nil {
		t.Fatal(err)
	}
}

func TestSendRejectsOtherAccount(t *testing.T) {
	r, _ := onlineRuntime(t) // any Telegram call would fail the test
	draft := approvedText("hi")
	draft.Payload.AccountID = "1000099"
	if _, err := r.Send(ctx, draft); !errors.Is(err, ErrSendFailed) {
		t.Fatalf("draft of another account: %v", err)
	}
}

func TestSendOffline(t *testing.T) {
	r := newTestRuntime(t)
	if _, err := r.Send(ctx, approvedText("hi")); !errors.Is(err, ErrClosed) {
		t.Fatalf("offline: %v", err)
	}
}

func TestSendRPCErrorIsFailed(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(bin.Encoder) {}).ThenRPCErr(&tgerr.Error{Code: 403, Message: "CHAT_WRITE_FORBIDDEN", Type: "CHAT_WRITE_FORBIDDEN"})
	if _, err := r.Send(ctx, approvedText("hi")); !errors.Is(err, ErrSendFailed) || userMessage(err) == "" {
		t.Fatalf("refused by Telegram: %v", err)
	}
}

func TestSendFloodWaitIsRateLimitedFailure(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(bin.Encoder) {}).ThenFlood(60)
	_, err := r.Send(ctx, approvedText("hi"))
	if !errors.Is(err, ErrSendFailed) || !errors.Is(err, ErrRateLimited) {
		t.Fatalf("flood wait: %v", err)
	}
}

func TestSendTimeoutIsUncertain(t *testing.T) {
	for name, transportErr := range map[string]error{
		"deadline":   context.DeadlineExceeded,
		"connection": &net.OpError{Op: "read", Err: errors.New("connection reset")},
	} {
		t.Run(name, func(t *testing.T) {
			r, mock := onlineRuntime(t)
			mock.ExpectFunc(func(bin.Encoder) {}).ThenErr(transportErr)
			_, err := r.Send(ctx, approvedText("hi"))
			if err == nil || errors.Is(err, ErrSendFailed) || errors.Is(err, ErrClosed) {
				t.Fatalf("an interrupted send must stay uncertain, got %v", err)
			}
		})
	}
}

func TestUploadFailureIsFailed(t *testing.T) {
	r, mock := onlineRuntime(t)
	mock.ExpectFunc(func(bin.Encoder) {}).ThenErr(errors.New("connection reset"))
	if _, err := r.Send(ctx, approvedMedia("file", "report.pdf", "application/pdf", []byte("%PDF-1.7"))); !errors.Is(err, ErrSendFailed) {
		t.Fatalf("an upload failure means nothing was sent: %v", err)
	}
}

func TestResolveRecipient(t *testing.T) {
	r, _ := onlineRuntime(t)
	got, err := r.ResolveRecipient(ctx, "user:1000002")
	want := ResolvedPeer{Ref: PeerRef{Type: "user", ID: 1000002, AccessHash: 11}, AccountID: "1000001", PeerKind: "user", Name: "Ada Lovelace", Username: "adalove"}
	if err != nil || got != want {
		t.Fatalf("ResolveRecipient = %+v, %v", got, err)
	}
	if got, err := r.ResolveRecipient(ctx, "chat:3000001"); err != nil || got.PeerKind != "group" {
		t.Fatalf("basic group: %+v %v", got, err)
	}
	if _, err := r.ResolveRecipient(ctx, "user:1000077"); !errors.Is(err, ErrNotFound) || userMessage(err) == "" {
		t.Fatalf("unknown: %v", err)
	}
	r.store.UpsertPeers(ctx, []StoredPeer{{Ref: PeerRef{Type: "user", ID: 1000005}, PeerRecord: PeerRecord{PeerID: "user:1000005", Kind: "user", Name: "Min"}}})
	if _, err := r.ResolveRecipient(ctx, "user:1000005"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("peer without access hash: %v", err)
	}
	r.setAccount(0)
	if _, err := r.ResolveRecipient(ctx, "user:1000002"); !errors.Is(err, ErrClosed) {
		t.Fatalf("before the session is known: %v", err)
	}
}
