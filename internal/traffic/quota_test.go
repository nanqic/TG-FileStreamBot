package traffic

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func TestMonthlyTX(t *testing.T) {
	now := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	report := `{"interfaces":[{"name":"eth0","updated":{"date":{"year":2026,"month":1,"day":1},"time":{"hour":11,"minute":55}},"traffic":{"month":[
		{"date":{"year":2025,"month":12},"tx":999999999999},
		{"date":{"year":2026,"month":1},"rx":999999999999,"tx":0}
	]}}]}`
	tx, err := monthlyTX([]byte(report), "eth0", now)
	if err != nil || tx != 0 {
		t.Fatalf("current month's TX = %d, %v; want zero bytes", tx, err)
	}
	data := strings.Replace(report, `"tx":0`, `"tx":1000000000`, 1)
	if tx, err := monthlyTX([]byte(data), "eth0", now); err != nil || tx != 1_000_000_000 {
		t.Fatalf("current month's TX = %d, %v; want 1 GB", tx, err)
	}
	for _, data := range []string{
		strings.Replace(report, `"name":"eth0"`, `"name":"eth1"`, 1),
		strings.Replace(report, `"hour":11`, `"hour":8`, 1),
		strings.Replace(report, `"tx":0`, `"tx":null`, 1),
		strings.Replace(report, `"month":[`, `"unexpected":[`, 1),
		strings.Replace(report, `"year":2026,"month":1}`, `"year":2026,"month":2}`, 1),
	} {
		if _, err := monthlyTX([]byte(data), "eth0", now); err == nil {
			t.Errorf("accepted invalid monthly report: %s", data)
		}
	}
	previousMonthOnly := strings.Replace(report, `,"tx":0}`, `,"tx":999999999999}`, 1)
	previousMonthOnly = strings.Replace(previousMonthOnly, `"year":2026,"month":1}`, `"year":2025,"month":11}`, 1)
	emptyMonths := report[:strings.Index(report, `"month":[`)] + `"month":[]}}]}`
	for _, data := range []string{previousMonthOnly, emptyMonths} {
		if tx, err := monthlyTX([]byte(data), "eth0", now); err != nil || tx != 0 {
			t.Fatalf("new month with no entry: got %d, %v; want zero bytes", tx, err)
		}
	}
	withEpoch := strings.Replace(report, `"time":{"hour":11,"minute":55}`, `"time":{"hour":19,"minute":55},"timestamp":1767268500`, 1)
	if tx, err := monthlyTX([]byte(withEpoch), "eth0", now); err != nil || tx != 0 {
		t.Fatalf("timestamp with different wall clock: got %d, %v; want zero bytes", tx, err)
	}
}

func TestValidateVNStatConfig(t *testing.T) {
	for _, config := range []string{";MonthRotate 1\n;MonthlyMonths 25", "MonthRotate 1\nMonthlyMonths -1"} {
		if err := validateVNStatConfig(config); err != nil {
			t.Errorf("valid vnStat config rejected: %v", err)
		}
	}
	for _, config := range []string{"MonthRotate 15", "MonthRotate 1\nMonthlyMonths 0", "MonthRotateAffectsYears 1"} {
		if err := validateVNStatConfig(config); err == nil {
			t.Errorf("accepted invalid vnStat config %q", config)
		}
	}
}

func TestQuotaConfiguration(t *testing.T) {
	log := zap.NewNop()
	if q, err := NewQuota(log, 0, "", "", "https://main.example.com"); err != nil || q.limit != 0 {
		t.Fatalf("disabled quota: %v", err)
	}
	for _, target := range []string{"", "//backup.example.com", "https://backup.example.com/path", "https://main.example.com:443"} {
		if _, err := NewQuota(log, 1, "eth0", target, "https://main.example.com"); err == nil {
			t.Errorf("accepted invalid redirect origin %q", target)
		}
	}
}

func TestQuotaRedirect(t *testing.T) {
	q, err := NewQuota(zap.NewNop(), 1, "eth0", "https://backup.example.com/", "https://main.example.com")
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/_fsb/traffic-quota", q.Check)
	router.GET("/v/:key", q.Redirect, func(ctx *gin.Context) { ctx.Status(http.StatusAccepted) })
	for _, tc := range []struct {
		name     string
		over     bool
		request  string
		status   int
		location string
	}{
		{"within quota", false, "http://main.example.com/v/a", http.StatusAccepted, ""},
		{"redirect", true, "http://main.example.com/v/a%2Bb?hash=abc&title=x%20y&d=1&d=2", http.StatusFound, "https://backup.example.com/v/a%2Bb?hash=abc&title=x%20y&d=1&d=2"},
		{"self redirect avoided", true, "http://BACKUP.example.com.:8080/v/a", http.StatusAccepted, ""},
		{"cache gate within quota", false, "http://main.example.com/_fsb/traffic-quota", http.StatusNoContent, ""},
		{"cache gate over quota", true, "http://main.example.com/_fsb/traffic-quota", http.StatusForbidden, "https://backup.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q.overLimit.Store(tc.over)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.request, nil))
			if response.Code != tc.status || response.Header().Get("Location") != tc.location {
				t.Fatalf("got %d, %q; want %d, %q", response.Code, response.Header().Get("Location"), tc.status, tc.location)
			}
			if tc.status == http.StatusFound && response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("quota redirect must not be cached")
			}
		})
	}
}
