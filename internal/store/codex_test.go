package store_test

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stream-agents/internal/store"
)

func TestCodexListSessions(t *testing.T) {
	tmp := t.TempDir()
	dayDir := filepath.Join(tmp, "2026", "05", "01")
	os.MkdirAll(dayDir, 0o755)
	src := filepath.Join("..", "..", "testdata", "codex", "session.jsonl")
	dst := filepath.Join(dayDir, "rollout-2026-05-01T10-00-00-codex-0000-0000-0000-000000000001.jsonl")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(dst, data, 0o644)

	cs := store.NewCodexStore(tmp)
	sessions, err := cs.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}
	s := sessions[0]
	if len(s.ActivityTimes) < 2 {
		t.Fatal("missing activity timestamps")
	}
	if s.Agent != "codex" {
		t.Errorf("Agent = %q, want codex", s.Agent)
	}
	if s.ID != "codex-0000-0000-0000-000000000001" {
		t.Errorf("ID = %q", s.ID)
	}
	if s.Project != "/Users/test/myproject" {
		t.Errorf("Project = %q", s.Project)
	}
	if s.Title != "review the latest commit" {
		t.Errorf("Title = %q", s.Title)
	}
}

func TestCodexLoadSession(t *testing.T) {
	tmp := t.TempDir()
	dayDir := filepath.Join(tmp, "2026", "05", "01")
	os.MkdirAll(dayDir, 0o755)
	src := filepath.Join("..", "..", "testdata", "codex", "session.jsonl")
	dst := filepath.Join(dayDir, "rollout-2026-05-01T10-00-00-codex-0000-0000-0000-000000000001.jsonl")
	data, _ := os.ReadFile(src)
	os.WriteFile(dst, data, 0o644)

	cs := store.NewCodexStore(tmp)
	cs.ListSessions(context.Background())

	msgs, err := cs.LoadSession(context.Background(), "codex-0000-0000-0000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages, got %d: %v", len(msgs), msgs)
	}
	wantRoles := []string{"user", "assistant", "tool_call", "tool_result"}
	for i, r := range wantRoles {
		if msgs[i].Role != r {
			t.Errorf("msgs[%d].Role = %q, want %q", i, msgs[i].Role, r)
		}
	}
	if msgs[0].Text != "review the latest commit" {
		t.Errorf("user text = %q", msgs[0].Text)
	}
	if msgs[2].Meta["name"] != "exec_command" {
		t.Errorf("tool_call name = %v", msgs[2].Meta["name"])
	}
	if msgs[3].Text != "abc1234 feat: add new endpoint" {
		t.Errorf("tool_result text = %q", msgs[3].Text)
	}
}

func TestCodexCompletedItems(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "codex", "completed-items.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	const id = "01a08f88-b845-7c61-9464-dfc0118e264c"
	if err := os.WriteFile(filepath.Join(root, "rollout-2026-09-11T08-14-57-"+id+".jsonl"), data, 0600); err != nil {
		t.Fatal(err)
	}
	cs := store.NewCodexStore(root)
	sessions, err := cs.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Title != "review the cutover script" {
		t.Fatalf("sessions = %+v", sessions)
	}
	msgs, err := cs.LoadSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages without duplicate response items, got %+v", msgs)
	}
	for i, role := range []string{"user", "assistant", "tool_call", "tool_result"} {
		if msgs[i].Role != role || msgs[i].Time.IsZero() {
			t.Errorf("message %d = %+v", i, msgs[i])
		}
	}
	if msgs[1].Text != "I will trace the script." {
		t.Errorf("assistant = %+v", msgs[1])
	}
	if msgs[2].Meta["name"] != "exec" || msgs[2].Meta["input"] != "const r = await tools.exec_command({cmd: 'pwd'}); text(r);" {
		t.Errorf("call = %+v", msgs[2])
	}
	if strings.TrimSpace(msgs[3].Text) != "/Users/test/myproject" || msgs[3].Meta["call_id"] != msgs[2].Meta["call_id"] {
		t.Errorf("result = %+v", msgs[3])
	}
}

func TestCodexFunctionOutputContentArray(t *testing.T) {
	msgs := store.ParseCodexJSONLLine([]byte(`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-2","output":[{"type":"input_text","text":"first"},{"type":"output_text","text":"second"}]}}`))
	if len(msgs) != 1 || msgs[0].Text != "first\nsecond" {
		t.Fatalf("messages = %+v", msgs)
	}
}

