package store

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type codexEntry struct {
	path    string
	mtime   time.Time
	session Session
	// needsCatalogue marks a session whose pricing depends on the OpenRouter
	// catalogue (OpenRouter usage, or OpenAI usage missing from the built-in
	// table), priced against catalogue version catalogue; it is re-parsed when
	// the catalogue changes.
	needsCatalogue bool
	catalogue      uint64
}

// codexTokenUsage follows OpenAI's convention, which OpenRouter rollouts keep
// too (total_tokens = input_tokens + output_tokens): input_tokens includes
// cached reads and cache writes, and output_tokens includes reasoning, so
// reasoning is billed as output.
type codexTokenUsage struct {
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
	Cached     int `json:"cached_input_tokens"`
	CacheWrite int `json:"cache_write_input_tokens"`
	Reasoning  int `json:"reasoning_output_tokens"`
}

func (u codexTokenUsage) tokenUsage() TokenUsage {
	input := u.Input - u.Cached - u.CacheWrite
	if input < 0 {
		input = 0
	}
	return TokenUsage{InputTokens: input, OutputTokens: u.Output, CacheReadTokens: u.Cached, CacheCreationTokens: u.CacheWrite}
}

func (u codexTokenUsage) delta(previous codexTokenUsage) codexTokenUsage {
	if u.Input < previous.Input || u.Output < previous.Output || u.Cached < previous.Cached || u.CacheWrite < previous.CacheWrite {
		return u
	}
	return codexTokenUsage{
		Input:      u.Input - previous.Input,
		Output:     u.Output - previous.Output,
		Cached:     u.Cached - previous.Cached,
		CacheWrite: u.CacheWrite - previous.CacheWrite,
		Reasoning:  u.Reasoning - previous.Reasoning,
	}
}

// CodexStore scans ~/.codex/sessions/YYYY/MM/DD/ and serves Codex transcripts.
type CodexStore struct {
	root string
	// OpenRouter prices sessions whose model_provider is "openrouter"; nil
	// leaves them unpriced.
	OpenRouter *OpenRouterCatalogue
	mu         sync.Mutex
	index      map[string]codexEntry
}

func NewCodexStore(root string) *CodexStore {
	return &CodexStore{root: root, index: make(map[string]codexEntry)}
}

func (s *CodexStore) Agent() string { return "codex" }

func (s *CodexStore) ListSessions(ctx context.Context) ([]Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := filepath.WalkDir(s.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		mtime := fi.ModTime()

		id := codexIDFromPath(path)
		if id == "" {
			return nil
		}

		version := s.OpenRouter.Version()
		if existing, ok := s.index[id]; ok && !mtime.After(existing.mtime) &&
			(!existing.needsCatalogue || existing.catalogue == version) {
			return nil
		}

		sess := parseCodexSession(path, id, mtime, s.OpenRouter)
		s.index[id] = codexEntry{path: path, mtime: mtime, session: sess,
			needsCatalogue: sess.needsCatalogue(), catalogue: version}
		return nil
	})
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	out := make([]Session, 0, len(s.index))
	for _, e := range s.index {
		out = append(out, e.session)
	}
	sortSessionsByModified(out)
	return out, nil
}

func (s *CodexStore) FilePath(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.index[id]; ok {
		return e.path
	}
	return ""
}

func (s *CodexStore) LoadSession(ctx context.Context, id string) ([]Message, error) {
	s.mu.Lock()
	e, ok := s.index[id]
	s.mu.Unlock()
	if !ok {
		return nil, os.ErrNotExist
	}
	return parseCodexJSONL(e.path)
}

// codexIDFromPath extracts the UUID from a Codex filename.
// Filenames: rollout-2026-02-11T13-42-40-<uuid>.jsonl
// Strip "rollout-" prefix, then strip first 20 chars (the timestamp segment).
func codexIDFromPath(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	base = strings.TrimPrefix(base, "rollout-")
	if len(base) > 20 {
		return base[20:]
	}
	return base
}

// codexUsageCost prices usage of model on provider. OpenAI models come from
// the built-in table, falling back to the OpenRouter catalogue's
// "openai/<model>" entry (estimated); OpenRouter models come from the
// catalogue; other providers are unpriced.
func codexUsageCost(provider, model string, usage TokenUsage, openrouter *OpenRouterCatalogue) (cost float64, ok, estimated bool) {
	switch provider {
	case "openai":
		if cost, ok := estimateModelCost(model, usage); ok {
			return cost, true, false
		}
		if model == "" {
			return 0, false, false
		}
		price, ok := openrouter.Price("openai/" + model)
		if !ok {
			return 0, false, false
		}
		return costFromPrice(price, usage), true, true
	case "openrouter":
		price, ok := openrouter.Price(model)
		if !ok {
			return 0, false, false
		}
		return costFromPrice(price, usage), true, false
	}
	return 0, false, false
}

