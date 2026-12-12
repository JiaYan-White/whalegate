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
		if until, ok := p.cooldown[a.Label]; ok && now.Before(until) {
			continue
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
		return healthy
	default: // round_robin
		n := int(p.rr.Add(1))
		shift := n % len(healthy)
		return append(healthy[shift:], healthy[:shift]...)
	}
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
