package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultOpenRouterModelsURL is OpenRouter's public model catalogue. It needs
// no API key.
const DefaultOpenRouterModelsURL = "https://openrouter.ai/api/v1/models"

// OpenRouterCatalogue prices OpenRouter models from the public catalogue,
// cached on disk. The zero value (and a nil pointer) prices nothing.
type OpenRouterCatalogue struct {
	// Client fetches the catalogue; nil uses a client with a 20 s timeout.
	Client *http.Client

	mu        sync.RWMutex
	prices    map[string]modelPrice
	version   uint64 // bumped on every successful load
	errLogged bool
}

// Version changes whenever a new catalogue is loaded, so cached costs priced
// against an older one can be recomputed.
func (c *OpenRouterCatalogue) Version() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

// Price returns the USD-per-million price of model id. An id with a
// ":variant" suffix (e.g. ":nitro") falls back to its base model.
func (c *OpenRouterCatalogue) Price(id string) (modelPrice, bool) {
	if c == nil {
		return modelPrice{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if p, ok := c.prices[id]; ok {
		return p, true
	}
	if i := strings.LastIndex(id, ":"); i > strings.LastIndex(id, "/") {
		if p, ok := c.prices[id[:i]]; ok {
			return p, true
		}
	}
	return modelPrice{}, false
}

// LoadFile loads a cached catalogue. A missing or unparsable file leaves the
// current prices in place and returns an error.
func (c *OpenRouterCatalogue) LoadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	prices, err := parseOpenRouterModels(data)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	c.set(prices)
	return nil
}

// Refresh fetches the catalogue from url and, when it parses, writes it to
// path (if non-empty) and swaps it in. On any error the previous prices and
// file stay as they were. No credentials are ever sent.
func (c *OpenRouterCatalogue) Refresh(ctx context.Context, url, path string) error {
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "stream-agents")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("openrouter models: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	prices, err := parseOpenRouterModels(data)
	if err != nil {
		return fmt.Errorf("openrouter models: %w", err)
	}
	if path != "" {
		if err := writeFileAtomic(path, data); err != nil {
			return err
		}
	}
	c.set(prices)
	return nil
}

// Ensure loads the cached file and, unless url is empty, refreshes it when it
// is missing or older than maxAge. Errors are logged once; prices stay at the
// last good copy.
func (c *OpenRouterCatalogue) Ensure(ctx context.Context, url, path string, maxAge time.Duration) {
	fresh := false
	if path != "" {
		if fi, err := os.Stat(path); err == nil {
			if err := c.LoadFile(path); err != nil {
				c.logOnce(err)
			} else {
				fresh = time.Since(fi.ModTime()) < maxAge
			}
		}
	}
	if url == "" || fresh {
		return
	}
	if err := c.Refresh(ctx, url, path); err != nil {
		c.logOnce(err)
	}
}

// Run calls Ensure now and then every interval until ctx is done.
func (c *OpenRouterCatalogue) Run(ctx context.Context, url, path string, every time.Duration) {
	c.Ensure(ctx, url, path, every)
	if url == "" {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.Refresh(ctx, url, path); err != nil {
				c.logOnce(err)
			}
		}
	}
}

func (c *OpenRouterCatalogue) set(prices map[string]modelPrice) {
	c.mu.Lock()
	c.prices = prices
	c.version++
	c.errLogged = false
	c.mu.Unlock()
}

func (c *OpenRouterCatalogue) logOnce(err error) {
	c.mu.Lock()
	logged := c.errLogged
	c.errLogged = true
	c.mu.Unlock()
	if !logged {
		log.Printf("openrouter pricing: %v (keeping the last good catalogue)", err)
	}
}

// parseOpenRouterModels converts the catalogue's per-token decimal strings to
// USD per million tokens. Cache prices fall back to the prompt price when the
// model doesn't list them (absent or "0"); models with no valid prompt and completion price
// (e.g. "-1" for variable-price routers) are skipped.
func parseOpenRouterModels(data []byte) (map[string]modelPrice, error) {
	var doc struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				Prompt          string `json:"prompt"`
				Completion      string `json:"completion"`
				InputCacheRead  string `json:"input_cache_read"`
				InputCacheWrite string `json:"input_cache_write"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	prices := make(map[string]modelPrice, len(doc.Data))
	for _, m := range doc.Data {
		input, ok1 := perMillion(m.Pricing.Prompt)
		output, ok2 := perMillion(m.Pricing.Completion)
		if m.ID == "" || !ok1 || !ok2 {
			continue
		}
		p := modelPrice{Input: input, Output: output, CacheRead: input, CacheWrite: input}
		if v, ok := perMillion(m.Pricing.InputCacheRead); ok && v > 0 {
			p.CacheRead = v
		}
		if v, ok := perMillion(m.Pricing.InputCacheWrite); ok && v > 0 {
			p.CacheWrite = v
		}
		prices[m.ID] = p
	}
	if len(prices) == 0 {
		return nil, errors.New("no priced models")
	}
	return prices, nil
}

// perMillion parses a USD-per-token string; absent and negative values are
// reported as missing.
func perMillion(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v * 1_000_000, true
}