// needsCatalogue reports whether a Codex session's cost depends on the
// OpenRouter catalogue: OpenRouter usage, or OpenAI usage that is unpriced or
// priced from the catalogue fallback.
func (s *Session) needsCatalogue() bool {
	for _, u := range s.Usage {
		if u.Provider == "openrouter" || (u.Provider == "openai" && (u.CostPartial() || u.Estimated)) {
			return true
		}
	}
	return false
}

func parseCodexSession(fpath, id string, mtime time.Time, openrouter *OpenRouterCatalogue) Session {
	sess := Session{
		Agent:    "codex",
		ID:       id,
		Modified: mtime,
	}

	f, err := os.Open(fpath)
	if err != nil {
		return sess
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), maxTranscriptLine)
	count := 0
	var firstTime, lastTime time.Time
	var currentModel string
	provider := "openai"
	var models []string
	modelSeen := make(map[string]bool)
	var previousUsage codexTokenUsage
	var turn codexTurn
	metaSeen := false
	for scanner.Scan() {
		count++
		var line struct {
			Timestamp time.Time       `json:"timestamp"`
			Type      string          `json:"type"`
			Payload   json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			continue
		}
		if !line.Timestamp.IsZero() {
			if firstTime.IsZero() {
				firstTime = line.Timestamp
			}
			lastTime = line.Timestamp
			sess.ActivityTimes = append(sess.ActivityTimes, line.Timestamp)
		}
		if line.Type == "event_msg" {
			var event struct {
				Type string `json:"type"`
				Info struct {
					Total *codexTokenUsage `json:"total_token_usage"`
				} `json:"info"`
			}
			if json.Unmarshal(line.Payload, &event) == nil {
				turn.observe(event.Type, line.Timestamp)
			}
			if event.Type == "token_count" && event.Info.Total != nil {
				// Codex reports cumulative totals; session totals, usage and cost
				// all add the per-event delta (a drop in the counter starts a new count).
				u := event.Info.Total
				sess.HasTokens = true
				delta := u.delta(previousUsage).tokenUsage()
				sess.InputTokens += delta.InputTokens
				sess.OutputTokens += delta.OutputTokens
				sess.CacheReadTokens += delta.CacheReadTokens
				sess.CacheCreationTokens += delta.CacheCreationTokens
				var costPtr *float64
				cost, ok, estimated := codexUsageCost(provider, currentModel, delta, openrouter)
				if ok {
					sess.HasCost = true
					sess.Cost += cost
					costPtr = &cost
				}
				sess.addUsage(provider, currentModel, &delta, costPtr, estimated)
				previousUsage = *u
			}
		}
		if line.Type == "turn_context" {
			var turn struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(line.Payload, &turn) == nil && turn.Model != "" {
				currentModel = turn.Model
				if !modelSeen[currentModel] {
					modelSeen[currentModel] = true
					models = append(models, currentModel)
				}
			}
		}
		if line.Type == "session_meta" {
			var meta struct {
				CWD           string          `json:"cwd"`
				Originator    string          `json:"originator"`
				Source        json.RawMessage `json:"source"`
				ModelProvider string          `json:"model_provider"`
			}
			json.Unmarshal(line.Payload, &meta)
			sess.Project = meta.CWD
			sess.Sidechain = codexDriven(meta.Originator, meta.Source)
			if !metaSeen {
				// Later session_meta records come from history a fork copied.
				metaSeen = true
				sess.Parent = codexParent(meta.Source)
				if meta.ModelProvider != "" {
					provider = meta.ModelProvider
				}
			}
		}
		if sess.Title == "" {
			for _, msg := range ParseCodexJSONLLine(scanner.Bytes()) {
				if msg.Role == "user" {
					t := msg.Text
					if runes := []rune(t); len(runes) > 120 {
						t = string(runes[:120]) + "…"
					}
					sess.Title = t
					break
				}
			}
		}
	}
	sess.Model = strings.Join(models, ", ")
	turn.Model = currentModel
	sess.Turn = turn.TurnState
	sess.Started = firstTime
	sess.MessageCount = count
	if !firstTime.IsZero() && lastTime.After(firstTime) {
		sess.Duration = lastTime.Sub(firstTime)
	}
	return sess
}

