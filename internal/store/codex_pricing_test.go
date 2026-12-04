package store

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

// catalogueWith loads an OpenRouter catalogue listing openai/gpt-9-test at
// $1/$4 per million input/output tokens and $0.1 per million cache reads.
func catalogueWith(t *testing.T) *OpenRouterCatalogue {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.json")
	data := `{"data":[{"id":"openai/gpt-9-test","pricing":{"prompt":"0.000001","completion":"0.000004","input_cache_read":"0.0000001"}}]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &OpenRouterCatalogue{}
	if err := c.LoadFile(path); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCodexUsageCostOpenAIFallback(t *testing.T) {
	usage := TokenUsage{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}
	cat := catalogueWith(t)
	for _, tc := range []struct {
		name, provider, model string
		cat                   *OpenRouterCatalogue
		cost                  float64
		ok, estimated         bool
	}{
		{"table model is authoritative", "openai", "gpt-6.2-sol", cat, 12.1, true, false},
		{"missing from table: catalogue fallback", "openai", "gpt-9-test", cat, 5.1, true, true},
		{"in neither source", "openai", "gpt-9-unknown", cat, 0, false, false},
		{"no catalogue", "openai", "gpt-9-test", nil, 0, false, false},
		{"empty model", "openai", "", cat, 0, false, false},
		// OpenRouter usage is billed at the catalogue price: not an estimate.
		{"openrouter provider", "openrouter", "openai/gpt-9-test", cat, 5.1, true, false},
		{"other provider", "ollama", "gpt-9-test", cat, 0, false, false},
	} {
		cost, ok, estimated := codexUsageCost(tc.provider, tc.model, usage, tc.cat)
		if ok != tc.ok || estimated != tc.estimated || math.Abs(cost-tc.cost) > 1e-9 {
			t.Errorf("%s: got (%v, %v, %v), want (%v, %v, %v)", tc.name, cost, ok, estimated, tc.cost, tc.ok, tc.estimated)
		}
	}
}
