package gateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"whalegate/internal/upstream"
	"whalegate/internal/upstream/web"
)

// defaultFirstByteTimeout caps how long a streaming turn waits for the first
// upstream event before giving up. Without it a stuck free model can hold a
// client for the full request timeout (often five minutes).
const defaultFirstByteTimeout = 60 * time.Second

// platformLimitError reports that a platform's own concurrency or rate limit
// refused a request. It maps to HTTP 429 with a Retry-After header, and the
// auto router treats it as a reason to try the next platform immediately.
type platformLimitError struct {
	Code       string
	Message    string
	RetryAfter time.Duration
	// beforeUpstream marks a refusal made before the adapter was called (rpm,
	// concurrency). Only those are refundable: one raised after an upstream
	// error means a request really was sent.
	beforeUpstream bool
}

func (e *platformLimitError) Error() string { return e.Message }

// neverReachedUpstream reports whether err proves no candidate touched an
// upstream (res is nil and the last error is a local refusal: rpm cap,
// concurrency cap, no account in the pool). Such a turn can be refunded to the
// client key's budget: the client will retry, and the retry must not pay twice.
func neverReachedUpstream(res *upstream.Result, err error) bool {
	if res != nil {
		return false
	}
	var ple *platformLimitError
	return errors.As(err, &ple) && ple.beforeUpstream
}

// rateLimiter is a small token bucket for a platform's rpm setting.
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

func newRateLimiter(rpm int) *rateLimiter {
	rate := float64(rpm) / 60.0
	burst := float64(rpm / 10)
	if burst < 1 {
		burst = 1
	}
	if burst > 5 {
		burst = 5
	}
	return &rateLimiter{rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

// allow consumes one token or reports how long until one is available.
func (l *rateLimiter) allow(now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last.IsZero() {
		l.last = now
	}
	elapsed := now.Sub(l.last).Seconds()
	if elapsed > 0 {
		l.tokens += elapsed * l.rate
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.last = now
	}
	if l.tokens >= 1 {
		l.tokens -= 1
		return true, 0
	}
	wait := 0.0
	if l.rate > 0 {
		wait = (1 - l.tokens) / l.rate
	}
	d := time.Duration(wait * float64(time.Second))
	if d < 250*time.Millisecond {
		d = 250 * time.Millisecond
	}
	return false, d
}

// initRouteLimits builds the optional per-platform limiters for a route.
func initRouteLimits(r *platformRoute) {
	p := r.cfg
	if p.MaxConcurrentStreams > 0 {
		r.streamSem = make(chan struct{}, p.MaxConcurrentStreams)
	}
	if p.MaxConcurrentRequests > 0 {
		r.reqSem = make(chan struct{}, p.MaxConcurrentRequests)
	}
	if p.RPM > 0 {
		r.limiter = newRateLimiter(p.RPM)
	}
	r.firstByteTimeout = p.FirstByteTimeout.D(defaultFirstByteTimeout)
}

func (r *platformRoute) acquireStream(ctx context.Context) (func(), error) {
	return r.acquireSlot(ctx, true)
}

func (r *platformRoute) acquireRequest(ctx context.Context) (func(), error) {
	return r.acquireSlot(ctx, false)
}

// acquireSlot enforces the platform's own concurrency cap and rpm. It fails
// fast with a 429-style error instead of queueing: a caller with another
// platform available should move on immediately.
func (r *platformRoute) acquireSlot(ctx context.Context, stream bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sem := r.reqSem
	active := &r.activeRequests
	kind := "请求"
	if stream {
		sem = r.streamSem
		active = &r.activeStreams
		kind = "流式请求"
	}
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			return nil, &platformLimitError{
				beforeUpstream: true,
				Code:           "platform_busy",
				Message: r.cfg.Name + " 的并发名额已满（" + kind + "上限 " +
					itoa(cap(sem)) + "），请稍后重试",
				RetryAfter: time.Second,
			}
		}
	}
	releaseSem := func() {
		if sem != nil {
			<-sem
		}
	}
	if r.limiter != nil {
		if ok, wait := r.limiter.allow(time.Now()); !ok {
			releaseSem()
			return nil, &platformLimitError{
				beforeUpstream: true,
				Code:           "platform_rate_limited",
				Message:        r.cfg.Name + " 达到每分钟请求上限（rpm=" + itoa(r.cfg.RPM) + "），请稍后重试",
				RetryAfter:     wait,
			}
		}
	}
	active.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			active.Add(-1)
			releaseSem()
		})
	}, nil
}

// recordSuccess clears the route's transient failure state.
func (r *platformRoute) recordSuccess() {
	r.healthMu.Lock()
	r.failStreak = 0
	r.coolUntil = time.Time{}
	r.lastError = ""
	r.lastErrorAt = time.Time{}
	r.healthMu.Unlock()
}

