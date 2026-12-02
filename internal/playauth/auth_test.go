package playauth

import (
	"EverythingSuckz/fsb/internal/traffic"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestNewValidation(t *testing.T) {
	if _, err := New(zap.NewNop(), "", "off", "", ""); err != nil {
		t.Fatalf("off mode without secret should succeed: %v", err)
	}
	if _, err := New(zap.NewNop(), "", "enforce", "", ""); err == nil {
		t.Fatal("enforce mode without secret should fail")
	}
	if _, err := New(zap.NewNop(), "sec", "invalid", "", ""); err == nil {
		t.Fatal("invalid mode should fail")
	}
	if _, err := New(zap.NewNop(), "sec", "enforce", "cdn.196212.xyz", ""); err == nil {
		t.Fatal("exempt hosts without exempt secret should fail in enforce mode")
	}
}

func TestSignAndVerify(t *testing.T) {
	auth, err := New(zap.NewNop(), "test-secret", ModeEnforce, "cdn.196212.xyz, https://cdn2.example.com:8443", "exempt-secret")
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	exp := now.Add(4 * time.Hour).Unix()
	expStr := strconv.FormatInt(exp, 10)

	sig1 := auth.SignVideoKey("S0107-opus", exp)
	if len(sig1) != 32 {
		t.Fatalf("expected 32 hex chars, got %d", len(sig1))
	}
	if gotExp, err := auth.VerifyVideoKey("S0107-opus", expStr, sig1, now); err != nil || gotExp != exp {
		t.Fatalf("VerifyVideoKey failed: exp=%d err=%v", gotExp, err)
	}
	if _, err := auth.VerifyVideoKey("S0108", expStr, sig1, now); err == nil {
		t.Fatal("expected mismatch for different key")
	}
	if _, err := auth.VerifyVideoKey("S0107-opus", expStr, sig1, time.Unix(exp+clockSkewSeconds+1, 0)); err == nil {
		t.Fatal("expected expired error beyond clock skew")
	}
	if _, err := auth.VerifyVideoKey("S0107-opus", expStr, sig1, time.Unix(exp+clockSkewSeconds, 0)); err != nil {
		t.Fatalf("expected within clock skew to succeed: %v", err)
	}

	sig2 := auth.SignStreamPath("/stream/1524", "abc123", exp)
	if sig2 != SignStreamPathWithSecret("test-secret", "/stream/1524", "abc123", exp) {
		t.Fatal("SignStreamPathWithSecret mismatch")
	}
	if _, err := auth.VerifyStreamPath("/stream/1524", "abc123", expStr, sig2, now); err != nil {
		t.Fatalf("VerifyStreamPath failed: %v", err)
	}
	if _, err := auth.VerifyStreamPath("/stream/1525", "abc123", expStr, sig2, now); err == nil {
		t.Fatal("expected mismatch for different path")
	}

	if !auth.IsExemptHost("CDN.196212.xyz:443") || !auth.IsExemptHost("cdn2.example.com") || auth.IsExemptHost("cx.196212.xyz") {
		t.Fatal("exempt host matching failed")
	}
}

func TestStreamGateAndModes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	exp := now.Add(time.Hour).Unix()
	expStr := strconv.FormatInt(exp, 10)

	quota, err := traffic.NewQuota(zap.NewNop(), 0, "", "", "")
	if err != nil {
		t.Fatalf("NewQuota failed: %v", err)
	}

	t.Run("enforce mode", func(t *testing.T) {
		auth, _ := New(zap.NewNop(), "sec", ModeEnforce, "cdn.196212.xyz", "proxy-exempt")
		auth.now = func() time.Time { return now }
		sig2 := auth.SignStreamPath("/stream/42", "h1", exp)

		router := gin.New()
		router.GET("/_fsb/stream-gate", auth.StreamGate(quota))

		// Unauthorized without signature -> 401
		req := httptest.NewRequest(http.MethodGet, "http://cx.196212.xyz/_fsb/stream-gate", nil)
		req.Header.Set("X-Original-URI", "/stream/42?hash=h1")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("missing sig got %d, want 401", res.Code)
		}

		// Valid signature -> 204
		reqValid := httptest.NewRequest(http.MethodGet, "http://cx.196212.xyz/_fsb/stream-gate", nil)
		reqValid.Header.Set("X-Original-URI", "/stream/42?hash=h1&exp="+expStr+"&sig="+sig2)
		resValid := httptest.NewRecorder()
		router.ServeHTTP(resValid, reqValid)
		if resValid.Code != http.StatusNoContent {
			t.Fatalf("valid sig got %d, want 204", resValid.Code)
		}

		// Forged exempt Host without exempt secret -> 401
		reqForgedHost := httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/_fsb/stream-gate", nil)
		reqForgedHost.Header.Set("X-Original-URI", "/stream/42?hash=h1")
		resForgedHost := httptest.NewRecorder()
		router.ServeHTTP(resForgedHost, reqForgedHost)
		if resForgedHost.Code != http.StatusUnauthorized {
			t.Fatalf("forged exempt host without secret got %d, want 401", resForgedHost.Code)
		}

		// Wrong exempt secret -> 401
		reqWrongSecret := httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/_fsb/stream-gate", nil)
		reqWrongSecret.Header.Set("X-Original-URI", "/stream/42?hash=h1")
		reqWrongSecret.Header.Set(ExemptSecretHeader, "wrong")
		resWrongSecret := httptest.NewRecorder()
		router.ServeHTTP(resWrongSecret, reqWrongSecret)
		if resWrongSecret.Code != http.StatusUnauthorized {
			t.Fatalf("wrong exempt secret got %d, want 401", resWrongSecret.Code)
		}

		// Valid exempt host + valid exempt secret -> 204
		reqExempt := httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/_fsb/stream-gate", nil)
		reqExempt.Header.Set("X-Original-URI", "/stream/42?hash=h1")
		reqExempt.Header.Set(ExemptSecretHeader, "proxy-exempt")
		resExempt := httptest.NewRecorder()
		router.ServeHTTP(resExempt, reqExempt)
		if resExempt.Code != http.StatusNoContent {
			t.Fatalf("exempt host with secret got %d, want 204", resExempt.Code)
		}
	})

	t.Run("warn mode allows unsigned", func(t *testing.T) {
		auth, _ := New(zap.NewNop(), "sec", ModeWarn, "", "")
		auth.now = func() time.Time { return now }
		router := gin.New()
		router.GET("/_fsb/stream-gate", auth.StreamGate(quota))

		req := httptest.NewRequest(http.MethodGet, "http://cx.196212.xyz/_fsb/stream-gate", nil)
		req.Header.Set("X-Original-URI", "/stream/42?hash=h1")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != http.StatusNoContent {
			t.Fatalf("warn mode got %d, want 204", res.Code)
		}
	})
}
