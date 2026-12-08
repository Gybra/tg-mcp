package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	logFileName = "bridge.log"
	maxLogBytes = 5 * 1024 * 1024
)

var errNotSetUp = errors.New("tg-mcp is not set up")

// runBridge runs the bridge until ctx ends or a client asks it to stop. Holding
// the instance's loopback port makes it the only bridge for that account. ready, if set, is
// called once the API accepts requests.
func runBridge(ctx context.Context, dataDir string, stderr io.Writer, ready func()) error {
	app, err := LoadAppConfig(dataDir)
	if errors.Is(err, ErrNotConfigured) {
		return fmt.Errorf("%w: run tg-mcp setup (in Pi, /telegram-setup)", errNotSetUp)
	}
	if err != nil {
		return err
	}
	token, err := LoadOrCreateToken(dataDir, rand.Reader)
	if err != nil {
		return err
	}
	logFile, err := openLogFile(dataDir)
	if err != nil {
		return err
	}
	defer logFile.Close()
	logger := slog.New(slog.NewTextHandler(io.MultiWriter(logFile, stderr), &slog.HandlerOptions{Level: slog.LevelInfo}))

	listener, err := ListenLoopback(app.Address())
	if err != nil {
		logger.Error("could not start", "error", err)
		return err
	}
	store, err := OpenStore(dataDir)
	if err != nil {
		listener.Close()
		return err
	}
	defer store.Close()
	events := NewEventHub()
	runtime := NewRuntime(RuntimeConfig{DataDir: dataDir, App: app, Logger: logger, Events: events}, store)
	approvals := NewApprovalManager(time.Now, rand.Reader, func() (ApproverLease, error) { return LoadApprover(dataDir) })
	defer approvals.Close()

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Ending the event streams lets the HTTP server shut down without waiting for them.
	closeEvents := context.AfterFunc(ctx, events.Close)
	defer closeEvents()
	handler := NewAPI(APIConfig{
		Address:        app.Address(),
		Token:          token,
		RevokeApprover: func() error { return RevokeApprover(dataDir) },
		Status:         runtime.Status,
		Shutdown:       stop,
		Events:         events,
	}, approvals, func(ctx context.Context, in SendInput) (FrozenDraft, error) {
		return FreezeSend(ctx, dataDir, in, runtime.ResolveRecipient)
	}, runtime, runtime)

	var wg sync.WaitGroup
	wg.Go(func() {
		if err := runtime.Run(ctx); err != nil {
			logger.Warn("Telegram connection stopped", "error", redact(err.Error()))
		}
	})
	logger.Info("bridge started", "address", app.Address(), "version", version)
	if ready != nil {
		ready()
	}
	err = RunHTTP(ctx, listener, handler)
	stop()
	wg.Wait()
	logger.Info("bridge stopped")
	return err
}

// openLogFile opens the private log, starting a new one when it grows past maxLogBytes.
func openLogFile(dataDir string) (*os.File, error) {
	if err := EnsurePrivateDir(dataDir); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, logFileName)
	if info, err := os.Lstat(path); err == nil && info.Size() > maxLogBytes {
		os.Rename(path, path+".1")
	}
	if err := EnsurePrivateFile(path); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
}
