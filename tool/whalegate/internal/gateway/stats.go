package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// usageBucket is one day's counters, either overall or for one platform.
type usageBucket struct {
	Requests     int   `json:"requests"`
	OK           int   `json:"ok"`
	Errors       int   `json:"errors"`
	InputTokens  int   `json:"input_tokens"`
	OutputTokens int   `json:"output_tokens"`
	CachedTokens int   `json:"cached_tokens"`
	DurationMS   int64 `json:"duration_ms"`
}

func (b *usageBucket) add(rec RequestRecord) {
	b.Requests++
	if rec.Status >= 200 && rec.Status < 400 {
		b.OK++
	} else {
		b.Errors++
	}
	b.InputTokens += rec.InputTokens
	b.OutputTokens += rec.OutputTokens
	b.CachedTokens += rec.CachedTokens
	if rec.DurationMS > 0 {
		b.DurationMS += rec.DurationMS
	}
}

func (b *usageBucket) merge(other usageBucket) {
	b.Requests += other.Requests
	b.OK += other.OK
	b.Errors += other.Errors
	b.InputTokens += other.InputTokens
	b.OutputTokens += other.OutputTokens
	b.CachedTokens += other.CachedTokens
	b.DurationMS += other.DurationMS
}

// usageDoc is the on-disk <session_dir>/usage.json document. Days are keyed by
// local calendar date (YYYY-MM-DD) and hold one bucket per platform.
type usageDoc struct {
	Version int                               `json:"version"`
	Days    map[string]map[string]usageBucket `json:"days"`
}

const (
	usageFileVersion      = 1
	usageFlushDelay       = 3 * time.Second
	usageRetentionDays    = 120
	usageStatsDefaultDays = 14
	usageStatsMaxDays     = 90
)

// usageStore keeps per-day, per-platform traffic counters and persists them so
// restarting the gateway does not erase the user's history.
type usageStore struct {
	path string
	log  *slog.Logger

	mu    sync.Mutex
	days  map[string]map[string]usageBucket
	dirty bool
	timer *time.Timer
	// closed stops new debounce timers after Close flushed the final state.
	closed bool
}

func newUsageStore(path string, log *slog.Logger) (*usageStore, error) {
	if log == nil {
		log = slog.Default()
	}
	u := &usageStore{path: path, log: log, days: map[string]map[string]usageBucket{}}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var doc usageDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("gateway: parse %s: %w", path, err)
		}
		if doc.Days != nil {
			u.days = doc.Days
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, fmt.Errorf("gateway: read %s: %w", path, err)
	}
	return u, nil
}

// openUsageStore loads <session_dir>/usage.json.
func (s *Server) openUsageStore() error {
	dir, err := s.sessionDir()
	if err != nil {
		return err
	}
	st, err := newUsageStore(filepath.Join(dir, "usage.json"), s.log)
	if err != nil {
		return err
	}
	s.stats = st
	s.log.Info("usage store ready", "path", st.path)
	return nil
}

// Record adds one finished request to today's counters.
func (u *usageStore) Record(rec RequestRecord) {
	if u == nil {
		return
	}
	ts := rec.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	day := ts.Format("2006-01-02")
	platform := rec.RoutePlatform
	if platform == "" {
		platform = rec.Platform
	}
	if platform == "" {
		platform = "unknown"
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return
	}
	dayMap := u.days[day]
	if dayMap == nil {
		dayMap = map[string]usageBucket{}
		u.days[day] = dayMap
	}
	b := dayMap[platform]
	b.add(rec)
	dayMap[platform] = b
	// Keep the file bounded: drop days older than the retention window.
	cutoff := ts.AddDate(0, 0, -usageRetentionDays).Format("2006-01-02")
	for d := range u.days {
		if d < cutoff {
			delete(u.days, d)
		}
	}
	u.dirty = true
	if u.timer == nil {
		u.timer = time.AfterFunc(usageFlushDelay, u.flushAsync)
	}
}

func (u *usageStore) flushAsync() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.timer = nil
	if !u.dirty || u.closed {
		return
	}
	if err := u.writeLocked(); err != nil {
		u.log.Warn("usage store flush failed", "err", err)
	}
}