// codexDriven reports whether a rollout was run by another program rather
// than a person: `codex exec`, a subagent (source is an object such as
// {"subagent": ...}), or a client that is not Codex's own, such as the Codex
// plugin inside Claude Code (originator "Claude Code").
func codexDriven(originator string, source json.RawMessage) bool {
	var src string
	if len(source) > 0 && json.Unmarshal(source, &src) != nil {
		return true
	}
	if src == "exec" {
		return true
	}
	return originator != "" && !strings.HasPrefix(strings.ToLower(originator), "codex")
}

// codexParent returns the parent thread of a spawned subagent, whose source
// is {"subagent": {"thread_spawn": {"parent_thread_id": ...}}}. Other
// subagents (review, compact, guardian) do not name one.
func codexParent(source json.RawMessage) string {
	var src struct {
		Subagent struct {
			ThreadSpawn struct {
				ParentThreadID string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	if json.Unmarshal(source, &src) != nil {
		return ""
	}
	return src.Subagent.ThreadSpawn.ParentThreadID
}

func parseCodexJSONL(fpath string) ([]Message, error) {
	f, err := os.Open(fpath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseCodexMessages(f)
}

// ParseCodexMessages parses Codex JSONL messages from r.
func ParseCodexMessages(r io.Reader) ([]Message, error) {
	var msgs []Message
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1<<20), maxTranscriptLine)
	for scanner.Scan() {
		msgs = append(msgs, ParseCodexJSONLLine(scanner.Bytes())...)
	}
	return msgs, scanner.Err()
}

// ParseCodexJSONLLine parses a single raw JSONL line from a Codex session file.
func ParseCodexJSONLLine(data []byte) []Message {
	var line struct {
		Timestamp time.Time       `json:"timestamp"`
		Type      string          `json:"type"`
		Payload   json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(data, &line) != nil {
		return nil
	}
	switch line.Type {
	case "event_msg":
		var payload struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Item    struct {
				Type    string          `json:"type"`
				Content json.RawMessage `json:"content"`
			} `json:"item"`
		}
		if json.Unmarshal(line.Payload, &payload) != nil {
			return nil
		}
		switch payload.Type {
		case "item_completed":
			// Use completed conversation events, not response_item messages:
			// rollouts contain both, and response items also include injected context.
			var role string
			switch payload.Item.Type {
			case "UserMessage":
				role = "user"
			case "AgentMessage":
				role = "assistant"
			default:
				return nil
			}
			return []Message{{Role: role, Text: codexContentText(payload.Item.Content), Time: line.Timestamp}}
		case "user_message":
			return []Message{{Role: "user", Text: payload.Message, Time: line.Timestamp}}
		case "agent_message":
			return []Message{{Role: "assistant", Text: payload.Message, Time: line.Timestamp}}
		}
	case "response_item":
		var payload struct {
			Type      string          `json:"type"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			CallID    string          `json:"call_id"`
			Output    json.RawMessage `json:"output"`
			Input     string          `json:"input"`
		}
		if json.Unmarshal(line.Payload, &payload) != nil {
			return nil
		}
		switch payload.Type {
		case "function_call", "custom_tool_call":
			args := payload.Arguments
			if payload.Type == "custom_tool_call" {
				args = payload.Input
			}
			if len(args) > 200 {
				args = args[:200] + "…"
			}
			meta := map[string]any{"name": payload.Name, "call_id": payload.CallID, "input": args}
			return []Message{{Role: "tool_call", Text: payload.Name, Meta: meta, Time: line.Timestamp}}
		case "function_call_output", "custom_tool_call_output":
			out := codexContentText(payload.Output)
			if idx := strings.Index(out, "\nOutput:\n"); idx >= 0 {
				out = out[idx+len("\nOutput:\n"):]
			}
			meta := map[string]any{"call_id": payload.CallID}
			return []Message{{Role: "tool_result", Text: out, Meta: meta, Time: line.Timestamp}}
		}
	}
	return nil
}

// codexContentText accepts legacy string outputs and multimodal content arrays.
// Non-text blocks (such as images) do not prevent adjacent text from rendering.
func codexContentText(data json.RawMessage) string {
	var text string
	if json.Unmarshal(data, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(data, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		switch block.Type {
		case "text", "Text", "input_text", "output_text":
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}
