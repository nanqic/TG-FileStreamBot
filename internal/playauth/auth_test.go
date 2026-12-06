package playauth

import (
	"EverythingSuckz/fsb/internal/traffic"
	"net/http"
	"net/http/httptest"
	"net/url"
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

		// /v/* verification via StreamGate
		sigV := auth.SignVideoKey("S0107", exp)
		for _, tc := range []struct {
			name   string
			uri    string
			host   string
			secret string
			want   int
		}{
			{"unsigned /v", "/v/S0107", "cx.196212.xyz", "", http.StatusUnauthorized},
			{"valid /v", "/v/S0107?exp=" + expStr + "&sig=" + sigV, "cx.196212.xyz", "", http.StatusNoContent},
			{"valid /v with ext and title", "/v/S0107.mp4?title=abc&exp=" + expStr + "&sig=" + sigV, "cx.196212.xyz", "", http.StatusNoContent},
			{"wrong key /v", "/v/S0108?exp=" + expStr + "&sig=" + sigV, "cx.196212.xyz", "", http.StatusUnauthorized},
			{"empty /v/", "/v/?exp=" + expStr + "&sig=" + sigV, "cx.196212.xyz", "", http.StatusUnauthorized},
			{"nested /v/a/b", "/v/a/b?exp=" + expStr + "&sig=" + sigV, "cx.196212.xyz", "", http.StatusUnauthorized},
			{"exempt /v with secret", "/v/S0107", "cdn.196212.xyz", "proxy-exempt", http.StatusNoContent},
		} {
			reqV := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/_fsb/stream-gate", nil)
			reqV.Header.Set("X-Original-URI", tc.uri)
			if tc.secret != "" {
				reqV.Header.Set(ExemptSecretHeader, tc.secret)
			}
			resV := httptest.NewRecorder()
			router.ServeHTTP(resV, reqV)
			if resV.Code != tc.want {
				t.Fatalf("%s: got %d, want %d", tc.name, resV.Code, tc.want)
			}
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

	t.Run("exempt quota redirect signs location for enforcing backup origin", func(t *testing.T) {
		overQuota, err := traffic.NewQuota(zap.NewNop(), 1, "eth0", "https://backup.196212.xyz", "https://cdn.196212.xyz")
		if err != nil {
			t.Fatalf("NewQuota failed: %v", err)
		}
		overQuota.SetOverLimitForTest(true)

		auth, _ := New(zap.NewNop(), "sec", ModeEnforce, "cdn.196212.xyz", "proxy-exempt")
		auth.now = func() time.Time { return now }
		backupAuth, _ := New(zap.NewNop(), "sec", ModeEnforce, "", "")
		backupAuth.now = func() time.Time { return now }

		router := gin.New()
		router.GET("/_fsb/stream-gate", auth.StreamGate(overQuota))
		router.GET("/v/:filename", auth.RedirectWithQuota(overQuota), func(ctx *gin.Context) {
			ctx.Status(http.StatusAccepted)
		})

		// 1. Exempt /stream/* over quota -> 403 with signed full URL
		reqStream := httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/_fsb/stream-gate", nil)
		reqStream.Header.Set("X-Original-URI", "/stream/42?hash=h1&title=test")
		reqStream.Header.Set(ExemptSecretHeader, "proxy-exempt")
		resStream := httptest.NewRecorder()
		router.ServeHTTP(resStream, reqStream)
		if resStream.Code != http.StatusForbidden {
			t.Fatalf("exempt over-quota stream-gate got %d, want 403", resStream.Code)
		}
		locStream := resStream.Header().Get("Location")
		parsedStream, err := url.Parse(locStream)
		if err != nil {
			t.Fatalf("parse stream redirect location failed: %v", err)
		}
		if parsedStream.Host != "backup.196212.xyz" || parsedStream.Path != "/stream/42" {
			t.Fatalf("unexpected stream redirect target: %q", locStream)
		}
		qs := parsedStream.Query()
		if _, err := backupAuth.VerifyStreamPath(parsedStream.Path, qs.Get("hash"), qs.Get("exp"), qs.Get("sig"), now); err != nil {
			t.Fatalf("backup origin rejected stream redirect %q: %v", locStream, err)
		}

		// 2. Exempt /v/* over quota via StreamGate -> 403 with signed /v/ URL
		reqGateV := httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/_fsb/stream-gate", nil)
		reqGateV.Header.Set("X-Original-URI", "/v/S0107.mp4?title=abc")
		reqGateV.Header.Set(ExemptSecretHeader, "proxy-exempt")
		resGateV := httptest.NewRecorder()
		router.ServeHTTP(resGateV, reqGateV)
		if resGateV.Code != http.StatusForbidden {
			t.Fatalf("exempt over-quota /v stream-gate got %d, want 403", resGateV.Code)
		}
		locGateV := resGateV.Header().Get("Location")
		parsedGateV, err := url.Parse(locGateV)
		if err != nil {
			t.Fatalf("parse /v stream-gate redirect location failed: %v", err)
		}
		if parsedGateV.Host != "backup.196212.xyz" || parsedGateV.Path != "/v/S0107.mp4" {
			t.Fatalf("unexpected /v stream-gate redirect target: %q", locGateV)
		}
		qGateV := parsedGateV.Query()
		if _, err := backupAuth.VerifyVideoKey("S0107", qGateV.Get("exp"), qGateV.Get("sig"), now); err != nil {
			t.Fatalf("backup origin rejected /v stream-gate redirect %q: %v", locGateV, err)
		}

		// 3. Exempt /v/* over quota -> 302 with signed /v/ URL
		reqV := httptest.NewRequest(http.MethodGet, "http://cdn.196212.xyz/v/S0107.mp4?title=abc", nil)
		reqV.Header.Set(ExemptSecretHeader, "proxy-exempt")
		resV := httptest.NewRecorder()
		router.ServeHTTP(resV, reqV)
		if resV.Code != http.StatusFound {
			t.Fatalf("exempt over-quota /v got %d, want 302", resV.Code)
		}
		locV := resV.Header().Get("Location")
		parsedV, err := url.Parse(locV)
		if err != nil {
			t.Fatalf("parse /v redirect location failed: %v", err)
		}
		qv := parsedV.Query()
		if _, err := backupAuth.VerifyVideoKey("S0107", qv.Get("exp"), qv.Get("sig"), now); err != nil {
			t.Fatalf("backup origin rejected /v redirect %q: %v", locV, err)
		}
	})
}