func TestCodexCumulativeStats(t *testing.T) {
	root := t.TempDir()
	turn := `{"timestamp":"2026-01-01T00:00:00Z","type":"turn_context","payload":{"model":"gpt-5.4"}}` + "\n"
	event := `{"timestamp":"2026-01-01T00:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":25,"cached_input_tokens":40}}}}` + "\n"
	path := filepath.Join(root, "rollout-2026-01-01T00-00-00-test.jsonl")
	if err := os.WriteFile(path, []byte(turn+event+event), 0600); err != nil {
		t.Fatal(err)
	}
	sessions, err := store.NewCodexStore(root).ListSessions(context.Background())
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %v %v", sessions, err)
	}
	s := sessions[0]
	if !s.HasTokens || s.InputTokens != 60 || s.OutputTokens != 25 || s.CacheReadTokens != 40 || s.Started.Year() != 2026 {
		t.Fatalf("incorrect usage: %+v", s)
	}
	wantCost := (60*2.5 + 40*.25 + 25*15) / 1_000_000
	if s.Model != "gpt-5.4" || !s.HasCost || s.Cost != wantCost {
		t.Fatalf("incorrect estimate: %+v, want cost %v", s, wantCost)
	}
}

func TestCodexCounterResetTotalsMatchUsage(t *testing.T) {
	root := t.TempDir()
	data := strings.Join([]string{
		`{"timestamp":"2026-01-01T00:00:00Z","type":"turn_context","payload":{"model":"gpt-5-codex"}}`,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"output_tokens":100,"cached_input_tokens":400}}}}`,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":3000,"output_tokens":300,"cached_input_tokens":1000}}}}`,
		// The cumulative counter drops: Codex started a new count.
		`{"timestamp":"2026-01-01T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":500,"output_tokens":50,"cached_input_tokens":200}}}}`,
	}, "\n") + "\n"
	path := filepath.Join(root, "rollout-2026-01-01T00-00-00-reset.jsonl")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	sessions, err := store.NewCodexStore(root).ListSessions(context.Background())
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = %+v, err = %v", sessions, err)
	}
	s := sessions[0]
	var in, out, cr, cw int
	for _, u := range s.Usage {
		in += u.InputTokens
		out += u.OutputTokens
		cr += u.CacheReadTokens
		cw += u.CacheCreationTokens
	}
	if s.InputTokens != in || s.OutputTokens != out || s.CacheReadTokens != cr || s.CacheCreationTokens != cw {
		t.Fatalf("session totals %d/%d/%d/%d != usage sums %d/%d/%d/%d", s.InputTokens, s.OutputTokens, s.CacheReadTokens, s.CacheCreationTokens, in, out, cr, cw)
	}
	// input (3000-1000) + (500-200), output 300+50, cache read 1000+200
	if !s.HasTokens || s.InputTokens != 2300 || s.OutputTokens != 350 || s.CacheReadTokens != 1200 || s.CacheCreationTokens != 0 {
		t.Fatalf("session totals = %+v", s)
	}
	wantCost := (2300*1.25 + 1200*.125 + 350*10) / 1_000_000
	if !s.HasCost || math.Abs(s.Cost-wantCost) > 1e-12 {
		t.Fatalf("cost = %v, want %v", s.Cost, wantCost)
	}
}

func TestCodexEstimatedCostAcrossModelSwitch(t *testing.T) {
	root := t.TempDir()
	data := strings.Join([]string{
		`{"timestamp":"2026-01-01T00:00:00Z","type":"turn_context","payload":{"model":"gpt-5-codex"}}`,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000000,"output_tokens":0,"cached_input_tokens":0}}}}`,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"turn_context","payload":{"model":"gpt-5.4"}}`,
		`{"timestamp":"2026-01-01T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":2000000,"output_tokens":0,"cached_input_tokens":0}}}}`,
	}, "\n") + "\n"
	path := filepath.Join(root, "rollout-2026-01-01T00-00-00-switch.jsonl")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	sessions, err := store.NewCodexStore(root).ListSessions(context.Background())
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = %+v, err = %v", sessions, err)
	}
	s := sessions[0]
	if s.Model != "gpt-5-codex, gpt-5.4" || !s.HasCost || s.Cost != 3.75 {
		t.Fatalf("switched-model estimate = %+v", s)
	}
	if u := s.Usage; len(u) != 2 || u[0].Provider != "openai" || u[0].Model != "gpt-5-codex" || u[0].InputTokens != 1000000 || u[0].Cost != 1.25 || u[1].Model != "gpt-5.4" || u[1].InputTokens != 1000000 || u[1].Cost != 2.5 {
		t.Fatalf("per-model usage = %+v", u)
	}
}

