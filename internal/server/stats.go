package server

import (
	"html/template"
	"math"
	"net/http"
	"sort"
	"time"

	"stream-agents/internal/store"
)

var statsTmpl = template.Must(template.New("").Funcs(funcMap).ParseFS(tmplFS, "templates/layout.html", "templates/stats.html"))

type statsRow struct {
	Label                                                                                         string
	Sessions, Agents, Projects, Records, Input, Output, CacheRead, CacheWrite, Tokens, WithTokens int
	Cost, Billed                                                                                  float64
	WithCost                                                                                      int
	Duration                                                                                      time.Duration
	ActiveDuration                                                                                time.Duration
	// PerModel marks rows of the model grouping: records and times are per
	// session and not split by model, so the page leaves them blank.
	PerModel         bool
	period           string
	activity         []store.Interval
	agents, projects map[string]bool
	sessions         map[string]bool
}

// unattributedLabel is the model row for usage no ModelUsage entry carries.
const unattributedLabel = "(unattributed)"

// modelLabel mirrors report.modelLabel: provider/model, "(unknown)" model.
func modelLabel(u store.ModelUsage) string {
	model := u.Model
	if model == "" {
		model = "(unknown)"
	}
	if u.Provider == "" {
		return model
	}
	return u.Provider + "/" + model
}

// addPart adds one session's share of a model row: tokens, cost and billed,
// counting the session, its agent and project once.
func (row *statsRow) addPart(s store.Session, input, output, cacheRead, cacheWrite int, cost, billed float64, withCost bool) {
	if row.agents == nil {
		row.agents, row.projects, row.sessions = map[string]bool{}, map[string]bool{}, map[string]bool{}
	}
	if key := s.Agent + "/" + s.ID; !row.sessions[key] {
		row.sessions[key] = true
		row.Sessions++
		if s.HasTokens {
			row.WithTokens++
		}
		if withCost {
			row.WithCost++
		}
	}
	row.agents[s.Agent] = true
	if s.Project != "" {
		row.projects[s.ProjectRoot()] = true
	}
	row.Agents, row.Projects = len(row.agents), len(row.projects)
	row.Input += input
	row.Output += output
	row.CacheRead += cacheRead
	row.CacheWrite += cacheWrite
	row.Tokens = row.Input + row.Output + row.CacheRead + row.CacheWrite
	row.Cost += cost
	row.Billed += billed
}

// addModels splits a session across model rows from its Usage entries. What
// the entries don't carry (session totals minus entries) goes to the
// unattributed row, so model rows always sum to the session totals.
// A non-empty period prefixes the row label, giving one row per period and model.
func addModels(models map[string]*statsRow, s store.Session, period string) {
	row := func(model string) *statsRow {
		label := model
		if period != "" {
			label = period + " · " + model
		}
		if models[label] == nil {
			models[label] = &statsRow{Label: label, PerModel: true, period: period}
		}
		return models[label]
	}
	in, out, cr, cw := s.InputTokens, s.OutputTokens, s.CacheReadTokens, s.CacheCreationTokens
	cost, billed := 0.0, 0.0
	if s.HasCost {
		cost, billed = s.Cost, s.Billed
	}
	for _, u := range s.Usage {
		if u.Total() == 0 && u.Cost == 0 && u.Billed == 0 {
			continue
		}
		uc, ub := 0.0, 0.0
		if s.HasCost {
			uc, ub = u.Cost, u.Billed
		}
		row(modelLabel(u)).addPart(s, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheCreationTokens, uc, ub, s.HasCost && u.HasCost)
		in, out, cr, cw = in-u.InputTokens, out-u.OutputTokens, cr-u.CacheReadTokens, cw-u.CacheCreationTokens
		cost, billed = cost-uc, billed-ub
	}
	if math.Abs(cost) <= 1e-9 {
		cost = 0
	}
	if math.Abs(billed) <= 1e-9 {
		billed = 0
	}
	if in != 0 || out != 0 || cr != 0 || cw != 0 || cost != 0 || billed != 0 {
		row(unattributedLabel).addPart(s, in, out, cr, cw, cost, billed, cost != 0 || billed != 0)
	}
}

