package routes

import (
	"EverythingSuckz/fsb/internal/mediaindex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func TestIndexedAndLegacyStreamRoutes(t *testing.T) {
	router := gin.New()
	Load(zap.NewNop(), router, mediaindex.Index{
		"S0001-ld": {ChannelID: 1111111111, MessageID: 42},
		"00001":    {ChannelID: 2222222222, MessageID: 42},
	})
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
