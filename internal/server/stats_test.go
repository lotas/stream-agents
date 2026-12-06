package server

import (
	"context"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"stream-agents/internal/store"
)

type statsStore struct{ sessions []store.Session }

func (s statsStore) Agent() string                                                { return "claude" }
func (s statsStore) ListSessions(context.Context) ([]store.Session, error)        { return s.sessions, nil }
func (s statsStore) LoadSession(context.Context, string) ([]store.Message, error) { return nil, nil }
func (s statsStore) FilePath(string) string                                       { return "" }

func TestStatsGrouping(t *testing.T) {
	sessions := []store.Session{
		{Agent: "claude", Project: "/a", Started: time.Date(2025, 12, 31, 23, 0, 0, 0, time.UTC), InputTokens: 10, OutputTokens: 5, CacheReadTokens: 20, CacheCreationTokens: 3, HasTokens: true, HasCost: true, Cost: 1.25},
		{Agent: "codex", Project: "/a", Started: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Agent: "claude", Project: "/b", Modified: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
	}
	for _, tc := range []struct {
		group string
		rows  int
		first string
	}{{"year", 2, "2026"}, {"month", 2, "2026-01"}, {"day", 3, "2026-01-02"}} {
		total, rows, agents := aggregateStats(sessions, tc.group)
		if len(rows) != tc.rows || rows[0].Label != tc.first {
			t.Fatalf("%s: %+v", tc.group, rows)
		}
		if total.Sessions != 3 || total.Agents != 2 || total.Projects != 2 || total.Tokens != 38 || total.WithTokens != 1 || len(agents) != 2 {
			t.Fatalf("bad totals: %+v", total)
		}
		if total.Cost != 1.25 || total.WithCost != 1 {
			t.Fatalf("bad cost totals: %+v", total)
		}
	}
}

func TestStatsPage(t *testing.T) {
	usage := store.ModelUsage{Provider: "anthropic", Model: "claude-opus-test", Tokens: true}
	usage.InputTokens = 7
	mux := NewMux(store.NewIndex(statsStore{[]store.Session{{Agent: "claude", ID: "s1", Project: "/test", Started: time.Date(2026, 1, 31, 23, 59, 0, 0, time.UTC), InputTokens: 7, HasTokens: true, Usage: []store.ModelUsage{usage}}}}), Options{})
	for _, tc := range []struct {
		query    string
		status   int
		contains string
	}{
		{"", 200, "2026-01"},
		{"?group=day&from=2026-01-31&to=2026-01-31", 200, "2026-01-31"},
		{"?agent=codex", 200, "No sessions match"},
		{"?project=missing", 200, "No sessions match"},
		{"?from=2026-02-01", 200, "No sessions match"},
		{"?group=model", 200, "anthropic/claude-opus-test"},
		{"?group=model", 200, "By model"},
		{"?group=model", 200, `value="model" selected`},
		{"?group=day-model", 200, "2026-01-31 · anthropic/claude-opus-test"},
		{"?group=day-model", 200, "By day and model"},
		{"?group=day-model", 200, `value="day-model" selected`},
		{"?group=month-model", 200, "2026-01 · anthropic/claude-opus-test"},
		{"", 200, "filters filters-labeled"},
		{"", 200, `data-auto-submit`},
		{"", 200, `<noscript><button class="chip" type="submit">Apply</button></noscript>`},
		{"?from=2026-01-01&to=2026-01-31", 200, `name="to" value="2026-01-31" min="2026-01-01"`},
		{"?group=model&agent=codex", 200, "No sessions match"},
		{"?group=bad", 400, "invalid grouping"},
		{"?from=bad", 400, "invalid date"},
		{"?from=2026-02-01&to=2026-01-01", 400, "start date"},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, localRequest("GET", "/stats"+tc.query))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.contains) {
			t.Fatalf("%s: %d %s", tc.query, w.Code, w.Body.String())
		}
	}
}

func TestActiveStatsOverlapAndDateClipping(t *testing.T) {
	midnight := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	sessions := []store.Session{
		{Agent: "claude", Started: midnight.Add(-24 * time.Hour), Activity: []store.Interval{{Start: midnight.Add(-10 * time.Minute), End: midnight.Add(10 * time.Minute)}}},
		{Agent: "codex", Started: midnight, Activity: []store.Interval{{Start: midnight, End: midnight.Add(20 * time.Minute)}}},
	}
	total, rows, agents := aggregateStats(sessions, "day")
	if total.ActiveDuration != 30*time.Minute || len(rows) != 2 || rows[0].ActiveDuration != 20*time.Minute || rows[1].ActiveDuration != 10*time.Minute {
		t.Fatalf("incorrect union/split: %+v %+v", total, rows)
	}
	if agents[0].ActiveDuration != 20*time.Minute || agents[1].ActiveDuration != 20*time.Minute {
		t.Fatal("agent rows should retain their overlapping time")
	}
	total, rows, _ = aggregateStats(sessions, "month", midnight, midnight.Add(24*time.Hour))
	if total.Sessions != 1 || total.ActiveDuration != 20*time.Minute || len(rows) != 1 || rows[0].Label != "2026-02" {
		t.Fatalf("incorrect clipped stats: %+v %+v", total, rows)
	}
	// An older resumed chat alone must still appear within the selected range.
	total, rows, _ = aggregateStats(sessions[:1], "day", midnight, midnight.Add(24*time.Hour))
	if total.Sessions != 0 || total.ActiveDuration != 10*time.Minute || len(rows) != 1 {
		t.Fatalf("resumed activity lost: %+v", total)
	}
}

