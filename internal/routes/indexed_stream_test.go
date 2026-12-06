package routes

import (
	"EverythingSuckz/fsb/internal/bot"
	"EverythingSuckz/fsb/internal/mediaindex"
	"EverythingSuckz/fsb/internal/playauth"
	"EverythingSuckz/fsb/internal/types"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func TestIndexedAndLegacyStreamRoutes(t *testing.T) {
	router := gin.New()
	Load(zap.NewNop(), router, mediaindex.Index{
		"S0001-ld": {ChannelID: 1111111111, MessageID: 42},
		"00001":    {ChannelID: 2222222222, MessageID: 42},
	}, nil)
	for _, check := range []struct {
		path string
		code int
	}{
		{"/v/missing.mp4", http.StatusNotFound},
		{"/stream/index/missing", http.StatusNotFound},
		{"/stream/index/S0001-ld", http.StatusBadRequest},
		{"/stream/index/00001", http.StatusBadRequest},
		{"/stream/42", http.StatusBadRequest},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, check.path, nil))
		if response.Code != check.code {
			t.Errorf("%s: got %d, want %d", check.path, response.Code, check.code)
		}
	}
}

func TestStreamRoutesWithPlayAuthEnforce(t *testing.T) {
	auth, err := playauth.New(zap.NewNop(), "route-secret", playauth.ModeEnforce, "cdn.196212.xyz", "exempt-sec")
	if err != nil {
		t.Fatalf("playauth.New failed: %v", err)
	}
	router := gin.New()
	Load(zap.NewNop(), router, mediaindex.Index{
		"S0001-ld": {ChannelID: 1111111111, MessageID: 42},
	}, auth)

	// Missing signature on non-exempt host -> 401
	res := httptest.NewRecorder()
	router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "http://cx.196212.xyz/v/S0001-ld", nil))
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned /v got %d, want 401", res.Code)
	}

	// Forged exempt host without exempt secret header -> 401
	resForged := httptest.NewRecorder()
	router.ServeHTTP(resForged, httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/v/missing.mp4", nil))
	if resForged.Code != http.StatusUnauthorized {
		t.Fatalf("forged exempt host /v/missing got %d, want 401", resForged.Code)
	}

	// Valid signature for non-existent key -> proceeds past auth and returns 404
	exp := time.Now().Add(time.Hour).Unix()
	sig := auth.SignVideoKey("missing", exp)
	resSigned := httptest.NewRecorder()
	router.ServeHTTP(resSigned, httptest.NewRequest(http.MethodGet, "http://cx.196212.xyz/v/missing.mp4?exp="+strconv.FormatInt(exp, 10)+"&sig="+sig, nil))
	if resSigned.Code != http.StatusNotFound {
		t.Fatalf("signed /v/missing got %d, want 404", resSigned.Code)
	}

	// Exempt host with valid exempt secret header -> proceeds past auth and returns 404
	reqExempt := httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/v/missing.mp4", nil)
	reqExempt.Header.Set(playauth.ExemptSecretHeader, "exempt-sec")
	resExempt := httptest.NewRecorder()
	router.ServeHTTP(resExempt, reqExempt)
	if resExempt.Code != http.StatusNotFound {
		t.Fatalf("exempt /v/missing with header got %d, want 404", resExempt.Code)
	}

	// Unsigned /stream -> 401
	resStream := httptest.NewRecorder()
	router.ServeHTTP(resStream, httptest.NewRequest(http.MethodGet, "http://cx.196212.xyz/stream/42?hash=abc", nil))
	if resStream.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned /stream got %d, want 401", resStream.Code)
	}
}

func TestStreamByFileNameServesDirectStreamHeaders(t *testing.T) {
	origFetch := fetchFileFunc
	t.Cleanup(func() {
		fetchFileFunc = origFetch
	})
	fetchFileFunc = func(_ context.Context, _ mediaindex.Message) (*types.File, *bot.Worker, error) {
		return &types.File{
			FileSize: 4096,
			FileName: "S0001-ld.mp4",
			MimeType: "video/mp4",
			ID:       999,
		}, nil, nil
	}

	router := gin.New()
	Load(zap.NewNop(), router, mediaindex.Index{
		"S0001-ld": {ChannelID: 1111111111, MessageID: 42},
	}, nil)

	// Full HEAD request -> 200 OK without 302 redirect
	resFull := httptest.NewRecorder()
	router.ServeHTTP(resFull, httptest.NewRequest(http.MethodHead, "/v/S0001-ld", nil))
	if resFull.Code != http.StatusOK {
		t.Fatalf("HEAD /v/S0001-ld got %d, want 200", resFull.Code)
	}
	if loc := resFull.Header().Get("Location"); loc != "" {
		t.Fatalf("unexpected redirect Location %q", loc)
	}
	if got := resFull.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
	if got := resFull.Header().Get("ETag"); got != `"3e7-1000"` {
		t.Fatalf("ETag = %q, want \"3e7-1000\"", got)
	}
	if got := resFull.Header().Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", got)
	}
	if got := resFull.Header().Get("Content-Length"); got != "4096" {
		t.Fatalf("Content-Length = %q, want 4096", got)
	}
	if got := resFull.Header().Get("Content-Disposition"); got != `inline; filename="S0001-ld.mp4"` {
		t.Fatalf("Content-Disposition = %q", got)
	}

	// Range HEAD request -> 206 Partial Content without 302 redirect
	reqRange := httptest.NewRequest(http.MethodHead, "/v/S0001-ld", nil)
	reqRange.Header.Set("Range", "bytes=0-1023")
	resRange := httptest.NewRecorder()
	router.ServeHTTP(resRange, reqRange)
	if resRange.Code != http.StatusPartialContent {
		t.Fatalf("HEAD Range /v/S0001-ld got %d, want 206", resRange.Code)
	}
	if loc := resRange.Header().Get("Location"); loc != "" {
		t.Fatalf("unexpected redirect Location %q", loc)
	}
	if got := resRange.Header().Get("Content-Range"); got != "bytes 0-1023/4096" {
		t.Fatalf("Content-Range = %q, want bytes 0-1023/4096", got)
	}
	if got := resRange.Header().Get("Content-Length"); got != "1024" {
		t.Fatalf("Content-Length = %q, want 1024", got)
	}

	// Out-of-bounds Range request -> 416 Range Not Satisfiable with Content-Range: bytes */4096
	reqInvalidRange := httptest.NewRequest(http.MethodGet, "/v/S0001-ld", nil)
	reqInvalidRange.Header.Set("Range", "bytes=8192-9000")
	resInvalidRange := httptest.NewRecorder()
	router.ServeHTTP(resInvalidRange, reqInvalidRange)
	if resInvalidRange.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("out-of-bounds Range got %d, want 416", resInvalidRange.Code)
	}
	if got := resInvalidRange.Header().Get("Content-Range"); got != "bytes */4096" {
		t.Fatalf("416 Content-Range = %q, want bytes */4096", got)
	}
}