func (row *statsRow) add(s store.Session) {
	if row.agents == nil {
		row.agents = map[string]bool{}
		row.projects = map[string]bool{}
	}
	row.Sessions++
	row.agents[s.Agent] = true
	if s.Project != "" {
		row.projects[s.ProjectRoot()] = true
	}
	row.Agents, row.Projects = len(row.agents), len(row.projects)
	row.Records += s.MessageCount
	row.Input += s.InputTokens
	row.Output += s.OutputTokens
	row.CacheRead += s.CacheReadTokens
	row.CacheWrite += s.CacheCreationTokens
	row.Tokens = row.Input + row.Output + row.CacheRead + row.CacheWrite
	row.Duration += s.Duration
	if s.HasTokens {
		row.WithTokens++
	}
	if s.HasCost {
		row.Cost += s.Cost
		row.Billed += s.Billed
		row.WithCost++
	}
}

type statsData struct {
	Heatmaps                                                           []activityHeatmap
	PageTitle, Group, GroupLabel, AgentFilter, ProjectFilter, From, To string
	Projects                                                           []string
	IdleCutoff, CostMultipliers                                        string
	Total                                                              statsRow
	Periods, ByAgent                                                   []*statsRow
}

func aggregateStats(sessions []store.Session, group string, bounds ...time.Time) (statsRow, []*statsRow, []*statsRow) {
	var from, to time.Time
	if len(bounds) == 2 {
		from, to = bounds[0], bounds[1]
	}
	var total statsRow
	periods, agents := map[string]*statsRow{}, map[string]*statsRow{}
	layout := map[string]string{"year": "2006", "month": "2006-01", "day": "2006-01-02"}[group]
	modelLayout := map[string]string{"day-model": "2006-01-02", "month-model": "2006-01"}[group]
	byModel := group == "model" || modelLayout != ""
	for _, s := range sessions {
		date := s.Started
		if date.IsZero() {
			date = s.Modified
		}
		if agents[s.Agent] == nil {
			agents[s.Agent] = &statsRow{Label: s.Agent}
		}
		if (from.IsZero() || !date.Before(from)) && (to.IsZero() || date.Before(to)) {
			total.add(s)
			agents[s.Agent].add(s)
			if byModel {
				period := ""
				if modelLayout != "" {
					period = date.UTC().Format(modelLayout)
				}
				addModels(periods, s, period)
			} else {
				label := date.UTC().Format(layout)
				if periods[label] == nil {
					periods[label] = &statsRow{Label: label}
				}
				periods[label].add(s)
			}
		}
		for _, span := range s.Activity {
			if !from.IsZero() && span.Start.Before(from) {
				span.Start = from
			}
			if !to.IsZero() && span.End.After(to) {
				span.End = to
			}
			if !span.End.After(span.Start) {
				continue
			}
			total.activity = append(total.activity, span)
			agents[s.Agent].activity = append(agents[s.Agent].activity, span)
			if byModel {
				continue
			}
			for start := span.Start.UTC(); start.Before(span.End); {
				end := time.Date(start.Year(), start.Month(), start.Day()+1, 0, 0, 0, 0, time.UTC)
				if end.After(span.End) {
					end = span.End
				}
				label := start.Format(layout)
				if periods[label] == nil {
					periods[label] = &statsRow{Label: label}
				}
				periods[label].activity = append(periods[label].activity, store.Interval{Start: start, End: end})
				start = end
			}
		}
	}
	var rows, byAgent []*statsRow
	for _, row := range periods {
		row.ActiveDuration = store.IntervalDuration(row.activity)
		rows = append(rows, row)
	}
	for _, row := range agents {
		row.ActiveDuration = store.IntervalDuration(row.activity)
		if row.Sessions > 0 || row.ActiveDuration > 0 {
			byAgent = append(byAgent, row)
		}
	}
	if byModel {
		sort.Slice(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if a.period != b.period {
				return a.period > b.period
			}
			if a.Cost != b.Cost {
				return a.Cost > b.Cost
			}
			if a.Tokens != b.Tokens {
				return a.Tokens > b.Tokens
			}
			return a.Label < b.Label
		})
	} else {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Label > rows[j].Label })
	}
	sort.Slice(byAgent, func(i, j int) bool { return byAgent[i].Label < byAgent[j].Label })
	total.ActiveDuration = store.IntervalDuration(total.activity)
	return total, rows, byAgent
}