// recordFailure updates the route's health. Transient failures (the same set
// the account pool retries: 401/403/429/5xx/transport) put the whole route in a
// cooldown so the auto router prefers a healthy platform.
func (r *platformRoute) recordFailure(err error) {
	if err == nil {
		return
	}
	var unimplemented *web.UnimplementedError
	if errors.As(err, &unimplemented) {
		return
	}
	var limit *platformLimitError
	if errors.As(err, &limit) {
		// Local limiters are not an upstream fault; do not degrade health.
		return
	}
	now := time.Now()
	r.healthMu.Lock()
	r.failStreak++
	msg := err.Error()
	if len(msg) > 240 {
		msg = msg[:240]
	}
	r.lastError = msg
	r.lastErrorAt = now
	if retryable(err) {
		r.coolUntil = now.Add(cooldownFor(err))
	}
	r.healthMu.Unlock()
}

// cooling reports whether the route is currently in its failure cooldown.
func (r *platformRoute) cooling(now time.Time) bool {
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	return now.Before(r.coolUntil)
}

// cooldownRemaining is how much longer the route stays cooled down; zero when
// it is not cooling.
func (r *platformRoute) cooldownRemaining(now time.Time) time.Duration {
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	if !now.Before(r.coolUntil) {
		return 0
	}
	return r.coolUntil.Sub(now)
}

// healthyNow reports whether the route should be preferred by auto routing.
func (r *platformRoute) healthyNow(now time.Time) bool {
	return !r.cooling(now) && r.pool.Ready()
}

// routeHealth is the console's view of a platform's runtime health.
type routeHealth struct {
	Status              string          `json:"status"` // ok | degraded | cooling
	FailStreak          int             `json:"fail_streak"`
	CooldownUntil       string          `json:"cooldown_until,omitempty"`
	CooldownRemainingMS int64           `json:"cooldown_remaining_ms"`
	LastError           string          `json:"last_error,omitempty"`
	LastErrorAt         string          `json:"last_error_at,omitempty"`
	ActiveStreams       int             `json:"active_streams"`
	ActiveRequests      int             `json:"active_requests"`
	Accounts            []accountHealth `json:"accounts"`
}

type accountHealth struct {
	Label               string `json:"label"`
	Cooling             bool   `json:"cooling"`
	CooldownRemainingMS int64  `json:"cooldown_remaining_ms"`
}

func (r *platformRoute) healthSnapshot() routeHealth {
	now := time.Now()
	hs := routeHealth{
		Status:         "ok",
		ActiveStreams:  int(r.activeStreams.Load()),
		ActiveRequests: int(r.activeRequests.Load()),
	}
	r.healthMu.Lock()
	hs.FailStreak = r.failStreak
	hs.LastError = r.lastError
	if !r.lastErrorAt.IsZero() {
		hs.LastErrorAt = formatTokenTime(r.lastErrorAt)
	}
	until := r.coolUntil
	r.healthMu.Unlock()
	if now.Before(until) {
		hs.Status = "cooling"
		hs.CooldownUntil = formatTokenTime(until)
		hs.CooldownRemainingMS = until.Sub(now).Milliseconds()
	}
	for _, a := range r.pool.States() {
		ah := accountHealth{
			Label:               a.Label,
			Cooling:             a.Cooling,
			CooldownRemainingMS: a.CooldownRemaining.Milliseconds(),
		}
		hs.Accounts = append(hs.Accounts, ah)
		if a.Cooling && hs.CooldownRemainingMS < a.CooldownRemaining.Milliseconds() {
			hs.CooldownRemainingMS = a.CooldownRemaining.Milliseconds()
			if hs.Status == "ok" {
				hs.Status = "degraded"
			}
		}
	}
	if hs.Status == "ok" && hs.FailStreak > 0 {
		hs.Status = "degraded"
	}
	return hs
}

// cooldownFor maps an upstream error to an account cooldown. A provider that
// sent Retry-After is trusted (ParseRetryAfter already caps it at 30 minutes);
// otherwise 429 gets 30s and anything else transient 10s.
func cooldownFor(err error) time.Duration {
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) {
		if ue.RetryAfter > 0 {
			if ue.RetryAfter < time.Second {
				return time.Second
			}
			if ue.RetryAfter > 10*time.Minute {
				return 10 * time.Minute
			}
			return ue.RetryAfter
		}
		if ue.Status == 429 {
			return 30 * time.Second
		}
		if ue.Status >= 500 && ue.Status <= 599 {
			return 15 * time.Second
		}
	}
	return 10 * time.Second
}
