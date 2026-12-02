package traffic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const bytesPerGB = 1_000_000_000

type Quota struct {
	log       *zap.Logger
	limit     uint64
	iface     string
	target    *url.URL
	overLimit atomic.Bool
}

func NewQuota(log *zap.Logger, limitGB uint64, iface, redirectURL, publicURL string) (*Quota, error) {
	quota := &Quota{log: log}
	if limitGB == 0 {
		return quota, nil
	}
	if limitGB > math.MaxUint64/bytesPerGB {
		return nil, fmt.Errorf("TRAFFIC_MONTHLY_LIMIT_GB is too large")
	}
	iface = strings.TrimSpace(iface)
	if iface == "" || strings.HasPrefix(iface, "-") || strings.ContainsAny(iface, "+*% \t\r\n") {
		return nil, fmt.Errorf("TRAFFIC_INTERFACE must name a single monitored interface")
	}
	target, err := url.Parse(strings.TrimSpace(redirectURL))
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" ||
		target.User != nil || (target.Path != "" && target.EscapedPath() != "/") ||
		target.ForceQuery || target.RawQuery != "" || strings.Contains(redirectURL, "#") {
		return nil, fmt.Errorf("TRAFFIC_REDIRECT_URL must be an http(s) origin such as https://backup.example.com")
	}
	if local, err := url.Parse(publicURL); err == nil && sameHostname(local, target) {
		return nil, fmt.Errorf("TRAFFIC_REDIRECT_URL must use a different hostname from HOST")
	}
	target.Path, target.RawPath = "", ""
	quota.target = target
	quota.limit = limitGB * bytesPerGB
	quota.iface = iface
	return quota, nil
}

func (q *Quota) Start(ctx context.Context) {
	if q.limit == 0 {
		return
	}
	q.refresh(ctx)
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				q.refresh(ctx)
			}
		}
	}()
}

func (q *Quota) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := readMonthlyTX(ctx, q.iface)
	if err != nil {
		q.log.Warn("Could not refresh traffic quota", zap.String("interface", q.iface), zap.Error(err),
			zap.Bool("redirecting", q.overLimit.Load()))
		return
	}
	overLimit := tx >= q.limit
	q.overLimit.Store(overLimit)
	q.log.Info("Checked monthly outbound traffic", zap.String("interface", q.iface), zap.Uint64("tx_bytes", tx),
		zap.Uint64("limit_bytes", q.limit), zap.Bool("redirecting", overLimit))
}

func readMonthlyTX(ctx context.Context, iface string) (uint64, error) {
	// Older vnStat releases omit MonthRotate from JSON.
	conf, err := runVNStat(ctx, "--showconfig")
	if err != nil {
		return 0, err
	}
	if err := validateVNStatConfig(string(conf)); err != nil {
		return 0, err
	}
	data, err := runVNStat(ctx, "-i", iface, "--json", "m", "1")
	if err != nil {
		return 0, err
	}
	return monthlyTX(data, iface, time.Now())
}

func runVNStat(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "vnstat", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err == nil {
		return data, nil
	}
	details := strings.TrimSpace(stderr.String())
	if details == "" {
		details = strings.TrimSpace(string(data))
	}
	if details != "" {
		return nil, fmt.Errorf("vnStat %s: %w: %s", strings.Join(args, " "), err, details)
	}
	return nil, fmt.Errorf("vnStat %s: %w", strings.Join(args, " "), err)
}

func validateVNStatConfig(config string) error {
	var rotateDay string
	for _, line := range strings.Split(config, "\n") {
		// --showconfig prefixes settings with their default value with a semicolon.
		fields := strings.Fields(strings.TrimLeft(strings.TrimSpace(line), ";"))
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MonthRotate":
			rotateDay = fields[1]
		case "MonthlyMonths":
			if fields[1] == "0" {
				return fmt.Errorf("vnStat monthly statistics are disabled (MonthlyMonths 0)")
			}
		}
	}
	if rotateDay == "" {
		return fmt.Errorf("vnStat --showconfig did not report MonthRotate")
	}
	if rotateDay != "1" {
		return fmt.Errorf("vnStat must use MonthRotate 1 for calendar-month quotas (got %s)", rotateDay)
	}
	return nil
}

