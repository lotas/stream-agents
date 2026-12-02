package store_test

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"stream-agents/internal/store"
)

var openrouterFixture = filepath.Join("..", "..", "testdata", "openrouter", "models.json")

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func loadedCatalogue(t *testing.T) *store.OpenRouterCatalogue {
	t.Helper()
	c := &store.OpenRouterCatalogue{}
	if err := c.LoadFile(openrouterFixture); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOpenRouterPrice(t *testing.T) {
	c := loadedCatalogue(t)
	p, ok := c.Price("google/gemini-4-neon")
	if !ok || !near(p.Input, 3) || !near(p.Output, 15) || !near(p.CacheRead, .15) || !near(p.CacheWrite, 3.75) {
		t.Fatalf("gemini = %+v %v", p, ok)
	}
	// Cache prices absent or "0" fall back to the prompt price.
	p, ok = c.Price("deepseek/deepseek-v3.2")
	if !ok || !near(p.Input, .26) || !near(p.Output, .38) || !near(p.CacheRead, .26) || !near(p.CacheWrite, .26) {
		t.Fatalf("deepseek = %+v %v", p, ok)
	}
	p, ok = c.Price("amazon/ergo-1.0")
	if !ok || !near(p.CacheRead, .03) || !near(p.CacheWrite, 1) {
		t.Fatalf("ergo = %+v %v", p, ok)
	}
	// A :variant suffix falls back to the base model.
	if v, ok := c.Price("deepseek/deepseek-v3.2:nitro"); !ok || !near(v.Input, .26) || !near(v.Output, .38) {
		t.Fatalf("nitro = %+v %v", v, ok)
	}
	for _, id := range []string{"openrouter/auto", "mystery/model", "mystery/model:nitro", ""} {
		if _, ok := c.Price(id); ok {
			t.Errorf("%q priced", id)
		}
	}
	var nilCat *store.OpenRouterCatalogue
	if _, ok := nilCat.Price("amazon/ergo-1.0"); ok || nilCat.Version() != 0 {
		t.Error("nil catalogue priced")
	}
}

func TestOpenRouterLoadFileBad(t *testing.T) {
	c := loadedCatalogue(t)
	v := c.Version()
	bad := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(bad, []byte(`{"data":[]}`), 0o600)
	if err := c.LoadFile(bad); err == nil {
		t.Fatal("empty catalogue accepted")
	}
	if _, ok := c.Price("amazon/ergo-1.0"); !ok || c.Version() != v {
		t.Fatal("bad file replaced the prices")
	}
}

func TestOpenRouterRefresh(t *testing.T) {
	fixture, err := os.ReadFile(openrouterFixture)
	if err != nil {
		t.Fatal(err)
	}
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("credentials sent: %v", r.Header)
		}
		if ua := r.Header.Get("User-Agent"); ua != "stream-agents" {
			t.Errorf("User-Agent = %q", ua)
		}
		if fail {
			http.Error(w, "boom", 500)
			return
		}
		w.Write(fixture)
	}))
	defer srv.Close()
	t.Setenv("OPENROUTER_API_KEY", "sk-or-secret")

	path := filepath.Join(t.TempDir(), "cache", "openrouter-models.json")
	c := &store.OpenRouterCatalogue{}
	if err := c.Refresh(context.Background(), srv.URL, path); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Price("amazon/ergo-1.0"); !ok || c.Version() != 1 {
		t.Fatal("refresh did not load prices")
	}
	if got, _ := os.ReadFile(path); string(got) != string(fixture) {
		t.Fatal("refresh did not write the cache file")
	}

	fail = true
	if err := c.Refresh(context.Background(), srv.URL, path); err == nil {
		t.Fatal("500 accepted")
	}
	if _, ok := c.Price("amazon/ergo-1.0"); !ok || c.Version() != 1 {
		t.Fatal("failed refresh dropped the prices")
	}
	if got, _ := os.ReadFile(path); string(got) != string(fixture) {
		t.Fatal("failed refresh touched the cache file")
	}

	// Offline: a new process uses the last good copy.
	offline := &store.OpenRouterCatalogue{}
	offline.Ensure(context.Background(), srv.URL, path, time.Hour)
	if _, ok := offline.Price("amazon/ergo-1.0"); !ok {
		t.Fatal("cached copy not used when the fetch fails")
	}
}

func TestOpenRouterEnsureSkipsFreshCache(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "openrouter-models.json")
	data, _ := os.ReadFile(openrouterFixture)
	os.WriteFile(path, data, 0o600)
	c := &store.OpenRouterCatalogue{}
	c.Ensure(context.Background(), srv.URL, path, time.Hour)
	if calls != 0 {
		t.Fatalf("fresh cache fetched %d times", calls)
	}
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(path, old, old)
	c.Ensure(context.Background(), srv.URL, path, time.Hour)
	if calls != 1 {
		t.Fatalf("stale cache fetched %d times", calls)
	}
	// "off" (empty URL) never fetches.
	c.Ensure(context.Background(), "", path, time.Hour)
	if calls != 1 {
		t.Fatalf("disabled fetch ran")
	}
}
