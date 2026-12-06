package playauth

import (
	"EverythingSuckz/fsb/internal/traffic"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const (
	ModeOff     = "off"
	ModeWarn    = "warn"
	ModeEnforce = "enforce"

	ExemptSecretHeader = "X-FSB-Exempt-Secret"

	clockSkewSeconds = 60
	sigByteLen       = 16
)

var (
	errMissingParams    = errors.New("missing exp or sig")
	errInvalidExp       = errors.New("invalid exp")
	errExpired          = errors.New("signature expired")
	errInvalidSig       = errors.New("invalid signature")
	errInvalidVideoPath = errors.New("invalid video path")
)

type Authorizer struct {
	log          *zap.Logger
	secret       []byte
	mode         string
	exemptHosts  map[string]struct{}
	exemptSecret []byte
	now          func() time.Time
}

// New creates a playback HMAC authorizer. mode must be off, warn, or enforce.
func New(log *zap.Logger, secret, mode, exemptHosts, exemptSecret string) (*Authorizer, error) {
	if log == nil {
		log = zap.NewNop()
	}
	normalizedMode := strings.ToLower(strings.TrimSpace(mode))
	if normalizedMode == "" {
		normalizedMode = ModeOff
	}
	switch normalizedMode {
	case ModeOff, ModeWarn, ModeEnforce:
	default:
		return nil, fmt.Errorf("PLAY_AUTH_MODE must be one of off, warn, enforce (got %q)", mode)
	}
	trimmedSecret := strings.TrimSpace(secret)
	if normalizedMode != ModeOff && trimmedSecret == "" {
		return nil, errors.New("PLAY_HMAC_SECRET is required when PLAY_AUTH_MODE is warn or enforce")
	}

	exempt := make(map[string]struct{})
	for _, raw := range strings.Split(exemptHosts, ",") {
		if host := normalizeHost(raw); host != "" {
			exempt[host] = struct{}{}
		}
	}
	trimmedExemptSecret := strings.TrimSpace(exemptSecret)
	if normalizedMode != ModeOff && len(exempt) > 0 && trimmedExemptSecret == "" {
		return nil, errors.New("PLAY_AUTH_EXEMPT_SECRET is required when PLAY_AUTH_EXEMPT_HOSTS is set")
	}

	return &Authorizer{
		log:          log,
		secret:       []byte(trimmedSecret),
		mode:         normalizedMode,
		exemptHosts:  exempt,
		exemptSecret: []byte(trimmedExemptSecret),
		now:          time.Now,
	}, nil
}

func (a *Authorizer) Enabled() bool {
	return a != nil && a.mode != ModeOff
}

func (a *Authorizer) IsExemptHost(host string) bool {
	if a == nil || len(a.exemptHosts) == 0 {
		return false
	}
	_, ok := a.exemptHosts[normalizeHost(host)]
	return ok
}

// IsExemptRequest only trusts requests carrying the configured shared secret header
// (injected by a trusted proxy such as Cloudflare Transform Rules), optionally restricted
// to PLAY_AUTH_EXEMPT_HOSTS when configured.
func (a *Authorizer) IsExemptRequest(req *http.Request) bool {
	if a == nil || req == nil || len(a.exemptSecret) == 0 {
		return false
	}
	got := req.Header.Get(ExemptSecretHeader)
	if subtle.ConstantTimeCompare([]byte(got), a.exemptSecret) != 1 {
		return false
	}
	if len(a.exemptHosts) > 0 && !a.IsExemptHost(req.Host) {
		return false
	}
	return true
}

func (a *Authorizer) SignVideoKey(key string, exp int64) string {
	return signPayload(a.secret, fmt.Sprintf("v:%s:%d", key, exp))
}

func (a *Authorizer) SignStreamPath(path, hash string, exp int64) string {
	return signPayload(a.secret, fmt.Sprintf("s:%s:%s:%d", path, hash, exp))
}

func SignStreamPathWithSecret(secret, path, hash string, exp int64) string {
	return signPayload([]byte(strings.TrimSpace(secret)), fmt.Sprintf("s:%s:%s:%d", path, hash, exp))
}

func (a *Authorizer) VerifyVideoKey(key, expStr, sig string, now time.Time) (int64, error) {
	return a.verify(fmt.Sprintf("v:%s:", key), expStr, sig, now)
}

func (a *Authorizer) VerifyStreamPath(path, hash, expStr, sig string, now time.Time) (int64, error) {
	return a.verify(fmt.Sprintf("s:%s:%s:", path, hash), expStr, sig, now)
}

// VerifyVideoRequest validates /v/:filename requests and returns the parsed exp on success.
func (a *Authorizer) VerifyVideoRequest(ctx *gin.Context, key string) (int64, bool) {
	if !a.requiresCheck(ctx.Request) {
		return 0, true
	}
	exp, err := a.VerifyVideoKey(key, ctx.Query("exp"), ctx.Query("sig"), a.now())
	if err == nil {
		return exp, true
	}
	a.log.Warn("Playback auth rejected /v request",
		zap.String("mode", a.mode),
		zap.String("host", ctx.Request.Host),
		zap.String("key", key),
		zap.Error(err),
	)
	if a.mode == ModeWarn {
		return 0, true
	}
	ctx.AbortWithStatus(http.StatusUnauthorized)
	return 0, false
}

// VerifyStreamRequest validates direct /stream/* requests as defense-in-depth behind Nginx.
func (a *Authorizer) VerifyStreamRequest(ctx *gin.Context) bool {
	if !a.requiresCheck(ctx.Request) {
		return true
	}
	q := ctx.Request.URL.Query()
	_, err := a.VerifyStreamPath(ctx.Request.URL.Path, q.Get("hash"), q.Get("exp"), q.Get("sig"), a.now())
	if err == nil {
		return true
	}
	a.log.Warn("Playback auth rejected /stream request",
		zap.String("mode", a.mode),
		zap.String("host", ctx.Request.Host),
		zap.String("path", ctx.Request.URL.Path),
		zap.Error(err),
	)
	if a.mode == ModeWarn {
		return true
	}
	ctx.AbortWithStatus(http.StatusUnauthorized)
	return false
}

// RedirectWithQuota replaces quota.Redirect on public routes so exempt CDN requests
// get signed before 302 redirecting to an enforcing backup origin.
func (a *Authorizer) RedirectWithQuota(quota *traffic.Quota) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if quota == nil {
			return
		}
		if origin := quota.RedirectOrigin(ctx.Request.Host); origin != "" {
			targetURI := ctx.Request.URL.RequestURI()
			if a != nil && a.Enabled() && a.IsExemptRequest(ctx.Request) {
				targetURI = a.signExemptRedirectURI(targetURI)
			}
			ctx.Header("Cache-Control", "no-store")
			ctx.Header("Location", origin+targetURI)
			ctx.AbortWithStatus(http.StatusFound)
		}
	}
}

