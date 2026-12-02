package store_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"stream-agents/internal/store"
)

func TestParseCostMultipliers(t *testing.T) {
	got, err := store.ParseCostMultipliers("")
	if err != nil || got["codex"] != 1.75 || len(got) != 1 {
		t.Fatalf("defaults = %v, %v", got, err)
	}
	got, err = store.ParseCostMultipliers(" claude=1.2, codex=1 ")
	if err != nil || got["claude"] != 1.2 || got["codex"] != 1 {
		t.Fatalf("overrides = %v, %v", got, err)
	}
	if store.DefaultCostMultipliers["codex"] != 1.75 {
		t.Fatal("overrides modified the defaults")
	}
	for _, bad := range []string{"codex", "codex=x", "=2", "codex=-1", "codex=NaN", "codex=Inf", "codex=-inf", "codex=1e999"} {
		if _, err := store.ParseCostMultipliers(bad); err == nil {
			t.Errorf("ParseCostMultipliers(%q) succeeded", bad)
		}
	}
}

func TestFormatCostMultipliers(t *testing.T) {
	if got := store.FormatCostMultipliers(map[string]float64{"codex": 1.75, "claude": 1, "opencode": 2}); got != "codex ×1.75, opencode ×2" {
		t.Errorf("got %q", got)
	}
	if got := store.FormatCostMultipliers(map[string]float64{"codex": 1}); got != "none" {
		t.Errorf("got %q", got)
	}
}

func TestIndexListAllBilled(t *testing.T) {
	root := t.TempDir()
	dayDir := filepath.Join(root, "2026", "09", "01")
	os.MkdirAll(dayDir, 0o755)
	rollout := `{"timestamp":"2026-09-01T10:00:00Z","type":"turn_context","payload":{"model":"gpt-5.5"}}
{"timestamp":"2026-09-01T10:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000000,"cached_input_tokens":0,"output_tokens":0}}}}
`
	os.WriteFile(filepath.Join(dayDir, "rollout-2026-09-01T10-00-00-0000.jsonl"), []byte(rollout), 0o644)
	idx := store.NewIndex(store.NewCodexStore(root))
	// Listing twice checks billing never compounds into the cached sessions.
	for _, pass := range []string{"first", "second"} {
		sessions, err := idx.ListAll(context.Background(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(sessions) != 1 || sessions[0].Cost != 5 || sessions[0].Billed != 8.75 {
			t.Fatalf("%s pass: sessions = %+v, want cost 5 billed 8.75", pass, sessions)
		}
		if u := sessions[0].Usage; len(u) != 1 || u[0].Billed != 8.75 {
			t.Fatalf("%s pass: usage = %+v", pass, u)
		}
	}
	idx.CostMultipliers = map[string]float64{"codex": 1}
	if sessions, _ := idx.ListAll(context.Background(), "", ""); sessions[0].Billed != 5 {
		t.Errorf("override: billed %v, want 5", sessions[0].Billed)
	}
}

func TestUsageMultiplier(t *testing.T) {
	idx := store.NewIndex()
	idx.CostMultipliers = map[string]float64{"codex": 1.75, "claude": 1.2, "opencode": 2}
	for _, tc := range []struct {
		agent, provider string
		want            float64
	}{
		{"codex", "openai", 1.75},
		{"codex", "", 1.75},
		{"codex", "openrouter", 1},
		{"claude", "anthropic", 1.2},
		{"claude", "bedrock", 1},
		{"opencode", "anthropic", 2},
		{"opencode", "openrouter", 2},
		{"unknown", "openai", 1},
	} {
		if got := idx.UsageMultiplier(tc.agent, tc.provider); got != tc.want {
			t.Errorf("UsageMultiplier(%q, %q) = %v, want %v", tc.agent, tc.provider, got, tc.want)
		}
	}
	if got := store.NewIndex().UsageMultiplier("claude", "anthropic"); got != 1 {
		t.Errorf("default claude multiplier = %v", got)
	}
}

// A Codex session that switched from OpenAI to OpenRouter (or a parent with
// an OpenRouter subagent) bills ×1.75 only for its OpenAI usage.
func TestIndexBillsOpenRouterAtCost(t *testing.T) {
	root := t.TempDir()
	writeOpenRouterRollout(t, root, "")
	openai := `{"timestamp":"2026-09-01T10:00:00Z","type":"turn_context","payload":{"model":"gpt-5.5"}}
{"timestamp":"2026-09-01T10:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000000,"cached_input_tokens":0,"output_tokens":0}}}}
`
	os.WriteFile(filepath.Join(root, "rollout-2026-09-01T10-00-00-openai.jsonl"), []byte(openai), 0o644)
	cs := store.NewCodexStore(root)
	cs.OpenRouter = loadedCatalogue(t)
	idx := store.NewIndex(cs)
	sessions, err := idx.ListAll(context.Background(), "", "")
	if err != nil || len(sessions) != 2 {
		t.Fatalf("sessions = %+v, err = %v", sessions, err)
	}
	for _, s := range sessions {
		switch s.Usage[0].Provider {
		case "openrouter":
			if !near(s.Cost, openrouterFixtureCost) || s.Billed != s.Cost || s.Usage[0].Billed != s.Usage[0].Cost {
				t.Errorf("openrouter billed = %v / %v, cost %v", s.Billed, s.Usage[0].Billed, s.Cost)
			}
		case "openai":
			if s.Cost != 5 || s.Billed != 8.75 || s.Usage[0].Billed != 8.75 {
				t.Errorf("openai billed = %v, cost %v", s.Billed, s.Cost)
			}
		default:
			t.Errorf("provider %q", s.Usage[0].Provider)
		}
	}
}

// Cost that no usage row carries keeps the agent's multiplier.
func TestIndexBillsUnattributedCost(t *testing.T) {
	idx := store.NewIndex(fixedStore{agent: "codex", sessions: []store.Session{{
		Agent: "codex", ID: "x", HasCost: true, Cost: 3,
		Usage: []store.ModelUsage{{Provider: "openrouter", Model: "m", HasCost: true, Cost: 1}},
	}}})
	sessions, _ := idx.ListAll(context.Background(), "", "")
	if got := sessions[0].Billed; !near(got, 1+2*1.75) {
		t.Fatalf("billed = %v, want %v", got, 1+2*1.75)
	}
}

type fixedStore struct {
	agent    string
	sessions []store.Session
}

func (f fixedStore) Agent() string { return f.agent }
func (f fixedStore) ListSessions(context.Context) ([]store.Session, error) {
	return f.sessions, nil
}
func (f fixedStore) LoadSession(context.Context, string) ([]store.Message, error) { return nil, nil }
func (f fixedStore) FilePath(string) string                                       { return "" }
