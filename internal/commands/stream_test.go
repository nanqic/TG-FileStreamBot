package commands

import (
	"EverythingSuckz/fsb/internal/playauth"
	"net/url"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestBuildStreamLink(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	plain := buildStreamLink("https://cx.196212.xyz/", 1524, "abc123", playauth.ModeOff, "sec", now)
	if plain != "https://cx.196212.xyz/stream/1524?hash=abc123" {
		t.Fatalf("off mode link = %q", plain)
	}

	signed := buildStreamLink("https://cx.196212.xyz", 1524, "abc123", playauth.ModeEnforce, "sec", now)
	parsed, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parse signed link failed: %v", err)
	}
	q := parsed.Query()
	auth, err := playauth.New(zap.NewNop(), "sec", playauth.ModeEnforce, "", "")
	if err != nil {
		t.Fatalf("playauth.New failed: %v", err)
	}
	if _, err := auth.VerifyStreamPath(parsed.Path, q.Get("hash"), q.Get("exp"), q.Get("sig"), now); err != nil {
		t.Fatalf("VerifyStreamPath failed for bot link %q: %v", signed, err)
	}
}