// StreamGate handles Nginx auth_request for /v/ and /stream/: verify HMAC before checking traffic quota.
// Unauthorized requests return 401 so Nginx does not confuse them with 403 quota redirects.
func (a *Authorizer) StreamGate(quota *traffic.Quota) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		rawURI := strings.TrimSpace(ctx.GetHeader("X-Original-URI"))
		if rawURI == "" {
			rawURI = ctx.Request.URL.RequestURI()
		}
		if a.requiresCheck(ctx.Request) {
			parsed, err := url.ParseRequestURI(rawURI)
			if err == nil {
				q := parsed.Query()
				if strings.HasPrefix(parsed.Path, "/v/") {
					key, ok := extractVideoKey(parsed.Path)
					if !ok {
						err = errInvalidVideoPath
					} else {
						_, err = a.VerifyVideoKey(key, q.Get("exp"), q.Get("sig"), a.now())
					}
				} else {
					_, err = a.VerifyStreamPath(parsed.Path, q.Get("hash"), q.Get("exp"), q.Get("sig"), a.now())
				}
			}
			if err != nil {
				a.log.Warn("Stream gate rejected request",
					zap.String("mode", a.mode),
					zap.String("host", ctx.Request.Host),
					zap.String("uri", rawURI),
					zap.Error(err),
				)
				if a.mode == ModeEnforce {
					ctx.AbortWithStatus(http.StatusUnauthorized)
					return
				}
			}
		}
		if quota != nil {
			if origin := quota.RedirectOrigin(ctx.Request.Host); origin != "" {
				targetURI := rawURI
				if a != nil && a.Enabled() && a.IsExemptRequest(ctx.Request) {
					targetURI = a.signExemptRedirectURI(rawURI)
				}
				ctx.Header("Location", origin+targetURI)
				ctx.Status(http.StatusForbidden)
				return
			}
		}
		ctx.Status(http.StatusNoContent)
	}
}