func writeOpenRouterRollout(t *testing.T, root, model string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "codex", "openrouter.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if model != "" {
		data = []byte(strings.ReplaceAll(string(data), `"model":"google/gemini-4-neon"`, `"model":"`+model+`"`))
	}
	path := filepath.Join(root, "rollout-2026-12-02T12-03-29-01a236a3-0000-7000-8000-000000000001.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// 30000 input of which 20000 cached reads and 3000 cache writes, 1500 output
// (reasoning included) at gemini-4-neon's fixture prices per million tokens.
const openrouterFixtureCost = (7000*3 + 20000*.15 + 3000*3.75 + 1500*15) / 1_000_000

func TestCodexOpenRouterSession(t *testing.T) {
	root := t.TempDir()
	writeOpenRouterRollout(t, root, "")
	cs := store.NewCodexStore(root)
	cs.OpenRouter = loadedCatalogue(t)
	sessions, err := cs.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = %+v, err = %v", sessions, err)
	}
	s := sessions[0]
	if s.InputTokens != 7000 || s.CacheReadTokens != 20000 || s.CacheCreationTokens != 3000 || s.OutputTokens != 1500 {
		t.Fatalf("tokens = %+v", s)
	}
	if !s.HasCost || !near(s.Cost, openrouterFixtureCost) {
		t.Fatalf("cost = %v (has %v), want %v", s.Cost, s.HasCost, openrouterFixtureCost)
	}
	if len(s.Usage) != 1 {
		t.Fatalf("usage = %+v", s.Usage)
	}
	u := s.Usage[0]
	if u.Provider != "openrouter" || u.Model != "google/gemini-4-neon" || !u.HasCost || !near(u.Cost, openrouterFixtureCost) ||
		u.InputTokens != 7000 || u.CacheCreationTokens != 3000 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestCodexOpenRouterVariantAndUnknownModel(t *testing.T) {
	for _, tc := range []struct {
		model  string
		priced bool
	}{{"google/gemini-4-neon:nitro", true}, {"mystery/model", false}} {
		root := t.TempDir()
		writeOpenRouterRollout(t, root, tc.model)
		cs := store.NewCodexStore(root)
		cs.OpenRouter = loadedCatalogue(t)
		sessions, _ := cs.ListSessions(context.Background())
		s := sessions[0]
		if s.HasCost != tc.priced || s.Usage[0].HasCost != tc.priced || s.Usage[0].Provider != "openrouter" {
			t.Errorf("%s: session %+v", tc.model, s)
		}
		if tc.priced && !near(s.Cost, openrouterFixtureCost) {
			t.Errorf("%s: cost %v", tc.model, s.Cost)
		}
	}
}

func codexProviderOf(t *testing.T, lines ...string) store.ModelUsage {
	t.Helper()
	root := t.TempDir()
	lines = append(lines,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"model":"gpt-5.4"}}`,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":10}}}}`)
	path := filepath.Join(root, "rollout-2026-01-01T00-00-00-provider.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := store.NewCodexStore(root)
	cs.OpenRouter = loadedCatalogue(t)
	sessions, err := cs.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 || len(sessions[0].Usage) != 1 {
		t.Fatalf("sessions = %+v, err = %v", sessions, err)
	}
	return sessions[0].Usage[0]
}

func TestCodexProvider(t *testing.T) {
	// No model_provider: OpenAI, priced from the built-in table.
	if u := codexProviderOf(t, `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"cwd":"/x"}}`); u.Provider != "openai" || !u.HasCost {
		t.Errorf("default provider usage = %+v", u)
	}
	// An unknown provider is unpriced, even for a model the table knows.
	if u := codexProviderOf(t, `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"cwd":"/x","model_provider":"ollama"}}`); u.Provider != "ollama" || u.HasCost {
		t.Errorf("unknown provider usage = %+v", u)
	}
	// A fork's later session_meta (copied history) keeps the first provider.
	u := codexProviderOf(t,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"cwd":"/x","model_provider":"openrouter"}}`,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"cwd":"/x","model_provider":"openai"}}`)
	if u.Provider != "openrouter" || u.HasCost {
		t.Errorf("forked provider usage = %+v (gpt-5.4 is not in the OpenRouter fixture)", u)
	}
}

