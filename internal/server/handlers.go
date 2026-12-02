package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"stream-agents/internal/render"
	"stream-agents/internal/store"
)

var homeDir, _ = os.UserHomeDir()

func shortPath(path string) string {
	if homeDir != "" && strings.HasPrefix(path, homeDir+"/") {
		return "~/" + path[len(homeDir)+1:]
	}
	return path
}

var knownModelProviderPrefixes = []string{
	"openrouter/",
	"github-copilot/",
	"github-models/",
	"opencode/",
	"anthropic/",
	"openai/",
	"google/",
	"amazon-bedrock/",
	"azure/",
	"vertexai/",
	"gitlab/",
}

// shortModels removes a known OpenCode provider ID while preserving any vendor
// namespace that is part of the model ID itself (for example moonshotai/kimi).
func shortModels(models string) string {
	parts := strings.Split(models, ", ")
	for i, model := range parts {
		for _, prefix := range knownModelProviderPrefixes {
			if strings.HasPrefix(model, prefix) {
				parts[i] = strings.TrimPrefix(model, prefix)
				break
			}
		}
	}
	return strings.Join(parts, ", ")
}

var funcMap = template.FuncMap{
	"shortPath":    shortPath,
	"fmtTokens":    fmtTokens,
	"fmtCost":      fmtCost,
	"fmtDuration":  func(d time.Duration) string { return formatDuration(d) },
	"isHot":        func(t time.Time) bool { return time.Since(t) < 10*time.Minute },
	"isStreamable": func(agent string) bool { return agent == "claude" || agent == "codex" },
	"shortModels":  shortModels,
}

var (
	listTmpl       = template.Must(template.New("").Funcs(funcMap).ParseFS(tmplFS, "templates/layout.html", "templates/list.html"))
	sessionTmpl    = template.Must(template.New("").Funcs(funcMap).ParseFS(tmplFS, "templates/layout.html", "templates/session.html", "templates/view_item.html"))
	streamItemTmpl = template.Must(template.New("view-item").Funcs(funcMap).ParseFS(tmplFS, "templates/view_item.html"))
)

type handlers struct {
	idx *store.Index
}

type listData struct {
	IdleCutoff    string
	PageTitle     string
	Sessions      []store.Session
	Projects      []string
	AgentFilter   string
	ProjectFilter string
	DateFilter    string
}

