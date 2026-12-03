package store

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// Index aggregates multiple stores and provides filtered session listing.
type Index struct {
	stores     []Store
	IdleCutoff time.Duration
	// CostMultipliers scales each agent's API-price estimate into its billed
	// cost; agents not listed bill at API prices.
	CostMultipliers map[string]float64

	hooks *hookStates // nil without a hook state dir

	mu sync.Mutex
	// derived caches each session with its activity and billing filled in,
	// keyed by agent and ID, so unchanged sessions skip the recomputation.
	derived map[string]derivedSession

	roots repoRoots // RepoRoot per working directory; own lock
}

// derivedSession is a prepared session and the inputs it was derived from.
type derivedSession struct {
	modified   time.Time
	times      int
	messages   int
	cost       float64
	tokens     int
	cutoff     time.Duration
	multiplier float64
	sess       Session
}

func NewIndex(stores ...Store) *Index {
	return &Index{stores: stores, IdleCutoff: 15 * time.Minute, CostMultipliers: DefaultCostMultipliers}
}

// SetHookStateDir makes ActiveSessions read the pending permission prompts
// that `stream-agents hook` records under dir; "" turns that off.
func (idx *Index) SetHookStateDir(dir string) { idx.hooks = newHookStates(dir) }

// CostMultiplier returns the billed-to-API cost ratio for agent.
func (idx *Index) CostMultiplier(agent string) float64 {
	if m, ok := idx.CostMultipliers[agent]; ok {
		return m
	}
	return 1
}

// UsageMultiplier returns the billed-to-API cost ratio for usage that agent
// ran on provider. An agent's multiplier models its subscription plan, so it
// applies only to the plan's own provider (PlanProviders); usage on another
// provider, such as Codex through OpenRouter, bills at cost. Agents without a
// plan provider apply their multiplier to everything.
func (idx *Index) UsageMultiplier(agent, provider string) float64 {
	if plan, ok := PlanProviders[agent]; ok && provider != "" && provider != plan {
		return 1
	}
	return idx.CostMultiplier(agent)
}

// ListAll refreshes all stores and returns a combined, sorted session list.
// Pass empty string to skip a filter. The returned slice is the caller's own,
// but its sessions' slices are shared and must not be modified.
func (idx *Index) ListAll(ctx context.Context, agentFilter, projectFilter string) ([]Session, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	// A full listing sees every live session, so it rebuilds the cache and
	// drops entries for deleted ones.
	derived := idx.derived
	if agentFilter == "" || derived == nil {
		derived = make(map[string]derivedSession, len(idx.derived))
	}
	var all []Session
	for _, s := range idx.stores {
		if agentFilter != "" && s.Agent() != agentFilter {
			continue
		}
		sessions, err := s.ListSessions(ctx)
		if err != nil {
			return nil, err
		}
		for _, sess := range sessions {
			sess = idx.derive(derived, sess)
			if projectFilter != "" && !sess.InProject(projectFilter) {
				continue
			}
			all = append(all, sess)
		}
	}
	idx.derived = derived
	sort.Slice(all, func(i, j int) bool {
		return all[i].Modified.After(all[j].Modified)
	})
	return all, nil
}

// derive fills in sess's activity and billing, reusing the cached result
// when neither the session nor the settings changed. Callers hold idx.mu.
func (idx *Index) derive(into map[string]derivedSession, sess Session) Session {
	key := sess.Agent + "\x00" + sess.ID
	m := idx.CostMultiplier(sess.Agent)
	if d, ok := idx.derived[key]; ok && d.modified.Equal(sess.Modified) && d.times == len(sess.ActivityTimes) &&
		d.messages == sess.MessageCount && d.cost == sess.Cost && d.tokens == sessionTokens(sess) && d.cutoff == idx.IdleCutoff && d.multiplier == m {
		into[key] = d
		return d.sess
	}
	sess.Root = idx.roots.get(sess.Project)
	d := derivedSession{
		modified: sess.Modified, times: len(sess.ActivityTimes), messages: sess.MessageCount,
		cost: sess.Cost, tokens: sessionTokens(sess), cutoff: idx.IdleCutoff, multiplier: m,
	}
	if len(sess.ActivityTimes) > 0 {
		sess.Activity = ActivityIntervals(sess.ActivityTimes, idx.IdleCutoff)
		sess.ActiveDuration = IntervalDuration(sess.Activity)
	}
	// Copy Usage so billing never writes into the store's cached session.
	// Each usage bills at its provider's multiplier; cost not attributed to
	// any usage bills at the agent's.
	sess.Usage = append([]ModelUsage(nil), sess.Usage...)
	unattributed := sess.Cost
	sess.Billed = 0
	for i := range sess.Usage {
		u := &sess.Usage[i]
		u.Billed = u.Cost * idx.UsageMultiplier(sess.Agent, u.Provider)
		sess.Billed += u.Billed
		unattributed -= u.Cost
	}
	if math.Abs(unattributed) > 1e-12 {
		sess.Billed += unattributed * m
	}
	d.sess = sess
	into[key] = d
	return sess
}

func sessionTokens(s Session) int {
	return s.InputTokens + s.OutputTokens + s.CacheReadTokens + s.CacheCreationTokens
}

// LoadSession delegates to the store matching the given agent.
func (idx *Index) LoadSession(ctx context.Context, agent, id string) ([]Message, error) {
	for _, s := range idx.stores {
		if s.Agent() == agent {
			return s.LoadSession(ctx, id)
		}
	}
	return nil, ErrUnknownAgent
}

// FilePath returns the absolute file path for a session ID, searching all stores.
func (idx *Index) FilePath(agent, id string) string {
	for _, s := range idx.stores {
		if s.Agent() == agent {
			return s.FilePath(id)
		}
	}
	return ""
}

// Projects returns the deduplicated, sorted list of known projects, with git
// worktrees folded into their main repo (RepoRoot).
func (idx *Index) Projects() []string {
	seen := make(map[string]struct{})
	for _, s := range idx.stores {
		sessions, _ := s.ListSessions(context.Background())
		for _, sess := range sessions {
			if sess.Project != "" {
				seen[idx.roots.get(sess.Project)] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ErrUnknownAgent is returned when no store matches the requested agent name.
var ErrUnknownAgent = fmt.Errorf("unknown agent")