// A session parsed before the catalogue arrived is priced once it does,
// without the rollout changing.
func TestCodexOpenRouterRepricedWhenCatalogueLoads(t *testing.T) {
	root := t.TempDir()
	writeOpenRouterRollout(t, root, "")
	cs := store.NewCodexStore(root)
	cs.OpenRouter = &store.OpenRouterCatalogue{}
	sessions, _ := cs.ListSessions(context.Background())
	if s := sessions[0]; s.HasCost || s.Usage[0].Provider != "openrouter" {
		t.Fatalf("priced without a catalogue: %+v", s)
	}
	if err := cs.OpenRouter.LoadFile(openrouterFixture); err != nil {
		t.Fatal(err)
	}
	sessions, _ = cs.ListSessions(context.Background())
	if s := sessions[0]; !s.HasCost || !near(s.Cost, openrouterFixtureCost) {
		t.Fatalf("not re-priced: %+v", s)
	}
}

// writeOpenAIRollout writes an OpenAI Codex rollout on model: 1M input
// (0.5M of it cached) and 1M output tokens.
func writeOpenAIRollout(t *testing.T, root, model string) {
	t.Helper()
	lines := []string{
		`{"timestamp":"2026-12-04T10:00:00Z","type":"session_meta","payload":{"cwd":"/x"}}`,
		`{"timestamp":"2026-12-04T10:00:01Z","type":"turn_context","payload":{"model":"` + model + `"}}`,
		`{"timestamp":"2026-12-04T10:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000000,"cached_input_tokens":500000,"output_tokens":1000000}}}}`,
	}
	path := filepath.Join(root, "rollout-2026-12-04T10-00-00-01a236a3-0000-7000-8000-000000000002.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every current -sol/-astra/-luna model is priced from the built-in table.
func TestCodexCurrentOpenAIModelsPriced(t *testing.T) {
	for _, model := range []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna"} {
		root := t.TempDir()
		writeOpenAIRollout(t, root, model)
		cs := store.NewCodexStore(root)
		cs.OpenRouter = loadedCatalogue(t)
		sessions, err := cs.ListSessions(context.Background())
		if err != nil || len(sessions) != 1 || len(sessions[0].Usage) != 1 {
			t.Fatalf("%s: sessions = %+v, err = %v", model, sessions, err)
		}
		s, u := sessions[0], sessions[0].Usage[0]
		if !s.HasCost || s.Cost <= 0 || u.CostPartial() || u.Estimated || u.Provider != "openai" {
			t.Errorf("%s: cost %v, usage %+v", model, s.Cost, u)
		}
	}
}

// An OpenAI model missing from the table is unpriced until the catalogue
// lists it as openai/<model>; then it is priced as an estimate, without the
// rollout changing. A model in neither source stays unpriced.
func TestCodexOpenAIFallbackRepricedWhenCatalogueLoads(t *testing.T) {
	root := t.TempDir()
	writeOpenAIRollout(t, root, "gpt-9-test")
	cs := store.NewCodexStore(root)
	cs.OpenRouter = &store.OpenRouterCatalogue{}
	sessions, _ := cs.ListSessions(context.Background())
	if u := sessions[0].Usage[0]; sessions[0].HasCost || !u.CostPartial() || u.Estimated {
		t.Fatalf("priced without a catalogue: %+v", u)
	}
	data := `{"data":[{"id":"openai/gpt-9-test","pricing":{"prompt":"0.000001","completion":"0.000004","input_cache_read":"0.0000001"}}]}`
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cs.OpenRouter.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	sessions, _ = cs.ListSessions(context.Background())
	// 0.5M uncached input at $1, 0.5M cache reads at $0.1, 1M output at $4.
	const want = .5 + .05 + 4
	if s, u := sessions[0], sessions[0].Usage[0]; !s.HasCost || !near(s.Cost, want) || u.CostPartial() || !u.Estimated || u.Provider != "openai" {
		t.Fatalf("not re-priced as estimate: cost %v, usage %+v", s.Cost, u)
	}

	other := t.TempDir()
	writeOpenAIRollout(t, other, "gpt-9-unknown")
	cs = store.NewCodexStore(other)
	cs.OpenRouter = &store.OpenRouterCatalogue{}
	if err := cs.OpenRouter.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	sessions, _ = cs.ListSessions(context.Background())
	if u := sessions[0].Usage[0]; sessions[0].HasCost || u.Cost != 0 || !u.CostPartial() || u.Estimated {
		t.Fatalf("unknown model got a price: %+v", u)
	}
}
