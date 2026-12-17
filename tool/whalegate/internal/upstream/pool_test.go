package upstream

import (
	"testing"
	"time"

	"whalegate/internal/config"
)

func poolOf(strategy string, accounts ...config.Account) *Pool {
	return NewPool(config.Platform{Name: "p", Strategy: strategy, Accounts: accounts})
}

// firstCounts acquires n times and reports how often each account led the list.
func firstCounts(p *Pool, n int) map[string]int {
	out := map[string]int{}
	for i := 0; i < n; i++ {
		accts := p.Acquire()
		if len(accts) > 0 {
			out[accts[0].Label]++
		}
	}
	return out
}

func TestRoundRobinWeightSkewsTheStart(t *testing.T) {
	p := poolOf("round_robin",
		config.Account{Label: "a", Weight: 3},
		config.Account{Label: "b", Weight: 1},
	)
	counts := firstCounts(p, 400)
	if counts["a"] != 300 || counts["b"] != 100 {
		t.Fatalf("weighted starts = %v, want a=300 b=100", counts)
	}
}

func TestAcquireListsEveryAccountOnce(t *testing.T) {
	p := poolOf("round_robin",
		config.Account{Label: "a", Weight: 2},
		config.Account{Label: "b", Weight: 1},
		config.Account{Label: "c", Weight: 1},
	)
	for i := 0; i < 20; i++ {
		accts := p.Acquire()
		seen := map[string]bool{}
		for _, a := range accts {
			if seen[a.Label] {
				t.Fatalf("duplicate account %q in failover list: %+v", a.Label, accts)
			}
			seen[a.Label] = true
		}
		if len(seen) != 3 {
			t.Fatalf("list = %+v, want all 3 accounts", accts)
		}
	}
}

func TestFailoverIgnoresWeightAndKeepsOrder(t *testing.T) {
	p := poolOf("failover",
		config.Account{Label: "primary", Weight: 1},
		config.Account{Label: "backup", Weight: 100},
	)
	for i := 0; i < 5; i++ {
		accts := p.Acquire()
		if len(accts) != 2 || accts[0].Label != "primary" || accts[1].Label != "backup" {
			t.Fatalf("failover order = %+v", accts)
		}
	}
}

func TestAcquireSkipsCoolingAccounts(t *testing.T) {
	p := poolOf("round_robin",
		config.Account{Label: "a", Weight: 1},
		config.Account{Label: "b", Weight: 1},
	)
	p.Cool("a", time.Minute)
	for i := 0; i < 4; i++ {
		if accts := p.Acquire(); len(accts) != 1 || accts[0].Label != "b" {
			t.Fatalf("acquire during cooldown = %+v", accts)
		}
	}
	p.Warm("a")
	if accts := p.Acquire(); len(accts) != 2 {
		t.Fatalf("acquire after warm = %+v", accts)
	}
}

func TestAcquirePrunesExpiredCooldown(t *testing.T) {
	p := poolOf("round_robin", config.Account{Label: "a", Weight: 1})
	p.Cool("a", -time.Second) // already expired
	if accts := p.Acquire(); len(accts) != 1 {
		t.Fatalf("acquire after expiry = %+v", accts)
	}
	p.mu.Lock()
	_, kept := p.cooldown["a"]
	p.mu.Unlock()
	if kept {
		t.Fatal("expired cooldown entry was not pruned")
	}
	if !p.Ready() {
		t.Fatal("pool should be ready once the expired cooldown is pruned")
	}
}