// Flush persists pending counters synchronously.
func (u *usageStore) Flush() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.timer != nil {
		u.timer.Stop()
		u.timer = nil
	}
	if !u.dirty {
		return
	}
	if err := u.writeLocked(); err != nil {
		u.log.Warn("usage store flush failed", "err", err)
	}
}

// Close flushes and prevents later writes.
func (u *usageStore) Close() {
	if u == nil {
		return
	}
	u.mu.Lock()
	if u.timer != nil {
		u.timer.Stop()
		u.timer = nil
	}
	if u.dirty {
		if err := u.writeLocked(); err != nil {
			u.log.Warn("usage store final flush failed", "err", err)
		}
	}
	u.closed = true
	u.mu.Unlock()
}

// writeLocked atomically writes the whole document. Callers hold u.mu.
func (u *usageStore) writeLocked() error {
	doc := usageDoc{Version: usageFileVersion, Days: u.days}
	data, err := json.MarshalIndent(&doc, "", "  ")
	if err != nil {
		return fmt.Errorf("gateway: marshal usage store: %w", err)
	}
	dir := filepath.Dir(u.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("gateway: create usage dir: %w", err)
	}
	f, err := os.CreateTemp(dir, filepath.Base(u.path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("gateway: create usage temp: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("gateway: write usage store: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("gateway: close usage store: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fmt.Errorf("gateway: chmod usage store: %w", err)
	}
	if err := os.Rename(tmp, u.path); err != nil {
		return fmt.Errorf("gateway: replace usage store: %w", err)
	}
	tmp = ""
	u.dirty = false
	return nil
}

// statsDay is one day in the console's usage series.
type statsDay struct {
	Date string `json:"date"`
	usageBucket
	Platforms map[string]usageBucket `json:"platforms,omitempty"`
}

// statsResponse is GET /api/stats.
type statsResponse struct {
	Days       int                    `json:"days"`
	Since      string                 `json:"since"`
	Until      string                 `json:"until"`
	Totals     usageBucket            `json:"totals"`
	Series     []statsDay             `json:"series"`
	Platforms  map[string]usageBucket `json:"platforms"`
	RecordedAt string                 `json:"recorded_at"`
}

// Summary returns a zero-filled per-day series ending today plus totals.
func (u *usageStore) Summary(days int) statsResponse {
	if days <= 0 {
		days = usageStatsDefaultDays
	}
	if days > usageStatsMaxDays {
		days = usageStatsMaxDays
	}
	now := time.Now()
	resp := statsResponse{
		Days:       days,
		Until:      now.Format("2006-01-02"),
		Series:     make([]statsDay, 0, days),
		Platforms:  map[string]usageBucket{},
		RecordedAt: formatTokenTime(now),
	}
	start := now.AddDate(0, 0, -(days - 1))
	resp.Since = start.Format("2006-01-02")

	u.mu.Lock()
	defer u.mu.Unlock()
	for i := 0; i < days; i++ {
		date := start.AddDate(0, 0, i).Format("2006-01-02")
		sd := statsDay{Date: date}
		if dayMap, ok := u.days[date]; ok {
			for platform, bucket := range dayMap {
				sd.merge(bucket)
				if sd.Platforms == nil {
					sd.Platforms = map[string]usageBucket{}
				}
				sd.Platforms[platform] = bucket
				pb := resp.Platforms[platform]
				pb.merge(bucket)
				resp.Platforms[platform] = pb
			}
		}
		resp.Totals.merge(sd.usageBucket)
		resp.Series = append(resp.Series, sd)
	}
	return resp
}

// handleStats serves GET /api/stats?days=14.
func (c *console) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	days := usageStatsDefaultDays
	if v := r.URL.Query().Get("days"); v != "" {
		if parsed, err := parseInt(v); err == nil && parsed > 0 {
			days = parsed
		}
	}
	if days > usageStatsMaxDays {
		days = usageStatsMaxDays
	}
	if c.srv.stats == nil {
		writeJSON(w, http.StatusOK, statsResponse{
			Days: days, Series: []statsDay{}, Platforms: map[string]usageBucket{},
			RecordedAt: formatTokenTime(time.Now()),
		})
		return
	}
	writeJSON(w, http.StatusOK, c.srv.stats.Summary(days))
}
