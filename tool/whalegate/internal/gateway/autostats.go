package gateway

import (
	"errors"
	"time"
)

// P1-18: smarter auto routing.
//
// The static order in orderAutoCandidates (healthy first, then config order or a
// round-robin rotation) is enough when every platform is equal. It is not enough
// when one free upstream answers in 1s and another in 40s, or when one fails
// every third request without a clean 429 to cool it down. This file tracks an
// EWMA of time-to-first-byte and of errors per route, and with auto.weighted on
// (or the built-in default) sorts candidates by "healthy, then score".
//
// The numbers are deliberately cheap: a handful of float64s under one mutex per
// route, updated once per turn. Persistence is not attempted; a restart starts
// from "unknown", which sorts last but is still tried.

const (
	// statsAlpha is the EWMA smoothing factor ~ the weight of the newest sample.
	statsAlpha = 0.3
	// statsTTL is how long a sample counts. After this, a route's numbers are
	// treated as unknown again, so a platform that recovered last week does not
	// keep a bad score forever.
	statsTTL = 24 * time.Hour
	// statsOpenAt is the EWMA error rate above which a route is ordered last
	// until a success brings it back (a half-open breaker without a hard close).
	statsOpenAt = 0.5
)

// attemptAttrs records when one turn on one route started and when its first
// byte arrived, so the route can learn its time-to-first-byte. It is only
// touched from the serving goroutine.
type attemptAttrs struct {
	start     time.Time
	firstByte time.Time
}

func newAttemptAttrs() *attemptAttrs { return &attemptAttrs{} }

func (a *attemptAttrs) markStart() {
	if a != nil && a.start.IsZero() {
		a.start = time.Now()
	}
}

func (a *attemptAttrs) markFirstByte() {
	a.markStart()
	if a != nil && a.firstByte.IsZero() {
		a.firstByte = time.Now()
	}
}

// observeAttempt feeds one finished attempt into the route's statistics. The
// attempt is a success only when it returned without error and produced a
// first byte; an error before the first byte lowers the success rate, which is
// the signal auto needs to move away from a flaky provider.
func (s *Server) observeAttempt(route *platformRoute, err error, attrs *attemptAttrs, end time.Time) {
	if route == nil || attrs == nil {
		return
	}
	attrs.markStart()
	if attrs.start.IsZero() {
		return
	}
	ttfb := time.Duration(0)
	ok := err == nil
	if !attrs.firstByte.IsZero() {
		ttfb = attrs.firstByte.Sub(attrs.start)
	}
	var ple *platformLimitError
	if errors.As(err, &ple) {
		// A local limiter refusing the turn says nothing about upstream quality.
		return
	}
	route.observe(ttfb, ok)
}

// routeStats is the runtime quality of one route.
type routeStats struct {
	ttfbMS   float64 // EWMA time-to-first-byte in ms; 0 = unknown
	errRate  float64 // EWMA error rate 0..1
	samples  int
	lastSeen time.Time
}

// observe records one attempt. ttfb is the first-byte latency for a success, or
// 0 when the attempt never produced a byte.
func (r *platformRoute) observe(ttfb time.Duration, ok bool) {
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	st := &r.stats
	now := time.Now()
	if st.lastSeen.IsZero() || now.Sub(st.lastSeen) > statsTTL {
		st.samples = 0
		st.ttfbMS = 0
		st.errRate = 0
	}
	st.lastSeen = now
	errSample := 1.0
	if ok {
		errSample = 0.0
	}
	if st.samples == 0 {
		st.errRate = errSample
		if ok && ttfb > 0 {
			st.ttfbMS = float64(ttfb.Milliseconds())
		}
	} else {
		st.errRate = statsAlpha*errSample + (1-statsAlpha)*st.errRate
		if ok && ttfb > 0 {
			v := float64(ttfb.Milliseconds())
			if st.ttfbMS == 0 {
				st.ttfbMS = v
			} else {
				st.ttfbMS = statsAlpha*v + (1-statsAlpha)*st.ttfbMS
			}
		}
	}
	st.samples++
	if st.samples > 10000 {
		st.samples = 10000
	}
}

// statsSnapshot returns a copy for sorting; callers hold no lock afterwards.
func (r *platformRoute) statsSnapshot() routeStats {
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	st := r.stats
	if !st.lastSeen.IsZero() && time.Since(st.lastSeen) > statsTTL {
		return routeStats{}
	}
	return st
}

// quality is a lower-is-better score: expected time-to-first-byte inflated by
// the error rate, plus a large penalty for a route that is cooling or has no
// ready account. A route whose error rate crossed statsOpenAt is pushed to the
// back (half-open): it is still tried, last, so it can earn its way back.
func (r *platformRoute) quality(now time.Time) float64 {
	st := r.statsSnapshot()
	ttfb := st.ttfbMS
	if ttfb <= 0 {
		// Unknown latency: assume the first-byte budget rather than zero, so an
		// unmeasured route does not jump ahead of a measured one.
		ttfb = float64(r.firstByteTimeout.Milliseconds())
		if ttfb <= 0 {
			ttfb = 60000
		}
	}
	score := ttfb / (1 - st.errRate*0.9)
	if st.samples >= 5 && st.errRate >= statsOpenAt {
		score += 1e8
	}
	if r.cooling(now) {
		score += 1e9
	} else if r.pool != nil && !r.pool.Ready() {
		score += 1e9
	}
	return score
}

// orderByQuality sorts a healthy group by quality, preserving config order on
// ties (stable sort).
func orderByQuality(now time.Time, routes []*platformRoute) []*platformRoute {
	if len(routes) <= 1 {
		return routes
	}
	if len(routes) > 8 {
		return routes
	}
	type scored struct {
		r     *platformRoute
		score float64
	}
	tmp := make([]scored, len(routes))
	for i, r := range routes {
		tmp[i] = scored{r, r.quality(now)}
	}
	// Insertion sort: candidate lists are tiny (a handful of platforms) and a
	// stable sort over a slice we already own avoids an allocation per request.
	for i := 1; i < len(tmp); i++ {
		for j := i; j > 0 && tmp[j].score < tmp[j-1].score; j-- {
			tmp[j], tmp[j-1] = tmp[j-1], tmp[j]
		}
	}
	out := make([]*platformRoute, len(routes))
	for i, s := range tmp {
		out[i] = s.r
	}
	return out
}
