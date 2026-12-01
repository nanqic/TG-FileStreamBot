package utils

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
)

func TestIsTGConnectionError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{tgerr.New(400, "CONNECTION_NOT_INITED"), true},
		{fmt.Errorf("rpcDoRequest: %w", tgerr.New(400, "CONNECTION_NOT_INITED")), true},
		{tgerr.New(406, "AUTH_KEY_DUPLICATED"), true},
		{fmt.Errorf("rpcDoRequest: %w", tgerr.New(406, "AUTH_KEY_DUPLICATED")), true},
		{fmt.Errorf("invoke: %w", tgerr.New(401, "AUTH_KEY_UNREGISTERED")), true},
		{tgerr.New(400, "MESSAGE_ID_INVALID"), false},
		{tgerr.New(420, "FLOOD_WAIT_30"), false},
		{context.DeadlineExceeded, false},
		{errors.New("CONNECTION_NOT_INITED"), false},
	}
	for _, c := range cases {
		if got := IsTGConnectionError(c.err); got != c.want {
			t.Errorf("IsTGConnectionError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestIsTGSessionResetError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{tgerr.New(406, "AUTH_KEY_DUPLICATED"), true},
		{fmt.Errorf("rpcDoRequest: %w", tgerr.New(406, "AUTH_KEY_DUPLICATED")), true},
		{tgerr.New(401, "AUTH_KEY_UNREGISTERED"), true},
		{tgerr.New(401, "SESSION_REVOKED"), true},
		{tgerr.New(400, "CONNECTION_NOT_INITED"), false},
		{tgerr.New(420, "FLOOD_WAIT_30"), false},
	}
	for _, c := range cases {
		if got := IsTGSessionResetError(c.err); got != c.want {
			t.Errorf("IsTGSessionResetError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestRemoveSessionFiles(t *testing.T) {
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	toRemove := []string{
		filepath.Join(dir, "fsb.session"),
		filepath.Join(dir, "fsb.session-wal"),
		filepath.Join(dir, "fsb.session-shm"),
		filepath.Join(sessionsDir, "worker-0.session"),
	}
	toKeep := []string{
		filepath.Join(dir, "fsb.env"),
		filepath.Join(dir, "video-index.json"),
	}
	for _, p := range append(toRemove, toKeep...) {
		if err := os.WriteFile(p, []byte("test"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removeSessionFilesInDir(dir, zap.NewNop())

	for _, p := range toRemove {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to be removed, stat err = %v", p, err)
		}
	}
	for _, p := range toKeep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to remain, stat err = %v", p, err)
		}
	}
}