func TestActiveTimePages(t *testing.T) {
	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	idx := store.NewIndex(statsStore{[]store.Session{{Agent: "claude", Started: start, ActivityTimes: []time.Time{start, start.Add(10 * time.Minute)}}}})
	for _, path := range []string{"/?date=all", "/stats"} {
		w := httptest.NewRecorder()
		NewMux(idx, Options{}).ServeHTTP(w, localRequest("GET", path))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Active time (est.)") || !strings.Contains(w.Body.String(), "10m 0s") {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	idx.IdleCutoff = 5 * time.Minute
	sessions, err := idx.ListAll(context.Background(), "", "")
	if err != nil || sessions[0].ActiveDuration != 0 {
		t.Fatal("configured cutoff not applied", err)
	}
}

func TestStatsByModel(t *testing.T) {
	day := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	usage := func(provider, model string, in, out int, cost, billed float64) store.ModelUsage {
		u := store.ModelUsage{Provider: provider, Model: model, Tokens: true, HasCost: true, Cost: cost, Billed: billed}
		u.InputTokens, u.OutputTokens = in, out
		return u
	}
	sessions := []store.Session{
		// single model
		{Agent: "claude", ID: "a", Project: "/p", Started: day, InputTokens: 100, OutputTokens: 10, HasTokens: true, HasCost: true, Cost: 2, Billed: 2,
			Usage: []store.ModelUsage{usage("anthropic", "opus", 100, 10, 2, 2)}},
		// two providers, billed differs from cost
		{Agent: "codex", ID: "b", Project: "/q", Started: day, InputTokens: 300, OutputTokens: 30, HasTokens: true, HasCost: true, Cost: 4, Billed: 7,
			Usage: []store.ModelUsage{usage("openai", "gpt-5", 200, 20, 3, 6), usage("openrouter", "gpt-5", 100, 10, 1, 1)}},
		// session totals exceed its entries: residual goes to (unattributed)
		{Agent: "claude", ID: "c", Project: "/p", Started: day, InputTokens: 60, OutputTokens: 6, HasTokens: true, HasCost: true, Cost: 1.5, Billed: 3,
			Usage: []store.ModelUsage{usage("anthropic", "opus", 50, 5, 1, 2)}},
		// outside the date bounds
		{Agent: "claude", ID: "d", Started: day.AddDate(0, -1, 0), InputTokens: 999, HasTokens: true, HasCost: true, Cost: 99, Billed: 99,
			Usage: []store.ModelUsage{usage("anthropic", "haiku", 999, 0, 99, 99)}},
	}
	from, to := day.Truncate(24*time.Hour), day.Truncate(24*time.Hour).AddDate(0, 0, 1)
	total, rows, _ := aggregateStats(sessions, "model", from, to)
	got := map[string]*statsRow{}
	for _, r := range rows {
		if !r.PerModel {
			t.Fatalf("row %s not marked PerModel", r.Label)
		}
		got[r.Label] = r
	}
	if len(rows) != 4 || got["anthropic/opus"] == nil || got["openai/gpt-5"] == nil || got["openrouter/gpt-5"] == nil || got[unattributedLabel] == nil {
		t.Fatalf("rows: %+v", rows)
	}
	if got["anthropic/haiku"] != nil {
		t.Fatal("out-of-range session counted")
	}
	if opus := got["anthropic/opus"]; opus.Sessions != 2 || opus.Cost != 3 || opus.Billed != 4 || opus.Tokens != 165 || opus.WithCost != 2 {
		t.Fatalf("opus: %+v", opus)
	}
	if got["openai/gpt-5"].Sessions != 1 || got["openrouter/gpt-5"].Sessions != 1 || got["openai/gpt-5"].Billed != 6 {
		t.Fatalf("multi-model session: %+v %+v", got["openai/gpt-5"], got["openrouter/gpt-5"])
	}
	if u := got[unattributedLabel]; u.Sessions != 1 || math.Abs(u.Cost-0.5) > 1e-9 || math.Abs(u.Billed-1) > 1e-9 || u.Tokens != 11 {
		t.Fatalf("unattributed: %+v", u)
	}
	var cost, billed float64
	var tokens, input, output int
	for i, r := range rows {
		cost, billed, tokens, input, output = cost+r.Cost, billed+r.Billed, tokens+r.Tokens, input+r.Input, output+r.Output
		if i > 0 && rows[i-1].Cost < r.Cost {
			t.Fatalf("not sorted by cost: %+v", rows)
		}
	}
	if math.Abs(cost-total.Cost) > 1e-9 || math.Abs(billed-total.Billed) > 1e-9 || tokens != total.Tokens || input != total.Input || output != total.Output {
		t.Fatalf("model rows don't sum to total: cost %v/%v billed %v/%v tokens %d/%d", cost, total.Cost, billed, total.Billed, tokens, total.Tokens)
	}
	if total.Sessions != 3 {
		t.Fatalf("total: %+v", total)
	}
}

func TestStatsFoldsWorktrees(t *testing.T) {
	day := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	sessions := []store.Session{
		{Agent: "claude", ID: "a", Project: "/r", Started: day},
		{Agent: "claude", ID: "b", Project: "/r/.devtainer/board/worktrees/T-1", Started: day},
		{Agent: "codex", ID: "c", Project: "/r/.claude/worktrees/x/sub", Started: day},
	}
	mux := NewMux(store.NewIndex(statsStore{sessions}), Options{})
	get := func(q string) string {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, localRequest("GET", "/stats"+q))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", q, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	body := get("")
	if strings.Count(body, `<option value="/r"`) != 1 || strings.Contains(body, `<option value="/r/.devtainer`) || strings.Contains(body, `<option value="/r/.claude`) {
		t.Errorf("dropdown should list /r once and no worktrees:\n%s", body)
	}
	idx := store.NewIndex(statsStore{sessions})
	all, _ := idx.ListAll(context.Background(), "", "")
	total, _, _ := aggregateStats(all, "month")
	if total.Projects != 1 || total.Sessions != 3 {
		t.Errorf("total: %d projects, %d sessions; want 1, 3", total.Projects, total.Sessions)
	}
	repoBody, wtBody := get("?project=/r"), get("?project=/r/.devtainer/board/worktrees/T-1")
	if strings.Contains(repoBody, "No sessions match") || strings.Contains(wtBody, "No sessions match") {
		t.Errorf("project filters dropped sessions")
	}
}

func TestStatsByDayAndModel(t *testing.T) {
	d1 := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	usage := func(model string, in int, cost float64) store.ModelUsage {
		u := store.ModelUsage{Provider: "p", Model: model, Tokens: true, HasCost: true, Cost: cost, Billed: cost}
		u.InputTokens = in
		return u
	}
	sess := func(id string, at time.Time, in int, cost float64, us ...store.ModelUsage) store.Session {
		return store.Session{Agent: "claude", ID: id, Started: at, InputTokens: in, HasTokens: true, HasCost: true, Cost: cost, Billed: cost, MessageCount: 5, Usage: us}
	}
	sessions := []store.Session{
		sess("a", d1, 100, 2, usage("x", 100, 2)),
		sess("b", d1, 150, 4, usage("x", 50, 1), usage("y", 80, 2)), // remainder -> unattributed
		sess("c", d2, 10, 1, usage("y", 10, 1)),
	}
	total, rows, _ := aggregateStats(sessions, "day-model")
	var labels []string
	var cost float64
	var tokens int
	perDate := map[string]int{}
	for _, r := range rows {
		if !r.PerModel {
			t.Fatalf("row %s not PerModel", r.Label)
		}
		labels = append(labels, r.Label)
		cost += r.Cost
		tokens += r.Tokens
		perDate[r.period] += r.Tokens
	}
	want := "2026-03-11 · p/y,2026-03-10 · p/x,2026-03-10 · p/y,2026-03-10 · (unattributed)"
	if got := strings.Join(labels, ","); got != want {
		t.Fatalf("labels %s, want %s", got, want)
	}
	if math.Abs(cost-total.Cost) > 1e-9 || tokens != total.Tokens || perDate["2026-03-10"] != 250 || perDate["2026-03-11"] != 10 {
		t.Fatalf("sums: cost %v/%v tokens %d/%d %v", cost, total.Cost, tokens, total.Tokens, perDate)
	}
	_, rows, _ = aggregateStats(sessions, "month-model")
	if len(rows) != 3 || rows[0].Label != "2026-03 · p/x" && rows[0].Label != "2026-03 · p/y" {
		t.Fatalf("month-model rows: %+v", rows)
	}
	if !strings.Contains(string(llmsTxt), "day-model") || !strings.Contains(string(llmsTxt), "month-model") {
		t.Fatal("llms.txt does not mention day-model/month-model")
	}
}
