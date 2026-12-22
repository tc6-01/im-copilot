package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"im-copilot/internal/config"
	"im-copilot/internal/model"
	"im-copilot/internal/store"
)

// Inbox buckets shown as tabs in the console.
const (
	BucketAdmission = "admission" // 待补充信息 / 准入未通过
	BucketReview    = "review"    // 待审视（有待审草稿）
	BucketRunning   = "running"   // 执行中
	BucketSent      = "sent"      // 已发送
	BucketIgnored   = "ignored"   // 已忽略 / 已关闭未外发
)

type taskListItem struct {
	*model.Task
	Bucket        string           `json:"bucket"`
	Drafts        store.DraftStats `json:"draft_stats"`
	MissingLabels []string         `json:"missing_labels"`
}

func bucketOf(t *model.Task, ds store.DraftStats) string {
	switch t.State {
	case model.StateAutoIgnored:
		return BucketIgnored
	case model.StateAdmissionChecking, model.StateAwaitingInfo, model.StatePendingAdmission:
		return BucketAdmission
	}
	if ds.Pending > 0 || ds.UnknownOrErr > 0 {
		return BucketReview
	}
	switch t.State {
	case model.StateAggregating, model.StateTriaging, model.StateDispatching, model.StateRunning, model.StateTracking:
		return BucketRunning
	case model.StateClosed:
		if ds.Sent > 0 {
			return BucketSent
		}
		return BucketIgnored
	}
	if ds.Sent > 0 {
		return BucketSent
	}
	return BucketReview
}