func extractVideoKey(path string) (string, bool) {
	if !strings.HasPrefix(path, "/v/") {
		return "", false
	}
	filename := strings.TrimPrefix(path, "/v/")
	if filename == "" || strings.Contains(filename, "/") {
		return "", false
	}
	key := strings.TrimSuffix(filename, filepath.Ext(filename))
	if key == "" {
		return "", false
	}
	return key, true
}

func (a *Authorizer) signExemptRedirectURI(rawURI string) string {
	parsed, err := url.ParseRequestURI(rawURI)
	if err != nil {
		return rawURI
	}
	q := parsed.Query()
	if q.Get("exp") != "" && q.Get("sig") != "" {
		return rawURI
	}
	exp := a.now().Add(4 * time.Hour).Unix()
	switch {
	case strings.HasPrefix(parsed.Path, "/v/"):
		key, ok := extractVideoKey(parsed.Path)
		if !ok {
			return rawURI
		}
		q.Set("exp", strconv.FormatInt(exp, 10))
		q.Set("sig", a.SignVideoKey(key, exp))
	case strings.HasPrefix(parsed.Path, "/stream/"):
		hash := q.Get("hash")
		if hash == "" {
			return rawURI
		}
		q.Set("exp", strconv.FormatInt(exp, 10))
		q.Set("sig", a.SignStreamPath(parsed.Path, hash, exp))
	default:
		return rawURI
	}
	parsed.RawQuery = q.Encode()
	return parsed.RequestURI()
}

func (a *Authorizer) requiresCheck(req *http.Request) bool {
	return a != nil && a.mode != ModeOff && !a.IsExemptRequest(req)
}

func signPayload(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil)[:sigByteLen])
}

func (a *Authorizer) verify(prefix, expStr, sig string, now time.Time) (int64, error) {
	expStr = strings.TrimSpace(expStr)
	sig = strings.TrimSpace(sig)
	if expStr == "" || sig == "" {
		return 0, errMissingParams
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp <= 0 {
		return 0, errInvalidExp
	}
	if now.Unix() > exp+clockSkewSeconds {
		return 0, errExpired
	}
	gotBytes, err := hex.DecodeString(sig)
	if err != nil || len(gotBytes) != sigByteLen {
		return 0, errInvalidSig
	}
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(prefix + expStr))
	expected := mac.Sum(nil)[:sigByteLen]
	if !hmac.Equal(gotBytes, expected) {
		return 0, errInvalidSig
	}
	return exp, nil
}

func normalizeHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		if parsed, err := url.Parse(trimmed); err == nil {
			trimmed = parsed.Host
		}
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	trimmed = strings.TrimPrefix(trimmed, "[")
	trimmed = strings.TrimSuffix(trimmed, "]")
	return strings.ToLower(strings.TrimSuffix(trimmed, "."))
}