type vnstatDate struct {
	Year  int
	Month time.Month
	Day   int
}

func monthlyTX(data []byte, iface string, now time.Time) (uint64, error) {
	var report struct {
		Interfaces []struct {
			Name    string
			Updated struct {
				Date      vnstatDate
				Time      struct{ Hour, Minute int }
				Timestamp int64
			}
			Traffic struct {
				Month []struct {
					Date vnstatDate
					TX   *uint64
				}
			}
		}
	}
	if err := json.Unmarshal(data, &report); err != nil {
		return 0, fmt.Errorf("decode vnStat JSON: %w", err)
	}
	if len(report.Interfaces) != 1 || report.Interfaces[0].Name != iface {
		return 0, fmt.Errorf("vnStat did not return data for %q", iface)
	}
	stats := report.Interfaces[0]
	updated := time.Unix(stats.Updated.Timestamp, 0)
	if stats.Updated.Timestamp == 0 {
		// Both the CLI and FSB use the same local timezone for older reports.
		date, clock := stats.Updated.Date, stats.Updated.Time
		updated = time.Date(date.Year, date.Month, date.Day, clock.Hour, clock.Minute, 0, 0, now.Location())
	}
	if age := now.Sub(updated); age > 2*time.Hour || age < -time.Hour {
		return 0, fmt.Errorf("vnStat update timestamp is out of range: %s", updated.Format(time.RFC3339))
	}
	if stats.Traffic.Month == nil {
		return 0, fmt.Errorf("vnStat JSON is missing monthly statistics")
	}
	for _, month := range stats.Traffic.Month {
		if month.Date.Year <= 0 || month.Date.Month < time.January || month.Date.Month > time.December || month.TX == nil {
			return 0, fmt.Errorf("vnStat JSON contains an invalid monthly TX entry")
		}
		if month.Date.Year > now.Year() || (month.Date.Year == now.Year() && month.Date.Month > now.Month()) {
			return 0, fmt.Errorf("vnStat JSON contains a future monthly entry")
		}
		if month.Date.Year == now.Year() && month.Date.Month == now.Month() {
			return *month.TX, nil
		}
	}
	return 0, nil
}

func sameHostname(a, b *url.URL) bool {
	return strings.EqualFold(strings.TrimSuffix(a.Hostname(), "."), strings.TrimSuffix(b.Hostname(), "."))
}

func (q *Quota) redirectOrigin(host string) string {
	if !q.overLimit.Load() || sameHostname(&url.URL{Host: host}, q.target) {
		return ""
	}
	return q.target.String()
}

func (q *Quota) RedirectOrigin(host string) string {
	if q == nil {
		return ""
	}
	return q.redirectOrigin(host)
}

func (q *Quota) SetOverLimitForTest(over bool) {
	if q != nil {
		q.overLimit.Store(over)
	}
}

func (q *Quota) Redirect(ctx *gin.Context) {
	if origin := q.redirectOrigin(ctx.Request.Host); origin != "" {
		ctx.Header("Cache-Control", "no-store")
		ctx.Header("Location", origin+ctx.Request.URL.RequestURI())
		ctx.AbortWithStatus(http.StatusFound)
	}
}

// Check gives Nginx the quota decision before it looks up a cached slice.
func (q *Quota) Check(ctx *gin.Context) {
	if origin := q.redirectOrigin(ctx.Request.Host); origin != "" {
		ctx.Header("Location", origin)
		ctx.Status(http.StatusForbidden)
		return
	}
	ctx.Status(http.StatusNoContent)
}