func missingLabels(t *model.Task) []string {
	if t.AdmissionLast == nil || t.AdmissionLast.Passed {
		return nil
	}
	var out []string
	for _, it := range t.AdmissionLast.Items {
		if it.Required && it.Status != model.ItemSatisfied {
			out = append(out, it.Label)
		}
	}
	return out
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	tasks, err := s.st.ListTasks(store.TaskFilter{Query: q.Get("q"), Limit: 500})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	stats, err := s.st.DraftStatsByTask()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	bucket := q.Get("bucket")
	counts := map[string]int{BucketAdmission: 0, BucketReview: 0, BucketRunning: 0, BucketSent: 0, BucketIgnored: 0}
	items := make([]taskListItem, 0, len(tasks))
	for _, t := range tasks {
		ds := stats[t.ID]
		b := bucketOf(t, ds)
		counts[b]++
		if bucket != "" && bucket != "all" && bucket != b {
			continue
		}
		t.Context = nil // keep the list payload small; detail endpoint returns it
		items = append(items, taskListItem{Task: t, Bucket: b, Drafts: ds, MissingLabels: missingLabels(t)})
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": items, "counts": counts})
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t, err := s.st.GetTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	drafts, _ := s.st.ListDraftsByTask(id)
	events, _ := s.st.ListAdmissionEvents(id)
	stats, _ := s.st.DraftStatsByTask()
	cfg := s.eng.Config()
	out := map[string]any{
		"task":             t,
		"bucket":           bucketOf(t, stats[id]),
		"drafts":           drafts,
		"admission_events": events,
		"missing_labels":   missingLabels(t),
	}
	if t.AdmissionRule != "" {
		if rule, ok := cfg.AdmissionRuleByName(t.AdmissionRule); ok {
			out["admission_rule"] = rule
		}
	}
	if route, ok := cfg.MatchRoute(t.ChannelID, t.ChatID); ok {
		intents := make([]string, 0, len(route.IntentDispatch))
		for _, d := range route.IntentDispatch {
			intents = append(intents, d.Intent)
		}
		ro := cfg.EffectiveReportOutput(route, nil)
		if d, ok := route.FindDispatch(t.Intent); ok {
			ro = cfg.EffectiveReportOutput(route, d)
		}
		out["route"] = map[string]any{
			"name": route.Name, "sanitize_profile": route.SanitizeProfile, "intents": intents,
			"report_output": map[string]string{"mode": ro.Mode, "sink": ro.Sink},
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func decodeBody(r *http.Request, v any) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func (s *Server) handleAdmissionSupplement(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text     string `json:"text"`
		Operator string `json:"operator"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	t, err := s.eng.ManualSupplement(r.PathValue("id"), body.Text, body.Operator)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleAdmissionRecheck(w http.ResponseWriter, r *http.Request) {
	t, err := s.eng.Recheck(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleAdmissionRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode   string `json:"mode"` // approve | bypass
		Reason string `json:"reason"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if body.Mode != "approve" && body.Mode != "bypass" {
		writeErr(w, http.StatusBadRequest, errors.New(`mode must be "approve" or "bypass"`))
		return
	}
	t, err := s.eng.ReleaseAdmission(r.Context(), r.PathValue("id"), body.Mode, body.Reason)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleCloseTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	t, err := s.eng.CloseTask(r.PathValue("id"), body.Reason)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleAdmissionDryRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rule string `json:"rule"`
		Text string `json:"text"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("text is required"))
		return
	}
	chk, decision, err := s.eng.DryRunAdmission(r.Context(), body.Rule, body.Text)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"check": chk, "decision": decision})
}

// handleConfig returns a secret-free view of the routing config: adapter-specific `config:` maps
// (which may hold tokens, profiles or webhook URLs) are reduced to their key names.
func (s *Server) handleConfig(w http.ResponseWriter, _ *http.Request) {
	cfg := s.eng.Config()
	type plugin struct {
		ID         string   `json:"id"`
		Adapter    string   `json:"adapter"`
		Enabled    bool     `json:"enabled"`
		ConfigKeys []string `json:"config_keys"`
	}
	keys := func(m map[string]string) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	var channels, executors, sinks []plugin
	for id, c := range cfg.Channels {
		channels = append(channels, plugin{id, c.Adapter, c.Enabled, keys(c.Config)})
	}
	for id, c := range cfg.Executors {
		executors = append(executors, plugin{id, c.Adapter, true, keys(c.Config)})
	}
	for id, c := range cfg.ReportSinks {
		sinks = append(sinks, plugin{id, c.Adapter, c.Enabled, keys(c.Config)})
	}
	for _, l := range [][]plugin{channels, executors, sinks} {
		sort.Slice(l, func(i, j int) bool { return l[i].ID < l[j].ID })
	}

	type intentView struct {
		Intent        string `json:"intent"`
		Executor      string `json:"executor"`
		TargetAgent   string `json:"target_agent"`
		Mode          string `json:"mode"`
		AdmissionRule string `json:"admission_rule"`
		ReportMode    string `json:"report_mode"`
		ReportSink    string `json:"report_sink"`
	}
	type routeView struct {
		Name            string              `json:"name"`
		Chats           []config.ChatTarget `json:"chats"`
		SanitizeProfile string              `json:"sanitize_profile"`
		InterimWithURL  bool                `json:"interim_with_task_url"`
		Intents         []intentView        `json:"intents"`
	}
	routes := make([]routeView, 0, len(cfg.Routes))
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		rv := routeView{Name: r.Name, Chats: r.Match.Chats, SanitizeProfile: r.SanitizeProfile, InterimWithURL: r.InterimWithTaskURL != nil && *r.InterimWithTaskURL}
		for j := range r.IntentDispatch {
			d := &r.IntentDispatch[j]
			name, _ := cfg.EffectiveAdmission(r, d)
			ro := cfg.EffectiveReportOutput(r, d)
			rv.Intents = append(rv.Intents, intentView{d.Intent, d.Executor, d.TargetAgent, d.Mode, name, ro.Mode, ro.Sink})
		}
		routes = append(routes, rv)
	}
	d := cfg.Defaults
	writeJSON(w, http.StatusOK, map[string]any{
		"version": cfg.Version,
		"defaults": map[string]any{
			"debounce_window_sec": d.DebounceWindowSec, "debounce_max_wait_sec": d.DebounceMaxWaitSec,
			"context_before_limit": d.ContextBeforeLimit, "fast_task_timeout_sec": d.FastTaskTimeoutSec,
			"slow_poll_interval_sec": d.SlowPollIntervalSec, "slow_track_max_hours": d.SlowTrackMaxHours,
			"draft_expire_hours": d.DraftExpireHours, "triage_min_confidence": d.TriageMinConfidence,
			"sanitize_profile": d.SanitizeProfile, "admission_rule": d.AdmissionRule,
			"report_output": map[string]string{"mode": d.ReportOutput.Mode, "sink": d.ReportOutput.Sink},
		},
		"channels":          channels,
		"executors":         executors,
		"report_sinks":      sinks,
		"sanitize_profiles": cfg.SanitizeProfiles,
		"admission_rules":   cfg.AdmissionRules,
		"routes":            routes,
	})
}
