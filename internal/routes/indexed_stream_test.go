package routes

import (
	"EverythingSuckz/fsb/internal/mediaindex"
	"EverythingSuckz/fsb/internal/playauth"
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

func TestIndexedStreamPathKeepsExistingCacheKey(t *testing.T) {
	series := mediaindex.Message{ChannelID: 1111111111, MessageID: 42}
	chat := mediaindex.Message{ChannelID: 2222222222, MessageID: 42}
	if got := indexedStreamPath(series.ChannelID, "S0001", series); got != "/stream/42" {
		t.Errorf("existing channel stream path = %q", got)
	}
	if got := indexedStreamPath(series.ChannelID, "22000", chat); got != "/stream/index/22000" {
		t.Errorf("other channel stream path = %q", got)
	}
}
