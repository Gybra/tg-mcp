//go:build manual

package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// dryRunSender stands in for Telegram during manual verification: it reports
// what would have been sent, without the content, and sends nothing.
type dryRunSender struct{}

func (dryRunSender) Send(_ context.Context, draft FrozenDraft) (SendReceipt, error) {
	size, digest := len(draft.Payload.Message), ""
	if a := draft.Payload.Attachment; a != nil {
		size, digest = int(a.Size), " sha256="+a.SHA256[:16]+"…"
	}
	fmt.Printf("DRY RUN, nothing sent: %s to %s (%d bytes%s)\n", draft.Payload.Kind, draft.Payload.PeerID, size, digest)
	return SendReceipt{Status: "sent", MessageID: fmt.Sprintf("%d", time.Now().Unix())}, nil
}

// TestManualDryRunBridge serves the real API on the configured address with real
// approval, pairing and outbox checks, demo chats and a dry-run sender. It never
// contacts Telegram.
//
//	go test -tags manual -run TestManualDryRunBridge -timeout 0 -v .
//
// It uses the real data directory for the API token, the approver pairing and the
// outbox, so the Pi extension and the pairing command work unchanged. Demo chats live
// in a temporary cache. Stop it with Ctrl-C.
func TestManualDryRunBridge(t *testing.T) {
	dataDir, err := defaultDataDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(dataDir); err != nil {
		t.Fatal(err)
	}
	token, err := LoadOrCreateToken(dataDir, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	app, _ := LoadAppConfig(dataDir) // the default address when not configured
	demo := demoRuntime(t)           // fictional chats in a temporary directory, offline
	demo.setAccount(selfID)
	demo.api = nil // offline: reads come from the demo cache
	approvals := NewApprovalManager(time.Now, rand.Reader, func() (ApproverLease, error) { return LoadApprover(dataDir) })
	defer approvals.Close()
	handler := NewAPI(APIConfig{
		Address:        app.Address(),
		Token:          token,
		RevokeApprover: func() error { return RevokeApprover(dataDir) },
		Status:         func() RuntimeStatus { return RuntimeStatus{State: "online", Connected: true, SyncComplete: true} },
	}, approvals, func(ctx context.Context, in SendInput) (FrozenDraft, error) {
		return FreezeSend(ctx, dataDir, in, demo.ResolveRecipient)
	}, dryRunSender{}, &cacheReads{Runtime: demo})
	listener, err := ListenLoopback(app.Address())
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Printf("Dry-run bridge on %s. Data directory: %s. Demo chats: Ada (user:1000002), Book club (chat:3000001).\n", app.Address(), dataDir)
	if err := RunHTTP(ctx, listener, handler); err != nil {
		t.Fatal(err)
	}
}
