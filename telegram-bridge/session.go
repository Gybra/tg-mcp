package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/gotd/td/session"
)

const sessionFileName = "session.json"

// sessionFile stores gotd's session (the account's authorization key) in an
// owner-only file. It is as sensitive as a logged-in Telegram app.
type sessionFile struct {
	dir string
}

func (s sessionFile) LoadSession(context.Context) ([]byte, error) {
	data, err := readPrivateFile(filepath.Join(s.dir, sessionFileName), 64*1024)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, session.ErrNotFound
	}
	return data, err
}

func (s sessionFile) StoreSession(_ context.Context, data []byte) error {
	return writePrivateFile(filepath.Join(s.dir, sessionFileName), data, true)
}

// hasSession reports whether a session file exists, without reading it.
func hasSession(dataDir string) bool {
	_, err := os.Lstat(filepath.Join(dataDir, sessionFileName))
	return err == nil
}
