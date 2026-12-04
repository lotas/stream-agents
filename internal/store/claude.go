package store

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ClaudeDecodeProject converts a ~/.claude/projects dir name to an absolute path.
// Claude encodes the cwd by replacing every "/" with "-", giving a leading "-".
func ClaudeDecodeProject(dirName string) string {
	s := strings.TrimPrefix(dirName, "-")
	return "/" + strings.ReplaceAll(s, "-", "/")
}

type claudeEntry struct {
	path    string
	mtime   time.Time
	subs    string // claudeSubagentStamp of the session's subagents when parsed
	session Session
}

// claudeSubagent is a parsed subagent transcript, kept until its file changes.
type claudeSubagent struct {
	mtime   time.Time
	session Session
}

// ClaudeStore scans one or more Claude projects directories and serves transcripts.
type ClaudeStore struct {
	roots    []string
	mu       sync.Mutex
	index    map[string]claudeEntry
	subs     map[string]claudeSubagent // by path
	registry claudeRegistry
}

func NewClaudeStore(roots ...string) *ClaudeStore {
	return &ClaudeStore{roots: roots, index: make(map[string]claudeEntry), subs: make(map[string]claudeSubagent)}
}

func (s *ClaudeStore) Agent() string { return "claude" }

func (s *ClaudeStore) ListSessions(ctx context.Context) ([]Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, root := range s.roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		for _, projEntry := range entries {
			if !projEntry.IsDir() {
				continue
			}
			projDir := filepath.Join(root, projEntry.Name())
			files, err := os.ReadDir(projDir)
			if err != nil {
				continue
			}
			dirs := make(map[string]bool)
			for _, f := range files {
				if f.IsDir() {
					dirs[f.Name()] = true
				}
			}
			for _, f := range files {
				if f.IsDir() || filepath.Ext(f.Name()) != ".jsonl" {
					continue
				}
				id := strings.TrimSuffix(f.Name(), ".jsonl")
				fpath := filepath.Join(projDir, f.Name())
				fi, err := f.Info()
				if err != nil {
					continue
				}
				mtime := fi.ModTime()
				var subFiles []os.DirEntry
				if dirs[id] {
					subFiles, _ = os.ReadDir(filepath.Join(projDir, id, "subagents"))
				}
				subs := claudeSubagentStamp(subFiles)

				if existing, ok := s.index[id]; ok && !mtime.After(existing.mtime) && existing.subs == subs {
					continue
				}

				sess := s.parseSessionMeta(fpath, id, projEntry.Name(), mtime)
				s.addSubagents(&sess, filepath.Join(projDir, id, "subagents"), subFiles)
				s.index[id] = claudeEntry{path: fpath, mtime: mtime, subs: subs, session: sess}
			}
		}
	}

	out := make([]Session, 0, len(s.index))
	for _, e := range s.index {
		out = append(out, e.session)
	}
	sortSessionsByModified(out)
	return out, nil
}

func isClaudeSubagentFile(name string) bool {
	return strings.HasPrefix(name, "agent-") && strings.HasSuffix(name, ".jsonl")
}