// URL builds a "/" URL preserving the current filters, with optional overrides
// passed as alternating key/value strings ("agent","claude","date","yesterday"...).
// Empty values remove the param. "today" is the default for date and is omitted
// to keep bare URLs clean.
func (d listData) URL(kvs ...string) string {
	params := map[string]string{
		"agent":   d.AgentFilter,
		"project": d.ProjectFilter,
		"date":    d.DateFilter,
	}
	for i := 0; i+1 < len(kvs); i += 2 {
		params[kvs[i]] = kvs[i+1]
	}
	v := url.Values{}
	if params["agent"] != "" {
		v.Set("agent", params["agent"])
	}
	if params["project"] != "" {
		v.Set("project", params["project"])
	}
	if params["date"] != "" && params["date"] != "today" {
		v.Set("date", params["date"])
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

func filterByDate(sessions []store.Session, dateFilter string) []store.Session {
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var from, to time.Time
	switch dateFilter {
	case "today":
		from = today
	case "yesterday":
		from = today.AddDate(0, 0, -1)
		to = today
	case "week":
		from = today.AddDate(0, 0, -6)
	default: // "all" or unrecognised
		return sessions
	}
	out := sessions[:0]
	for _, s := range sessions {
		if !from.IsZero() && s.Modified.Before(from) {
			continue
		}
		if !to.IsZero() && !s.Modified.Before(to) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func (h *handlers) handleList(w http.ResponseWriter, r *http.Request) {
	// The "/" pattern is a catch-all; only serve the list at the root.
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	agentFilter := r.URL.Query().Get("agent")
	projectFilter := r.URL.Query().Get("project")
	dateFilter := r.URL.Query().Get("date")
	if dateFilter == "" {
		dateFilter = "today"
	}

	sessions, err := h.idx.ListAll(r.Context(), agentFilter, projectFilter)
	if err != nil {
		http.Error(w, "failed to list sessions: "+err.Error(), 500)
		return
	}
	sessions = filterByDate(sessions, dateFilter)

	data := listData{
		PageTitle:     "Sessions — stream-agents",
		IdleCutoff:    h.idx.IdleCutoff.String(),
		Sessions:      sessions,
		Projects:      h.idx.Projects(),
		AgentFilter:   agentFilter,
		ProjectFilter: projectFilter,
		DateFilter:    dateFilter,
	}
	if err := listTmpl.ExecuteTemplate(w, "list.html", data); err != nil {
		http.Error(w, err.Error(), 500)
	}
}

// toolPair is a fused tool_call + tool_result pair.
type toolPair struct {
	Name         string
	Index        int           // 1-based per-name occurrence
	InputJSON    string        // truncated input from Meta["input"]
	InputPreview string        // 1-line summary for the chip header
	Output       template.HTML // tool_result content
	OutputPre    bool          // true → wrap in <pre>, false → rendered markdown div
	IsError      bool
	Pending      bool // no matching result seen yet
	AnchorID     string
	TimeLabel    string // elapsed from session start, e.g. "+1m 23s"
	ExecLabel    string // tool execution duration, e.g. "0.3s"
	callTime     time.Time
}

// viewItem is one renderable unit in the session transcript.
type viewItem struct {
	Kind            string        // "text" | "tool"
	Role            string        // "user" | "assistant" | "system" (when Kind=="text")
	Body            template.HTML // rendered body (markdown HTML or escaped text)
	TurnID          string        // anchor id set on user-turn messages for the TOC
	Collapsible     bool          // skill payload user messages
	CollapseSummary string
	TimeLabel       string    // elapsed from session start, e.g. "+1m 23s"
	Tool            *toolPair // non-nil when Kind=="tool"
}

// turn is one entry in the side TOC.
type turn struct {
	Index    int
	Title    string
	AnchorID string
}

// toolNameCount is one entry in the toolbar tool-filter dropdown.
type toolNameCount struct {
	Name  string
	Count int
}

// skillSummary returns a non-empty label if text looks like a loaded skill payload.
// Claude injects skill content as user messages starting with "Base directory for this skill:".
func skillSummary(text string) string {
	const prefix = "Base directory for this skill:"
	if !strings.HasPrefix(text, prefix) {
		return ""
	}
	line := strings.SplitN(text, "\n", 2)[0]
	path := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	name := filepath.Base(path)
	return "📦 skill: " + name
}

// toolInputPreview returns a short one-line description of tool arguments.
func toolInputPreview(name, inputJSON string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(inputJSON), &m); err != nil {
		return truncate(strings.ReplaceAll(inputJSON, "\n", " "), 80)
	}
	switch name {
	case "Bash", "exec_command":
		switch v := m["command"].(type) {
		case string:
			return truncate(v, 80)
		case []any:
			parts := make([]string, len(v))
			for i, p := range v {
				parts[i] = fmt.Sprint(p)
			}
			return truncate(strings.Join(parts, " "), 80)
		}
	case "Read", "Edit", "Write", "MultiEdit":
		if fp, ok := m["file_path"].(string); ok {
			runes := []rune(fp)
			if len(runes) > 80 {
				return "…" + string(runes[len(runes)-79:])
			}
			return fp
		}
	}
	return truncate(strings.ReplaceAll(inputJSON, "\n", " "), 80)
}

// looksLikeMarkdown returns true if text contains common markdown constructs.
// Used to decide whether to render tool output as markdown or raw <pre>.
func looksLikeMarkdown(s string) bool {
	for _, line := range strings.SplitN(s, "\n", 20) {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") ||
			strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") || strings.HasPrefix(t, "+ ") ||
			strings.HasPrefix(t, "```") ||
			(len(t) > 2 && t[0] >= '1' && t[0] <= '9' && t[1] == '.') {
			return true
		}
	}
	return strings.Contains(s, "**") || strings.Contains(s, "__")
}

func renderToolOutput(text string) (template.HTML, bool) {
	if looksLikeMarkdown(text) {
		return render.RenderMarkdown(text), false
	}
	return template.HTML(html.EscapeString(text)), true
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) > max {
		return string(runes[:max]) + "…"
	}
	return s
}

type sessionStats struct {
	Duration        string // e.g. "23m 45s"
	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
	HasTokens       bool
	Cost            float64
	Billed          float64
	HasCost         bool
}

type sessionData struct {
	PageTitle    string
	Session      store.Session
	Items        []viewItem
	Turns        []turn
	ToolNames    []toolNameCount
	Stats        sessionStats
	StreamOffset int64 // file size at render time; non-zero only for hot sessions
	HotSessions  []hotSession
}

// hotSession is a slim entry for the Active panel.
type hotSession struct {
	Agent   string `json:"agent"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Project string `json:"project"`
}

const hotPanelLimit = 8

// buildHotSessions filters sessions modified within the hot window, optionally
// excluding the current session, and caps the result. Input must be sorted by
// Modified desc.
func buildHotSessions(sessions []store.Session, excludeAgent, excludeID string, limit int) []hotSession {
	out := make([]hotSession, 0, limit)
	for _, s := range sessions {
		if time.Since(s.Modified) >= 10*time.Minute {
			continue
		}
		if s.Agent == excludeAgent && s.ID == excludeID {
			continue
		}
		out = append(out, hotSession{Agent: s.Agent, ID: s.ID, Title: s.Title, Project: s.Project})
		if len(out) >= limit {
			break
		}
	}
	return out
}

func renderItem(item viewItem) string {
	var buf strings.Builder
	_ = streamItemTmpl.ExecuteTemplate(&buf, "view-item", item)
	return buf.String()
}

func formatElapsed(d time.Duration) string {
	s := int(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("+%ds", s)
	}
	m := s / 60
	s = s % 60
	if m < 60 {
		return fmt.Sprintf("+%dm %ds", m, s)
	}
	return fmt.Sprintf("+%dh %dm", m/60, m%60)
}

func formatDuration(d time.Duration) string {
	s := int(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	m := s / 60
	s = s % 60
	if m < 60 {
		return fmt.Sprintf("%dm %ds", m, s)
	}
	if m >= 24*60 {
		return fmt.Sprintf("%dd %dh", m/(24*60), (m/60)%24)
	}
	return fmt.Sprintf("%dh %dm", m/60, m%60)
}

func formatExec(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func fmtTokens(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fK", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

func fmtCost(cost float64) string {
	if cost > 0 && cost < 1 {
		return fmt.Sprintf("$%.4f", cost)
	}
	return fmt.Sprintf("$%.2f", cost)
}

// buildViewItems converts a flat message list into renderable view items,
// fusing each tool_call with its matching tool_result into a single toolPair.
func buildViewItems(msgs []store.Message) (items []viewItem, turns []turn, toolNames []toolNameCount, stats sessionStats) {
	nameCounts := map[string]int{}
	pendingByID := map[string]int{} // callID -> index in items
	toolCountMap := map[string]int{}
	turnIndex := 0

	// Find session start time (first non-zero timestamp).
	var startTime, lastTime time.Time
	for _, m := range msgs {
		if !m.Time.IsZero() {
			if startTime.IsZero() {
				startTime = m.Time
			}
			lastTime = m.Time
		}
	}
	if !startTime.IsZero() && lastTime.After(startTime) {
		stats.Duration = formatDuration(lastTime.Sub(startTime))
	}

	elapsed := func(t time.Time) string {
		if t.IsZero() || startTime.IsZero() {
			return ""
		}
		return formatElapsed(t.Sub(startTime))
	}

	for _, m := range msgs {
		if m.Usage != nil {
			stats.InputTokens += m.Usage.InputTokens
			stats.OutputTokens += m.Usage.OutputTokens
			stats.CacheReadTokens += m.Usage.CacheReadTokens
			stats.HasTokens = true
		}
		if m.Cost != nil {
			stats.Cost += *m.Cost
			stats.HasCost = true
		}
		switch m.Role {
		case "tool_call":
			name, _ := m.Meta["name"].(string)
			nameCounts[name]++
			toolCountMap[name]++
			inputJSON, _ := m.Meta["input"].(string)

			callID, _ := m.Meta["id"].(string)
			if callID == "" {
				callID, _ = m.Meta["call_id"].(string)
			}
			anchorID := "tool-" + callID
			if callID == "" {
				anchorID = fmt.Sprintf("tool-%s-%d", name, nameCounts[name])
			}

			pair := &toolPair{
				Name:         name,
				Index:        nameCounts[name],
				InputJSON:    inputJSON,
				InputPreview: toolInputPreview(name, inputJSON),
				Pending:      true,
				AnchorID:     anchorID,
				TimeLabel:    elapsed(m.Time),
				callTime:     m.Time,
			}
			if callID != "" {
				pendingByID[callID] = len(items)
			}
			items = append(items, viewItem{Kind: "tool", Tool: pair})

		case "tool_result":
			resultID, _ := m.Meta["tool_use_id"].(string)
			if resultID == "" {
				resultID, _ = m.Meta["call_id"].(string)
			}
			isError, _ := m.Meta["is_error"].(bool)

			if resultID != "" {
				if idx, found := pendingByID[resultID]; found {
					out, pre := renderToolOutput(m.Text)
					items[idx].Tool.Output = out
					items[idx].Tool.OutputPre = pre
					items[idx].Tool.IsError = isError
					items[idx].Tool.Pending = false
					if !items[idx].Tool.callTime.IsZero() && !m.Time.IsZero() {
						items[idx].Tool.ExecLabel = formatExec(m.Time.Sub(items[idx].Tool.callTime))
					}
					delete(pendingByID, resultID)
					continue
				}
			}
			// Orphan result: no matching call found.
			out, pre := renderToolOutput(m.Text)
			items = append(items, viewItem{
				Kind: "tool",
				Tool: &toolPair{Output: out, OutputPre: pre, IsError: isError, TimeLabel: elapsed(m.Time)},
			})

		case "user":
			vi := viewItem{Kind: "text", Role: "user", Body: render.RenderMarkdown(m.Text), TimeLabel: elapsed(m.Time)}
			if summary := skillSummary(m.Text); summary != "" {
				vi.Collapsible = true
				vi.CollapseSummary = summary
			} else {
				turnIndex++
				vi.TurnID = fmt.Sprintf("turn-%d", turnIndex)
				title := strings.SplitN(m.Text, "\n", 2)[0]
				runes := []rune(title)
				if len(runes) > 60 {
					title = string(runes[:60]) + "…"
				}
				turns = append(turns, turn{Index: turnIndex, Title: title, AnchorID: vi.TurnID})
			}
			items = append(items, vi)

		case "assistant":
			vi := viewItem{
				Kind:      "text",
				Role:      "assistant",
				Body:      render.RenderMarkdown(m.Text),
				TimeLabel: elapsed(m.Time),
			}
			items = append(items, vi)

		case "system":
			items = append(items, viewItem{
				Kind: "text",
				Role: "system",
				Body: template.HTML(html.EscapeString(m.Text)),
			})
		}
	}

	// Build sorted tool name counts for the filter dropdown.
	type kv struct {
		k string
		v int
	}
	var kvs []kv
	for k, v := range toolCountMap {
		kvs = append(kvs, kv{k, v})
	}
	sort.Slice(kvs, func(i, j int) bool { return kvs[i].k < kvs[j].k })
	toolNames = make([]toolNameCount, len(kvs))
	for i, e := range kvs {
		toolNames[i] = toolNameCount{Name: e.k, Count: e.v}
	}
	return
}

func (h *handlers) handleSession(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	id := r.PathValue("id")

	// Reject IDs that look like path traversal.
	if strings.Contains(id, "/") || strings.Contains(id, "..") || strings.Contains(id, "\x00") {
		http.NotFound(w, r)
		return
	}
	// Validate agent is a known value.
	if agent != "claude" && agent != "codex" && agent != "opencode" {
		http.NotFound(w, r)
		return
	}

	// Ensure the store index is populated before looking up the file path.
	// Pull all sessions across agents so the Active panel can show cross-agent hot work.
	allSessions, err := h.idx.ListAll(r.Context(), "", "")
	if err != nil {
		http.Error(w, "failed to list sessions: "+err.Error(), 500)
		return
	}

	var sess store.Session
	for _, s := range allSessions {
		if s.Agent == agent && s.ID == id {
			sess = s
			break
		}
	}
	if sess.ID == "" {
		http.NotFound(w, r)
		return
	}

	fpath := h.idx.FilePath(agent, id)
	if fpath != "" {
		resolved, err := filepath.EvalSymlinks(fpath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_ = resolved
	}

	msgs, err := h.idx.LoadSession(r.Context(), agent, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	items, turns, toolNames, stats := buildViewItems(msgs)
	// The index bills each usage at its provider's multiplier.
	stats.Billed = stats.Cost * h.idx.CostMultiplier(agent)
	if sess.HasCost {
		stats.HasCost = true
		stats.Cost = sess.Cost
		stats.Billed = sess.Billed
	}

	var streamOffset int64
	if fpath != "" && time.Since(sess.Modified) < 10*time.Minute {
		if fi, err := os.Stat(fpath); err == nil {
			streamOffset = fi.Size()
		}
	}

	title := sess.Title
	if title == "" {
		title = sess.ID
	}
	data := sessionData{
		PageTitle:    title + " — stream-agents",
		Session:      sess,
		Items:        items,
		Turns:        turns,
		ToolNames:    toolNames,
		Stats:        stats,
		StreamOffset: streamOffset,
		HotSessions:  buildHotSessions(allSessions, agent, id, hotPanelLimit),
	}
	if err := sessionTmpl.ExecuteTemplate(w, "session.html", data); err != nil {
		http.Error(w, err.Error(), 500)
	}
}

func (h *handlers) handleHotJSON(w http.ResponseWriter, r *http.Request) {
	sessions, err := h.idx.ListAll(r.Context(), "", "")
	if err != nil {
		http.Error(w, "failed to list sessions: "+err.Error(), 500)
		return
	}
	hot := buildHotSessions(sessions, "", "", hotPanelLimit+1) // +1 so client can drop current and still fill
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(hot)
}

// /notify polling: how often tracked files are checked for growth, how often
// stores are re-listed for newly active sessions, and the keepalive period on
// an otherwise silent stream.
const (
	notifyPollInterval      = time.Second
	notifyRescanInterval    = 5 * time.Second
	notifyKeepaliveInterval = 15 * time.Second
)

func (h *handlers) handleNotify(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}

	type trackedFile struct {
		sess store.Session
		path string
		size int64
	}
	tracked := map[string]trackedFile{} // key: "agent:id"

	addHotSessions := func() {
		sessions, err := h.idx.ListAll(r.Context(), "", "")
		if err != nil {
			return
		}
		for _, s := range sessions {
			if time.Since(s.Modified) >= 10*time.Minute {
				continue
			}
			key := s.Agent + ":" + s.ID
			if _, seen := tracked[key]; seen {
				continue
			}
			fpath := h.idx.FilePath(s.Agent, s.ID)
			if fpath == "" {
				continue
			}
			fi, err := os.Stat(fpath)
			if err != nil {
				continue
			}
			tracked[key] = trackedFile{sess: s, path: fpath, size: fi.Size()}
		}
	}

	addHotSessions()

	// Growth of tracked files is a cheap stat each; finding newly hot
	// sessions lists every store, so it runs less often.
	ticker := time.NewTicker(notifyPollInterval)
	defer ticker.Stop()
	lastRescan, lastWrite := time.Now(), time.Now()

	for {
		select {
		case <-r.Context().Done():
			return
		case now := <-ticker.C:
			if now.Sub(lastRescan) >= notifyRescanInterval {
				addHotSessions()
				lastRescan = now
			}

			anyChange := false
			for key, tf := range tracked {
				fi, err := os.Stat(tf.path)
				if err != nil || fi.Size() <= tf.size {
					continue
				}
				payload, _ := json.Marshal(map[string]string{
					"agent":   tf.sess.Agent,
					"id":      tf.sess.ID,
					"title":   tf.sess.Title,
					"project": tf.sess.Project,
				})
				fmt.Fprintf(w, "event: session-updated\ndata: %s\n\n", string(payload))
				flusher.Flush()
				tf.size = fi.Size()
				tracked[key] = tf
				anyChange = true
			}
			if anyChange {
				lastWrite = now
			} else if now.Sub(lastWrite) >= notifyKeepaliveInterval {
				fmt.Fprintf(w, ": keepalive\n\n")
				flusher.Flush()
				lastWrite = now
			}
		}
	}
}

func (h *handlers) handleStream(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	id := r.PathValue("id")

	if strings.Contains(id, "/") || strings.Contains(id, "..") || strings.Contains(id, "\x00") {
		http.NotFound(w, r)
		return
	}
	if agent != "claude" && agent != "codex" {
		http.NotFound(w, r)
		return
	}

	if _, err := h.idx.ListAll(r.Context(), agent, ""); err != nil {
		http.Error(w, "failed to list sessions: "+err.Error(), 500)
		return
	}
	fpath := h.idx.FilePath(agent, id)
	if fpath == "" {
		http.NotFound(w, r)
		return
	}

	startOffset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}

	parseLine := store.ParseClaudeJSONLLine
	if agent == "codex" {
		parseLine = store.ParseCodexJSONLLine
	}

	// Get session start time for elapsed labels.
	var startTime time.Time
	if tmp, err := os.Open(fpath); err == nil {
		sc := bufio.NewScanner(tmp)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var line struct {
				Timestamp time.Time `json:"timestamp"`
			}
			if json.Unmarshal(sc.Bytes(), &line) == nil && !line.Timestamp.IsZero() {
				startTime = line.Timestamp
				break
			}
		}
		tmp.Close()
	}

	elapsed := func(t time.Time) string {
		if t.IsZero() || startTime.IsZero() {
			return ""
		}
		return formatElapsed(t.Sub(startTime))
	}

	var accumInput, accumOutput, accumCache int

	// Replay lines before startOffset to reconstruct pending tool_call state.
	pendingByID := map[string]*toolPair{} // callID → toolPair from initial render
	nameCounts := map[string]int{}
	if startOffset > 0 {
		if tmp, err := os.Open(fpath); err == nil {
			sc := bufio.NewScanner(io.LimitReader(tmp, startOffset))
			sc.Buffer(make([]byte, 4<<20), 4<<20)
			for sc.Scan() {
				for _, m := range parseLine(sc.Bytes()) {
					switch m.Role {
					case "tool_call":
						name, _ := m.Meta["name"].(string)
						nameCounts[name]++
						inputJSON, _ := m.Meta["input"].(string)
						callID, _ := m.Meta["id"].(string)
						if callID == "" {
							callID, _ = m.Meta["call_id"].(string)
						}
						if callID == "" {
							break
						}
						anchorID := "tool-" + callID
						pendingByID[callID] = &toolPair{
							Name:         name,
							Index:        nameCounts[name],
							InputJSON:    inputJSON,
							InputPreview: toolInputPreview(name, inputJSON),
							AnchorID:     anchorID,
							TimeLabel:    elapsed(m.Time),
							callTime:     m.Time,
						}
					case "tool_result":
						resultID, _ := m.Meta["tool_use_id"].(string)
						if resultID == "" {
							resultID, _ = m.Meta["call_id"].(string)
						}
						delete(pendingByID, resultID)
					case "assistant":
						if m.Usage != nil {
							accumInput += m.Usage.InputTokens
							accumOutput += m.Usage.OutputTokens
							accumCache += m.Usage.CacheReadTokens
						}
					}
				}
			}
			tmp.Close()
		}
	}

	// Streaming state for new messages arriving after startOffset.
	newNameCounts := map[string]int{}
	newPendingByID := map[string]int{} // callID → index in newItems
	var newItems []viewItem

	sendSSE := func(event, data string) {
		fmt.Fprintf(w, "event: %s\n", event)
		for _, line := range strings.Split(data, "\n") {
			fmt.Fprintf(w, "data: %s\n", line)
		}
		fmt.Fprintf(w, "\n")
		flusher.Flush()
	}

	processMsg := func(m store.Message) {
		switch m.Role {
		case "tool_call":
			name, _ := m.Meta["name"].(string)
			nameCounts[name]++
			newNameCounts[name]++
			inputJSON, _ := m.Meta["input"].(string)
			callID, _ := m.Meta["id"].(string)
			if callID == "" {
				callID, _ = m.Meta["call_id"].(string)
			}
			anchorID := "tool-" + callID
			if callID == "" {
				anchorID = fmt.Sprintf("tool-%s-%d", name, nameCounts[name])
			}
			pair := &toolPair{
				Name:         name,
				Index:        nameCounts[name],
				InputJSON:    inputJSON,
				InputPreview: toolInputPreview(name, inputJSON),
				Pending:      true,
				AnchorID:     anchorID,
				TimeLabel:    elapsed(m.Time),
				callTime:     m.Time,
			}
			if callID != "" {
				newPendingByID[callID] = len(newItems)
			}
			item := viewItem{Kind: "tool", Tool: pair}
			newItems = append(newItems, item)
			sendSSE("append", renderItem(item))

		case "tool_result":
			resultID, _ := m.Meta["tool_use_id"].(string)
			if resultID == "" {
				resultID, _ = m.Meta["call_id"].(string)
			}
			isError, _ := m.Meta["is_error"].(bool)
			out, pre := renderToolOutput(m.Text)

			// Result for a tool_call from the initial page render.
			if pair, found := pendingByID[resultID]; found {
				pair.Output = out
				pair.OutputPre = pre
				pair.IsError = isError
				pair.Pending = false
				if !pair.callTime.IsZero() && !m.Time.IsZero() {
					pair.ExecLabel = formatExec(m.Time.Sub(pair.callTime))
				}
				delete(pendingByID, resultID)
				patchJSON, _ := json.Marshal(map[string]string{
					"id":   pair.AnchorID,
					"html": renderItem(viewItem{Kind: "tool", Tool: pair}),
				})
				sendSSE("patch", string(patchJSON))
				return
			}

			// Result for a tool_call that arrived in this stream.
			if idx, found := newPendingByID[resultID]; found {
				newItems[idx].Tool.Output = out
				newItems[idx].Tool.OutputPre = pre
				newItems[idx].Tool.IsError = isError
				newItems[idx].Tool.Pending = false
				if !newItems[idx].Tool.callTime.IsZero() && !m.Time.IsZero() {
					newItems[idx].Tool.ExecLabel = formatExec(m.Time.Sub(newItems[idx].Tool.callTime))
				}
				delete(newPendingByID, resultID)
				patchJSON, _ := json.Marshal(map[string]string{
					"id":   newItems[idx].Tool.AnchorID,
					"html": renderItem(newItems[idx]),
				})
				sendSSE("patch", string(patchJSON))
				return
			}

			// Orphan result.
			item := viewItem{Kind: "tool", Tool: &toolPair{Output: out, OutputPre: pre, IsError: isError, TimeLabel: elapsed(m.Time)}}
			newItems = append(newItems, item)
			sendSSE("append", renderItem(item))

		case "user":
			vi := viewItem{Kind: "text", Role: "user", Body: render.RenderMarkdown(m.Text), TimeLabel: elapsed(m.Time)}
			if summary := skillSummary(m.Text); summary != "" {
				vi.Collapsible = true
				vi.CollapseSummary = summary
			}
			newItems = append(newItems, vi)
			sendSSE("append", renderItem(vi))

		case "assistant":
			vi := viewItem{Kind: "text", Role: "assistant", Body: render.RenderMarkdown(m.Text), TimeLabel: elapsed(m.Time)}
			newItems = append(newItems, vi)
			sendSSE("append", renderItem(vi))

			if m.Usage != nil {
				accumInput += m.Usage.InputTokens
				accumOutput += m.Usage.OutputTokens
				accumCache += m.Usage.CacheReadTokens
				var dur string
				if !startTime.IsZero() {
					dur = formatDuration(time.Since(startTime))
				}
				statsPayload, _ := json.Marshal(map[string]any{
					"inputTokens":     accumInput,
					"outputTokens":    accumOutput,
					"cacheReadTokens": accumCache,
					"duration":        dur,
				})
				sendSSE("stats", string(statsPayload))
			}

		case "system":
			vi := viewItem{Kind: "text", Role: "system", Body: template.HTML(html.EscapeString(m.Text))}
			newItems = append(newItems, vi)
			sendSSE("append", renderItem(vi))
		}
	}

	// Tail loop: poll the file every 500ms for new content.
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	currentOffset := startOffset

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			fi, err := os.Stat(fpath)
			if err != nil || fi.Size() <= currentOffset {
				fmt.Fprintf(w, ": keepalive\n\n")
				flusher.Flush()
				continue
			}

			chunk := make([]byte, fi.Size()-currentOffset)
			f, err := os.Open(fpath)
			if err != nil {
				continue
			}
			f.Seek(currentOffset, io.SeekStart)
			n, _ := io.ReadFull(f, chunk)
			f.Close()

			if n == 0 {
				continue
			}
			// Only process up to the last complete line.
			lastNL := bytes.LastIndexByte(chunk[:n], '\n')
			if lastNL < 0 {
				continue
			}
			sc := bufio.NewScanner(bytes.NewReader(chunk[:lastNL+1]))
			sc.Buffer(make([]byte, 4<<20), 4<<20)
			for sc.Scan() {
				line := bytes.TrimSpace(sc.Bytes())
				if len(line) == 0 {
					continue
				}
				for _, msg := range parseLine(line) {
					processMsg(msg)
				}
			}
			currentOffset += int64(lastNL + 1)
		}
	}
}
