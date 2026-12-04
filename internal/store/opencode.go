package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// OpenCodeStore reads OpenCode's SQLite session database. OpenCode stores
// timestamps as Unix milliseconds and message/part payloads as JSON columns.
type OpenCodeStore struct {
	dbPath string
	mu     sync.Mutex
	// cached is the last listing, valid while the database files' stamp is
	// unchanged; re-reading every message is the expensive part of a listing.
	cached []Session
	stamp  openCodeStamp
}

// openCodeStamp identifies a version of the database by the size and mtime
// of the main file and its write-ahead log, where live writes land first.
type openCodeStamp struct {
	dbSize, walSize int64
	dbTime, walTime int64 // UnixNano
}

func (s *OpenCodeStore) currentStamp() (openCodeStamp, error) {
	fi, err := os.Stat(s.dbPath)
	if err != nil {
		return openCodeStamp{}, err
	}
	st := openCodeStamp{dbSize: fi.Size(), dbTime: fi.ModTime().UnixNano()}
	if wal, err := os.Stat(s.dbPath + "-wal"); err == nil {
		st.walSize, st.walTime = wal.Size(), wal.ModTime().UnixNano()
	}
	return st, nil
}

// NewOpenCodeStore creates a store rooted at OpenCode's data directory (the
// directory containing opencode.db).
func NewOpenCodeStore(root string) *OpenCodeStore {
	return &OpenCodeStore{
		dbPath: filepath.Join(root, "opencode.db"),
	}
}

func (s *OpenCodeStore) Agent() string { return "opencode" }

func (s *OpenCodeStore) open() (*sql.DB, error) {
	if _, err := os.Stat(s.dbPath); err != nil {
		return nil, err
	}
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(s.dbPath)}
	q := u.Query()
	q.Set("mode", "ro")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	// A single read connection avoids holding several snapshots of a live WAL.
	db.SetMaxOpenConns(1)
	return db, nil
}