func (h *handlers) handleStats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := statsData{PageTitle: "Stats — stream-agents", Group: q.Get("group"), AgentFilter: q.Get("agent"), ProjectFilter: q.Get("project"), From: q.Get("from"), To: q.Get("to")}
	if d.Group == "" {
		d.Group = "month"
	}
	label, ok := map[string]string{"year": "year", "month": "month", "day": "day", "model": "model", "day-model": "day and model", "month-model": "month and model"}[d.Group]
	if !ok {
		http.Error(w, "invalid grouping", 400)
		return
	}
	d.GroupLabel = label
	var from, to time.Time
	for _, field := range []struct {
		value string
		date  *time.Time
	}{{d.From, &from}, {d.To, &to}} {
		if field.value == "" {
			continue
		}
		parsed, err := time.Parse("2006-01-02", field.value)
		if err != nil {
			http.Error(w, "invalid date: use YYYY-MM-DD", 400)
			return
		}
		*field.date = parsed
	}
	if !from.IsZero() && !to.IsZero() && from.After(to) {
		http.Error(w, "start date must precede end date", 400)
		return
	}
	sessions, err := h.idx.ListAll(r.Context(), "", "")
	if err != nil {
		http.Error(w, "failed to list sessions: "+err.Error(), 500)
		return
	}
	d.IdleCutoff = h.idx.IdleCutoff.String()
	d.CostMultipliers = store.FormatCostMultipliers(h.idx.CostMultipliers)
	projects := map[string]bool{}
	var filtered, matching []store.Session
	for _, s := range sessions {
		if s.Project != "" {
			projects[s.ProjectRoot()] = true
		}
		if d.AgentFilter != "" && s.Agent != d.AgentFilter || d.ProjectFilter != "" && !s.InProject(d.ProjectFilter) {
			continue
		}
		matching = append(matching, s)
		date := s.Started
		if date.IsZero() {
			date = s.Modified
		}
		if !from.IsZero() && date.Before(from) || !to.IsZero() && !date.Before(to.AddDate(0, 0, 1)) {
			continue
		}
		filtered = append(filtered, s)
	}
	for project := range projects {
		d.Projects = append(d.Projects, project)
	}
	sort.Strings(d.Projects)
	var end time.Time
	if !to.IsZero() {
		end = to.AddDate(0, 0, 1)
	}
	d.Total, d.Periods, d.ByAgent = aggregateStats(matching, d.Group, from, end)
	byYear := map[int][]store.Session{}
	for _, session := range filtered {
		date := session.Started
		if date.IsZero() {
			date = session.Modified
		}
		if !date.IsZero() {
			year := date.UTC().Year()
			byYear[year] = append(byYear[year], session)
		}
	}
	var years []int
	for year := range byYear {
		years = append(years, year)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	for _, year := range years {
		d.Heatmaps = append(d.Heatmaps, buildHeatmap(byYear[year], year))
	}
	if err := statsTmpl.ExecuteTemplate(w, "stats.html", d); err != nil {
		http.Error(w, err.Error(), 500)
	}
}
