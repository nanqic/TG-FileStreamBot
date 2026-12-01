package utils

import (
	"EverythingSuckz/fsb/config"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
)

// Telegram errors that mean the client's connection/session is broken and
// won't recover by simply retrying the same request on the same client.
var tgConnectionErrorTypes = []string{
	"CONNECTION_NOT_INITED",
	"CONNECTION_LAYER_INVALID",
	"AUTH_KEY_DUPLICATED",
	"AUTH_KEY_UNREGISTERED",
	"AUTH_KEY_INVALID",
	"AUTH_KEY_PERM_EMPTY",
	"SESSION_REVOKED",
}

// Telegram errors that mean the persisted auth_key/session itself is permanently
// invalid or revoked and must be deleted before restarting.
var tgSessionResetErrorTypes = []string{
	"AUTH_KEY_DUPLICATED",
	"AUTH_KEY_UNREGISTERED",
	"AUTH_KEY_INVALID",
	"AUTH_KEY_PERM_EMPTY",
	"SESSION_REVOKED",
}

// IsTGConnectionError reports whether err is a broken-connection error from Telegram.
func IsTGConnectionError(err error) bool {
	return err != nil && tgerr.Is(err, tgConnectionErrorTypes...)
}

// IsTGSessionResetError reports whether err indicates the persisted session must be removed.
func IsTGSessionResetError(err error) bool {
	return err != nil && tgerr.Is(err, tgSessionResetErrorTypes...)
}

// RemoveSessionFiles deletes persisted Telegram session files in the working directory
// so the next process start creates fresh auth keys.
func RemoveSessionFiles(log *zap.Logger) {
	removeSessionFilesInDir(".", log)
}

func removeSessionFilesInDir(dir string, log *zap.Logger) {
	targets := []string{
		filepath.Join(dir, "fsb.session"),
		filepath.Join(dir, "fsb.session-wal"),
		filepath.Join(dir, "fsb.session-shm"),
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "sessions", "worker-*.session*")); err != nil {
		if log != nil {
			log.Error("Failed to glob worker session files", zap.Error(err))
		}
	} else {
		targets = append(targets, matches...)
	}

	for _, path := range targets {
		err := os.Remove(path)
		if err == nil {
			if log != nil {
				log.Warn("Removed invalidated Telegram session file", zap.String("path", path))
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) && log != nil {
			log.Error("Failed to remove Telegram session file", zap.String("path", path), zap.Error(err))
		}
	}
}

var (
	tgErrMu              sync.Mutex
	tgErrCounts          = map[int64]int{}
	tgSessionResetNeeded = map[int64]bool{}
)

// ReportTGResult records the outcome of a real Telegram RPC made by clientID.
// A success resets the client's counter; a connection error increments it.
// Once a client hits TG_ERROR_EXIT_THRESHOLD consecutive connection errors the
// process exits with code 1, so systemd (Restart=always) / docker restarts it
// with fresh connections. Other errors (timeouts, cancellations...) are ignored.
func ReportTGResult(clientID int64, err error) {
	if err == nil {
		tgErrMu.Lock()
		delete(tgErrCounts, clientID)
		delete(tgSessionResetNeeded, clientID)
		tgErrMu.Unlock()
		return
	}
	if !IsTGConnectionError(err) {
		return
	}
	isResetErr := IsTGSessionResetError(err)

	tgErrMu.Lock()
	tgErrCounts[clientID]++
	n := tgErrCounts[clientID]
	if isResetErr {
		tgSessionResetNeeded[clientID] = true
	}
	resetSession := tgSessionResetNeeded[clientID]
	tgErrMu.Unlock()

	log := Logger.Named("TGHealth")
	threshold := config.ValueOf.TGErrorExitThreshold
	log.Warn("Telegram connection error",
		zap.Int64("clientID", clientID),
		zap.Int("consecutive", n),
		zap.Int("threshold", threshold),
		zap.Error(err),
	)
	if threshold > 0 && n >= threshold {
		if resetSession {
			RemoveSessionFiles(log)
		}
		log.Error("Too many consecutive Telegram connection errors, exiting so the supervisor can restart the process",
			zap.Int64("clientID", clientID))
		_ = Logger.Sync()
		os.Exit(1)
	}
}