func (s *OpenCodeStore) ListSessions(ctx context.Context) ([]Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stamp, err := s.currentStamp()
	if os.IsNotExist(err) {
		s.cached = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if s.cached != nil && stamp == s.stamp {
		return append([]Session(nil), s.cached...), nil
	}
	out, err := s.readSessions(ctx)
	if err != nil {
		return nil, err
	}
	s.cached, s.stamp = out, stamp
	return append([]Session(nil), out...), nil
}

// readSessions lists every session and aggregates its messages.
func (s *OpenCodeStore) readSessions(ctx context.Context) ([]Session, error) {
	db, err := s.open()
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// parent_id marks subagent sessions; old databases have no such column.
	parentCol := "''"
	if hasColumn(ctx, db, "session", "parent_id") {
		parentCol = "COALESCE(parent_id, '')"
	}
	rows, err := db.QueryContext(ctx, `
		SELECT id, directory, title, time_created, time_updated, `+parentCol+`
		FROM session`)
	if err != nil {
		return nil, fmt.Errorf("read OpenCode sessions: %w", err)
	}

	index := make(map[string]Session)
	parents := make(map[string]string)
	models := make(map[string][]string)
	modelSeen := make(map[string]map[string]bool)
	for rows.Next() {
		var id, project, title, parent string
		var created, updated int64
		if err := rows.Scan(&id, &project, &title, &created, &updated, &parent); err != nil {
			rows.Close()
			return nil, err
		}
		sess := Session{
			Agent:     "opencode",
			ID:        id,
			Project:   project,
			Title:     title,
			Started:   unixMilli(created),
			Modified:  unixMilli(updated),
			Sidechain: parent != "",
			Parent:    parent,
		}
		index[id] = sess
		if parent != "" {
			parents[id] = parent
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	messageRows, err := db.QueryContext(ctx, `
		SELECT session_id, time_created, time_updated, data
		FROM message
		ORDER BY session_id, time_created, id`)
	if err != nil {
		return nil, fmt.Errorf("read OpenCode messages: %w", err)
	}
	for messageRows.Next() {
		var sessionID, raw string
		var created, updated int64
		if err := messageRows.Scan(&sessionID, &created, &updated, &raw); err != nil {
			messageRows.Close()
			return nil, err
		}
		sess, ok := index[sessionID]
		if !ok {
			continue
		}
		var data openCodeMessageData
		_ = json.Unmarshal([]byte(raw), &data)

		sess.MessageCount++
		createdAt := firstTime(unixMilli(data.Time.Created), unixMilli(created))
		completedAt := firstTime(unixMilli(data.Time.Completed), unixMilli(updated))
		if !createdAt.IsZero() {
			sess.ActivityTimes = append(sess.ActivityTimes, createdAt)
		}
		if !completedAt.IsZero() && !completedAt.Equal(createdAt) {
			sess.ActivityTimes = append(sess.ActivityTimes, completedAt)
		}
		openCodeTurn(&sess.Turn, data, createdAt, completedAt)
		if data.Tokens != nil {
			sess.HasTokens = true
			sess.InputTokens += data.Tokens.Input
			sess.OutputTokens += data.Tokens.Output
			sess.CacheReadTokens += data.Tokens.Cache.Read
			sess.CacheCreationTokens += data.Tokens.Cache.Write
		}
		if data.Cost != nil {
			sess.HasCost = true
			sess.Cost += *data.Cost
		}
		if data.Tokens != nil || data.Cost != nil {
			var usage *TokenUsage
			if data.Tokens != nil {
				usage = &TokenUsage{
					InputTokens:         data.Tokens.Input,
					OutputTokens:        data.Tokens.Output,
					CacheReadTokens:     data.Tokens.Cache.Read,
					CacheCreationTokens: data.Tokens.Cache.Write,
				}
			}
			provider, modelID := data.providerModel()
			sess.addUsage(provider, modelID, usage, data.Cost, false)
		}
		model := data.model()
		if model != "" {
			if modelSeen[sessionID] == nil {
				modelSeen[sessionID] = make(map[string]bool)
			}
			if !modelSeen[sessionID][model] {
				modelSeen[sessionID][model] = true
				models[sessionID] = append(models[sessionID], model)
			}
		}
		index[sessionID] = sess
	}
	if err := messageRows.Close(); err != nil {
		return nil, err
	}
	if err := messageRows.Err(); err != nil {
		return nil, err
	}

	out := make([]Session, 0, len(index))
	for id, sess := range index {
		sess.Model = strings.Join(models[id], ", ")
		if len(sess.ActivityTimes) > 0 {
			first, last := sess.ActivityTimes[0], sess.ActivityTimes[0]
			for _, at := range sess.ActivityTimes[1:] {
				if at.Before(first) {
					first = at
				}
				if at.After(last) {
					last = at
				}
			}
			if sess.Started.IsZero() {
				sess.Started = first
			}
			if last.After(first) {
				sess.Duration = last.Sub(first)
			}
		}
		index[id] = sess
	}
	// A parent waits on its running subagents.
	for id, parent := range parents {
		child := index[id]
		p, ok := index[parent]
		if ok && child.Turn.State == StateWorking && child.Turn.LastActivity.After(p.Turn.SubagentActivity) {
			p.Turn.SubagentActivity = child.Turn.LastActivity
			index[parent] = p
		}
	}
	for _, sess := range index {
		out = append(out, sess)
	}
	sortSessionsByModified(out)
	return out, nil
}

// hasColumn reports whether table has column.
func hasColumn(ctx context.Context, db *sql.DB, table, column string) bool {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil && name == column {
			return true
		}
	}
	return false
}

// OpenCode sessions are rows in a shared database rather than independently
// tail-able transcript files, so FilePath intentionally returns no path.
func (s *OpenCodeStore) FilePath(string) string { return "" }

func (s *OpenCodeStore) LoadSession(ctx context.Context, id string) ([]Message, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var exists int
	if err := db.QueryRowContext(ctx, `SELECT 1 FROM session WHERE id = ?`, id).Scan(&exists); err != nil {
		if err == sql.ErrNoRows {
			return nil, os.ErrNotExist
		}
		return nil, err
	}

	rows, err := db.QueryContext(ctx, `
		SELECT m.id, m.time_created, m.data, p.data
		FROM message AS m
		LEFT JOIN part AS p ON p.message_id = m.id
		WHERE m.session_id = ?
		ORDER BY m.time_created, m.id, p.time_created, p.id`, id)
	if err != nil {
		return nil, fmt.Errorf("read OpenCode transcript: %w", err)
	}
	defer rows.Close()

	var out []Message
	usageAttached := make(map[string]bool)
	costAttached := make(map[string]bool)
	for rows.Next() {
		var messageID, messageRaw string
		var created int64
		var partRaw sql.NullString
		if err := rows.Scan(&messageID, &created, &messageRaw, &partRaw); err != nil {
			return nil, err
		}
		if !partRaw.Valid {
			continue
		}
		var info openCodeMessageData
		if json.Unmarshal([]byte(messageRaw), &info) != nil {
			continue
		}
		fallback := firstTime(unixMilli(info.Time.Created), unixMilli(created))
		parsed := parseOpenCodePart([]byte(partRaw.String), info.Role, fallback)
		if len(parsed) == 0 {
			continue
		}
		if info.Tokens != nil && !usageAttached[messageID] {
			parsed[0].Usage = &TokenUsage{
				InputTokens:         info.Tokens.Input,
				OutputTokens:        info.Tokens.Output,
				CacheCreationTokens: info.Tokens.Cache.Write,
				CacheReadTokens:     info.Tokens.Cache.Read,
			}
			usageAttached[messageID] = true
		}
		if info.Cost != nil && !costAttached[messageID] {
			parsed[0].Cost = info.Cost
			costAttached[messageID] = true
		}
		out = append(out, parsed...)
	}
	return out, rows.Err()
}

type openCodeMessageData struct {
	Role       string   `json:"role"`
	Finish     string   `json:"finish"`
	ModelID    string   `json:"modelID"`
	ProviderID string   `json:"providerID"`
	Cost       *float64 `json:"cost"`
	Model      struct {
		ModelID    string `json:"modelID"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
	Time struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Tokens *struct {
		Input  int `json:"input"`
		Output int `json:"output"`
		Cache  struct {
			Read  int `json:"read"`
			Write int `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
}

func (d openCodeMessageData) providerModel() (string, string) {
	if d.ModelID == "" {
		return d.Model.ProviderID, d.Model.ModelID
	}
	return d.ProviderID, d.ModelID
}

func (d openCodeMessageData) model() string {
	provider, model := d.providerModel()
	if provider == "" {
		return model
	}
	if model == "" {
		return provider
	}
	return provider + "/" + model
}

func parseOpenCodePart(raw []byte, role string, fallback time.Time) []Message {
	var part struct {
		Type   string           `json:"type"`
		Text   string           `json:"text"`
		Tool   string           `json:"tool"`
		CallID string           `json:"callID"`
		Time   openCodePartTime `json:"time"`
		State  struct {
			Status string           `json:"status"`
			Input  json.RawMessage  `json:"input"`
			Output json.RawMessage  `json:"output"`
			Error  json.RawMessage  `json:"error"`
			Time   openCodePartTime `json:"time"`
		} `json:"state"`
	}
	if json.Unmarshal(raw, &part) != nil {
		return nil
	}
	switch part.Type {
	case "text":
		if part.Text == "" || (role != "user" && role != "assistant") {
			return nil
		}
		return []Message{{Role: role, Text: part.Text, Time: firstTime(unixMilli(part.Time.Start), fallback)}}
	case "tool":
		started := firstTime(unixMilli(part.State.Time.Start), fallback)
		input := compactJSON(part.State.Input)
		call := Message{
			Role: "tool_call",
			Text: part.Tool,
			Meta: map[string]any{"name": part.Tool, "call_id": part.CallID, "input": input},
			Time: started,
		}
		if part.State.Status != "completed" && part.State.Status != "error" {
			return []Message{call}
		}
		isError := part.State.Status == "error"
		resultRaw := part.State.Output
		if isError {
			resultRaw = part.State.Error
		}
		result := Message{
			Role: "tool_result",
			Text: openCodeRawText(resultRaw),
			Meta: map[string]any{"call_id": part.CallID, "is_error": isError},
			Time: firstTime(unixMilli(part.State.Time.End), started),
		}
		return []Message{call, result}
	}
	return nil
}

type openCodePartTime struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

func unixMilli(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func firstTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value
		}
	}
	return time.Time{}
}

func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return string(raw)
	}
	text := string(data)
	if len(text) > 200 {
		text = text[:200] + "…"
	}
	return text
}

func openCodeRawText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var value any
	if json.Unmarshal(raw, &value) == nil {
		if data, err := json.MarshalIndent(value, "", "  "); err == nil {
			return string(data)
		}
	}
	return strings.TrimSpace(string(raw))
}
