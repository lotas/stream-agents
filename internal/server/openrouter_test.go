package server

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stream-agents/internal/store"
)

const openrouterID = "01a236a3-0000-7000-8000-000000000001"

// openrouterIndex serves the fixture OpenRouter rollout plus an OpenAI
// subagent spawned by it, priced from the fixture catalogue.
func openrouterIndex(t *testing.T) *store.Index {
	t.Helper()
	root := t.TempDir()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "codex", "openrouter.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "rollout-2026-12-02T12-03-29-"+openrouterID+".jsonl"), data, 0o600)
	sub := `{"timestamp":"2026-12-02T12:05:00Z","type":"session_meta","payload":{"cwd":"/x/devtainer","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + openrouterID + `"}}}}}
{"timestamp":"2026-12-02T12:05:01Z","type":"turn_context","payload":{"model":"gpt-5.5"}}
{"timestamp":"2026-12-02T12:05:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100000,"cached_input_tokens":0,"output_tokens":0}}}}
`
	os.WriteFile(filepath.Join(root, "rollout-2026-12-02T12-05-00-01a236a3-0000-7000-8000-000000000002.jsonl"), []byte(sub), 0o600)
	cat := &store.OpenRouterCatalogue{}
	if err := cat.LoadFile(filepath.Join("..", "..", "testdata", "openrouter", "models.json")); err != nil {
		t.Fatal(err)
	}
	cs := store.NewCodexStore(root)
	cs.OpenRouter = cat
	return store.NewIndex(cs)
}

func TestSessionCostsOpenRouter(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	mux := NewMux(openrouterIndex(t), Options{Now: func() time.Time { return now }, Location: time.UTC, Logf: func(string, ...any) {}})
	w := apiGet(mux, "/api/v1/session-costs?ids=codex/"+openrouterID, "")
	var resp SessionCostsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Sessions) != 1 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	s := resp.Sessions[0]
	// gemini-4-neon at the fixture's prices; gpt-5.5 at $5/M input.
	const routerCost, openaiCost = 0.05775, 0.5
	byProvider := map[string]ModelCost{}
	for _, m := range s.Models {
		byProvider[m.Provider] = m
	}
	or, oa := byProvider["openrouter"], byProvider["openai"]
	if or.Model != "google/gemini-4-neon" || or.Cost != routerCost || or.Billed != or.Cost || or.CostPartial {
		t.Errorf("openrouter row = %+v, want cost %v billed = cost", or, routerCost)
	}
	if oa.Cost != openaiCost || oa.Billed != openaiCost*1.75 || oa.CostPartial {
		t.Errorf("openai row = %+v, want billed ×1.75", oa)
	}
	if s.CostPartial || s.Subagents != 1 || math.Abs(s.Cost-(routerCost+openaiCost)) > 1e-9 ||
		math.Abs(s.Billed-(routerCost+openaiCost*1.75)) > 1e-9 || resp.Totals.Billed != s.Billed {
		t.Errorf("session = %+v totals %+v", s, resp.Totals)
	}

	// /api/v1/usage carries the same provider and billing.
	w = apiGet(mux, "/api/v1/usage?days=1", "")
	var usage UsageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &usage); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range usage.Days[0].By {
		if e.Provider == "openrouter" {
			found = true
			if e.Cost != routerCost || e.Billed != routerCost || e.CostPartial {
				t.Errorf("usage entry = %+v", e)
			}
		}
	}
	if !found {
		t.Errorf("no openrouter usage entry: %s", w.Body)
	}
}

// The session page shows the index's per-provider billing.
func TestSessionPageBillsOpenRouterAtCost(t *testing.T) {
	idx := openrouterIndex(t)
	sessions, err := idx.ListAll(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.ID == openrouterID && (s.Billed != s.Cost || s.Cost == 0) {
			t.Fatalf("parent billed %v, cost %v", s.Billed, s.Cost)
		}
	}
	w := apiGet(NewMux(idx, Options{Logf: func(string, ...any) {}}), "/session/codex/"+openrouterID, "")
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	// $0.0577 or $0.0578 at cost; ×1.75 would be $0.1011.
	if body := w.Body.String(); !strings.Contains(body, `id="stat-billed">$0.057`) {
		t.Errorf("session page billed is not the OpenRouter cost")
	}
}
