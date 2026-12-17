package upstream

import (
	"sync"
	"sync/atomic"
	"time"

	"whalegate/internal/config"
)

// Pool hands out accounts for one platform.
//
// It is the only place that knows about multiple credentials for the same
// platform. Both strategies are non-blocking; a caller that exhausts every
// account gets the error list back so it can decide how to answer the client.
type Pool struct {
	platform string
	strategy string
	accounts []config.Account
	rr       atomic.Uint64

	mu       sync.Mutex
	cooldown map[string]time.Time // label -> not-before
}

// NewPool builds a pool from a platform's accounts.
func NewPool(p config.Platform) *Pool {
	return &Pool{
		platform: p.Name,
		strategy: p.Strategy,
		accounts: p.Accounts,
		cooldown: map[string]time.Time{},
	}
}

// Acquire returns the ordered list of accounts to try. For "failover" the first
// healthy account comes first and the rest are fallbacks; for "round_robin" the
// rotation is honoured but failures still fall through the list.
func (p *Pool) Acquire() []config.Account {
	if len(p.accounts) == 0 {
		return nil
	}
	healthy := make([]config.Account, 0, len(p.accounts))
	p.mu.Lock()
	now := time.Now()
	for _, a := range p.accounts {
		if until, ok := p.cooldown[a.Label]; ok {
			if now.Before(until) {
				continue
			}
			// The window has passed: drop the entry so Ready() and the route
			// statistics stop reporting an account that is fine again.
			delete(p.cooldown, a.Label)
		}
		healthy = append(healthy, a)
	}
	p.mu.Unlock()
	if len(healthy) == 0 {
		// Everyone is cooling down; try them anyway rather than failing closed.
		healthy = append(healthy, p.accounts...)
	}
	switch p.strategy {
	case "failover":
		// Priority order, not rotation: the weight field is documented as
		// meaningless here, and the first healthy account should win.
		return healthy
	default: // round_robin
		return rotateWeighted(&p.rr, healthy)
	}
}

// rotateWeighted returns healthy starting at an account chosen in proportion to
// its weight, then wraps around. Every account appears exactly once, because the
// returned list is also the failover order: a duplicate would retry the same
// credential after a failure.
//
// Weight 2 vs 1 therefore means "starts the rotation twice as often", not "gets
// twice as many entries". Actual request distribution follows the start choice,
// since the first account is the one that normally serves the turn.
func rotateWeighted(rr *atomic.Uint64, accounts []config.Account) []config.Account {
	if len(accounts) <= 1 {
		return accounts
	}
	total := 0
	for _, a := range accounts {
		total += clampWeight(a.Weight)
	}
	n := int(rr.Add(1)-1) % total
	start := 0
	for i, a := range accounts {
		w := clampWeight(a.Weight)
		if n < w {
			start = i
			break
		}
		n -= w
	}
	out := make([]config.Account, 0, len(accounts))
	for k := 0; k < len(accounts); k++ {
		out = append(out, accounts[(start+k)%len(accounts)])
	}
	return out
}

// clampWeight mirrors config's validation: it guards against a zero (unset)
// weight and bounds the expansion so a huge value cannot overflow the cycle.
func clampWeight(w int) int {
	if w < 1 {
		return 1
	}
	if w > 100 {
		return 100
	}
	return w
}

// Cool marks an account unhealthy for d (e.g. after a 429 or 5xx).
func (p *Pool) Cool(label string, d time.Duration) {
	p.mu.Lock()
	p.cooldown[label] = time.Now().Add(d)
	p.mu.Unlock()
}

// Warm clears any cooldown for a label (e.g. after a success).
func (p *Pool) Warm(label string) {
	p.mu.Lock()
	delete(p.cooldown, label)
	p.mu.Unlock()
}

// Size returns the account count.
func (p *Pool) Size() int { return len(p.accounts) }

// AccountState is a read-only view of one account's cooldown for the console.
type AccountState struct {
	Label             string
	Cooling           bool
	CooldownRemaining time.Duration
	CooldownUntil     time.Time
}

// States snapshots every account's cooldown, in pool order.
func (p *Pool) States() []AccountState {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	out := make([]AccountState, 0, len(p.accounts))
	for _, a := range p.accounts {
		st := AccountState{Label: a.Label}
		if until, ok := p.cooldown[a.Label]; ok && now.Before(until) {
			st.Cooling = true
			st.CooldownUntil = until
			st.CooldownRemaining = until.Sub(now)
		}
		out = append(out, st)
	}
	return out
}

// Ready reports whether at least one account is outside its cooldown.
func (p *Pool) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.accounts) == 0 {
		return false
	}
	now := time.Now()
	for _, a := range p.accounts {
		if until, ok := p.cooldown[a.Label]; !ok || !now.Before(until) {
			return true
		}
	}
	return false
}