// claudeSubagentStamp identifies the state of a session's subagent
// transcripts, so the session is re-read when one is added or written.
func claudeSubagentStamp(files []os.DirEntry) string {
	var b strings.Builder
	for _, f := range files {
		if f.IsDir() || !isClaudeSubagentFile(f.Name()) {
			continue
		}
		fi, err := f.Info()
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "%s:%d:%d;", f.Name(), fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String()
}

// addSubagents folds the token usage and cost of the session's subagent
// transcripts (Task/Agent tool runs in dir) into sess. Callers hold s.mu.
func (s *ClaudeStore) addSubagents(sess *Session, dir string, files []os.DirEntry) {
	for _, f := range files {
		if f.IsDir() || !isClaudeSubagentFile(f.Name()) {
			continue
		}
		fi, err := f.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(dir, f.Name())
		sub, ok := s.subs[path]
		if !ok || !sub.mtime.Equal(fi.ModTime()) {
			sub = claudeSubagent{mtime: fi.ModTime(), session: s.parseSessionMeta(path, strings.TrimSuffix(f.Name(), ".jsonl"), filepath.Base(filepath.Dir(filepath.Dir(dir))), fi.ModTime())}
			s.subs[path] = sub
		}
		sess.addSessionUsage(sub.session)
	}
}

func (s *ClaudeStore) FilePath(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.index[id]; ok {
		return e.path
	}
	return ""
}

func (s *ClaudeStore) LoadSession(ctx context.Context, id string) ([]Message, error) {
	s.mu.Lock()
	e, ok := s.index[id]
	s.mu.Unlock()
	if !ok {
		return nil, os.ErrNotExist
	}
	return parseClaudeJSONL(e.path)
}

func (s *ClaudeStore) parseSessionMeta(fpath, id, dirName string, mtime time.Time) Session {
	sess := Session{
		Agent:    "claude",
		ID:       id,
		Project:  ClaudeDecodeProject(dirName),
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
	var models []string
	modelSeen := make(map[string]bool)
	var turn claudeTurn
	sidechainKnown := false
	aiTitle := "" // Claude Code's generated title, newest wins
	for scanner.Scan() {
		count++
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(scanner.Bytes(), &raw); err != nil {
			continue
		}
		var typ string
		if err := json.Unmarshal(raw["type"], &typ); err != nil {
			continue
		}
		var ts time.Time
		if tsRaw, ok := raw["timestamp"]; ok {
			if json.Unmarshal(tsRaw, &ts) == nil && !ts.IsZero() {
				if firstTime.IsZero() {
					firstTime = ts
				}
				lastTime = ts
				sess.ActivityTimes = append(sess.ActivityTimes, ts)
			}
		}
		if sc, ok := raw["isSidechain"]; ok && !sidechainKnown {
			// Old Claude versions wrote subagents as top-level agent-*.jsonl
			// files whose records are all sidechain records.
			sidechainKnown = true
			sess.Sidechain = jsonBool(sc)
		}
		if sess.Sidechain && sess.Parent == "" {
			// A subagent's records carry the session ID of its parent.
			var parent string
			if json.Unmarshal(raw["sessionId"], &parent) == nil && parent != id {
				sess.Parent = parent
			}
		}
		if sess.entrypoint == "" {
			if ep, ok := raw["entrypoint"]; ok {
				_ = json.Unmarshal(ep, &sess.entrypoint)
			}
		}
		turn.observe(typ, raw, ts)
		if typ == "user" && sess.Project == ClaudeDecodeProject(dirName) {
			var cwd string
			if cwdRaw, ok := raw["cwd"]; ok {
				json.Unmarshal(cwdRaw, &cwd)
				if cwd != "" {
					sess.Project = cwd
				}
			}
		}
		if typ == "ai-title" {
			var rec struct {
				AITitle string `json:"aiTitle"`
			}
			if json.Unmarshal(scanner.Bytes(), &rec) == nil && rec.AITitle != "" {
				aiTitle = rec.AITitle
			}
		}
		if typ == "user" && sess.Title == "" && !jsonBool(raw["isMeta"]) {
			if text := claudeExtractUserText(raw); text != "" && !claudeWrapperText(text) {
				sess.Title = truncateTitle(text)
			}
		}
		if typ == "assistant" {
			if msgRaw, ok := raw["message"]; ok {
				var msg struct {
					Model string `json:"model"`
					Usage *struct {
						InputTokens         int `json:"input_tokens"`
						OutputTokens        int `json:"output_tokens"`
						CacheReadTokens     int `json:"cache_read_input_tokens"`
						CacheCreationTokens int `json:"cache_creation_input_tokens"`
					} `json:"usage"`
				}
				if json.Unmarshal(msgRaw, &msg) == nil {
					if msg.Model != "" && !modelSeen[msg.Model] {
						modelSeen[msg.Model] = true
						models = append(models, msg.Model)
					}
					if msg.Usage == nil {
						continue
					}
					sess.HasTokens = true
					sess.CacheCreationTokens += msg.Usage.CacheCreationTokens
					sess.InputTokens += msg.Usage.InputTokens
					sess.OutputTokens += msg.Usage.OutputTokens
					sess.CacheReadTokens += msg.Usage.CacheReadTokens
					usage := TokenUsage{
						InputTokens:         msg.Usage.InputTokens,
						OutputTokens:        msg.Usage.OutputTokens,
						CacheCreationTokens: msg.Usage.CacheCreationTokens,
						CacheReadTokens:     msg.Usage.CacheReadTokens,
					}
					var costPtr *float64
					if cost, ok := estimateModelCost(msg.Model, usage); ok {
						sess.HasCost = true
						sess.Cost += cost
						costPtr = &cost
					}
					sess.addUsage("anthropic", msg.Model, &usage, costPtr, false)
				}
			}
		}
	}
	sess.Model = strings.Join(models, ", ")
	if aiTitle != "" {
		sess.Title = truncateTitle(aiTitle)
	}
	sess.Turn = turn.TurnState
	// SDK runs (claude -p, Agent SDK programs) have no one waiting on them.
	if strings.HasPrefix(sess.entrypoint, "sdk") {
		sess.Sidechain = true
	}
	sess.Started = firstTime
	sess.MessageCount = count
	if !firstTime.IsZero() && lastTime.After(firstTime) {
		sess.Duration = lastTime.Sub(firstTime)
	}
	return sess
}

// claudeWrapperText reports whether a user record's text is Claude Code
// plumbing (slash-command echoes, their output, caveats) rather than a prompt.
func claudeWrapperText(text string) bool {
	text = strings.TrimSpace(text)
	for _, prefix := range []string{"<local-command-", "<command-name>", "<command-message>", "<bash-input>", "<bash-stdout>", "<bash-stderr>"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func truncateTitle(text string) string {
	if runes := []rune(text); len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return text
}

func claudeExtractUserText(raw map[string]json.RawMessage) string {
	msgRaw, ok := raw["message"]
	if !ok {
		return ""
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(msgRaw, &msg); err != nil {
		return ""
	}
	var s string
	if err := json.Unmarshal(msg.Content, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(msg.Content, &blocks); err == nil {
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				return b.Text
			}
		}
	}
	return ""
}

func parseClaudeJSONL(fpath string) ([]Message, error) {
	f, err := os.Open(fpath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseClaudeMessages(f)
}

// ParseClaudeMessages parses Claude JSONL messages from r.
func ParseClaudeMessages(r io.Reader) ([]Message, error) {
	var msgs []Message
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1<<20), maxTranscriptLine)
	for scanner.Scan() {
		msgs = append(msgs, ParseClaudeJSONLLine(scanner.Bytes())...)
	}
	return msgs, scanner.Err()
}

// ParseClaudeJSONLLine parses a single raw JSONL line from a Claude session file.
func ParseClaudeJSONLLine(data []byte) []Message {
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	var typ string
	if json.Unmarshal(raw["type"], &typ) != nil {
		return nil
	}
	var ts time.Time
	if tsRaw, ok := raw["timestamp"]; ok {
		json.Unmarshal(tsRaw, &ts)
	}
	switch typ {
	case "user":
		return claudeParseUserMsg(raw, ts)
	case "assistant":
		return claudeParseAssistantMsg(raw, ts)
	}
	return nil
}

func claudeParseUserMsg(raw map[string]json.RawMessage, ts time.Time) []Message {
	msgRaw, ok := raw["message"]
	if !ok {
		return nil
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(msgRaw, &msg); err != nil {
		return nil
	}

	var s string
	if err := json.Unmarshal(msg.Content, &s); err == nil {
		return []Message{{Role: "user", Text: s, Time: ts}}
	}

	var blocks []json.RawMessage
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		return nil
	}

	var out []Message
	for _, b := range blocks {
		var block struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
			IsError   bool            `json:"is_error"`
		}
		if err := json.Unmarshal(b, &block); err != nil {
			continue
		}
		switch block.Type {
		case "text":
			if block.Text != "" {
				out = append(out, Message{Role: "user", Text: block.Text, Time: ts})
			}
		case "tool_result":
			text := toolResultText(block.Content)
			meta := map[string]any{"tool_use_id": block.ToolUseID, "is_error": block.IsError}
			out = append(out, Message{Role: "tool_result", Text: text, Meta: meta, Time: ts})
		}
	}
	return out
}

func claudeParseAssistantMsg(raw map[string]json.RawMessage, ts time.Time) []Message {
	msgRaw, ok := raw["message"]
	if !ok {
		return nil
	}
	var msg struct {
		Model   string            `json:"model"`
		Content []json.RawMessage `json:"content"`
		Usage   *struct {
			InputTokens         int `json:"input_tokens"`
			OutputTokens        int `json:"output_tokens"`
			CacheCreationTokens int `json:"cache_creation_input_tokens"`
			CacheReadTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(msgRaw, &msg); err != nil {
		return nil
	}

	var out []Message
	for _, b := range msg.Content {
		var block struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(b, &block); err != nil {
			continue
		}
		switch block.Type {
		case "text":
			if block.Text != "" {
				out = append(out, Message{Role: "assistant", Text: block.Text, Time: ts})
			}
		case "tool_use":
			inputStr := string(block.Input)
			if len(inputStr) > 200 {
				inputStr = inputStr[:200] + "…"
			}
			meta := map[string]any{"name": block.Name, "id": block.ID, "input": inputStr}
			out = append(out, Message{Role: "tool_call", Text: block.Name, Meta: meta, Time: ts})
		}
	}
	// Attach token usage to the first message of this turn.
	if msg.Usage != nil && len(out) > 0 {
		u := &TokenUsage{
			InputTokens:         msg.Usage.InputTokens,
			OutputTokens:        msg.Usage.OutputTokens,
			CacheCreationTokens: msg.Usage.CacheCreationTokens,
			CacheReadTokens:     msg.Usage.CacheReadTokens,
		}
		idx := 0
		for i := range out {
			if out[i].Role == "assistant" {
				idx = i
				break
			}
		}
		out[idx].Usage = u
		if cost, ok := estimateModelCost(msg.Model, *u); ok {
			out[idx].Cost = &cost
		}
	}
	return out
}

func toolResultText(content json.RawMessage) string {
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(content)
}
