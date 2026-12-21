package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"im-copilot/internal/model"
)

type Store struct {
	db *sql.DB
	mu sync.Mutex
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	ddl := `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA busy_timeout = 5000;
PRAGMA foreign_keys = ON;

CREATE TABLE IF NOT EXISTS tasks (
    id                  TEXT PRIMARY KEY,
    channel_id          TEXT NOT NULL,
    chat_id             TEXT NOT NULL,
    chat_name           TEXT NOT NULL DEFAULT '',
    thread_id           TEXT NOT NULL DEFAULT '',
    sender_id           TEXT NOT NULL,
    sender_name         TEXT NOT NULL DEFAULT '',
    anchor_message_id   TEXT NOT NULL,
    route_name          TEXT NOT NULL DEFAULT '',
    state               TEXT NOT NULL,
    debounce_first_ms   INTEGER NOT NULL,
    debounce_expire_ms  INTEGER NOT NULL,
    aggregated_text     TEXT NOT NULL DEFAULT '',
    context_json        TEXT NOT NULL DEFAULT '[]',
    attachments_json    TEXT NOT NULL DEFAULT '[]',
    intent              TEXT NOT NULL DEFAULT '',
    intent_confidence   REAL NOT NULL DEFAULT 0,
    summary             TEXT NOT NULL DEFAULT '',
    keywords_json       TEXT NOT NULL DEFAULT '[]',
    executor_id         TEXT NOT NULL DEFAULT '',
    target_agent        TEXT NOT NULL DEFAULT '',
    dispatch_mode       TEXT NOT NULL DEFAULT '',
    dedup_decision      TEXT NOT NULL DEFAULT '',
    external_task_id    TEXT NOT NULL DEFAULT '',
    external_task_url   TEXT NOT NULL DEFAULT '',
    l3_summary          TEXT NOT NULL DEFAULT '',
    l3_root_cause       TEXT NOT NULL DEFAULT '',
    l3_steps_json       TEXT NOT NULL DEFAULT '[]',
    l3_limitations      TEXT NOT NULL DEFAULT '',
    l3_references_json  TEXT NOT NULL DEFAULT '[]',
    report_mode         TEXT NOT NULL DEFAULT 'none',
    report_sink_id      TEXT NOT NULL DEFAULT '',
    report_doc_id       TEXT NOT NULL DEFAULT '',
    report_url          TEXT NOT NULL DEFAULT '',
    report_sink_error   TEXT NOT NULL DEFAULT '',
    next_poll_at_ms     INTEGER NOT NULL DEFAULT 0,
    track_deadline_ms   INTEGER NOT NULL DEFAULT 0,
    last_error          TEXT NOT NULL DEFAULT '',
    created_at_ms       INTEGER NOT NULL,
    updated_at_ms       INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_tasks_aggregating ON tasks(channel_id, chat_id, thread_id, sender_id) WHERE state = 'AGGREGATING';
CREATE INDEX IF NOT EXISTS idx_tasks_tracking ON tasks(next_poll_at_ms) WHERE state = 'TRACKING';
CREATE INDEX IF NOT EXISTS idx_tasks_chat_recent ON tasks(channel_id, chat_id, created_at_ms DESC);

CREATE TABLE IF NOT EXISTS task_events (
    idempotency_key TEXT PRIMARY KEY,
    task_id         TEXT,
    channel_id      TEXT NOT NULL,
    chat_id         TEXT NOT NULL,
    message_id      TEXT NOT NULL,
    raw_event_json  TEXT NOT NULL,
    filter_outcome  TEXT NOT NULL,
    received_at_ms  INTEGER NOT NULL,
    created_at_ms   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS drafts (
    id                 TEXT PRIMARY KEY,
    task_id            TEXT NOT NULL REFERENCES tasks(id),
    kind               TEXT NOT NULL,
    state              TEXT NOT NULL,
    generated_text     TEXT NOT NULL DEFAULT '',
    current_text       TEXT NOT NULL DEFAULT '',
    sanitize_profile   TEXT NOT NULL DEFAULT 'strict',
    sanitize_hits_json TEXT NOT NULL DEFAULT '[]',
    edited             INTEGER NOT NULL DEFAULT 0,
    edit_distance      INTEGER NOT NULL DEFAULT 0,
    dismiss_reason     TEXT NOT NULL DEFAULT '',
    approval_sha256    TEXT NOT NULL DEFAULT '',
    approved_at_ms     INTEGER NOT NULL DEFAULT 0,
    sent_message_id    TEXT NOT NULL DEFAULT '',
    sent_at_ms         INTEGER NOT NULL DEFAULT 0,
    send_error         TEXT NOT NULL DEFAULT '',
    expires_at_ms      INTEGER NOT NULL,
    created_at_ms      INTEGER NOT NULL,
    updated_at_ms      INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_drafts_state_created ON drafts(state, created_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_drafts_task ON drafts(task_id);

CREATE TABLE IF NOT EXISTS channel_checkpoints (
    channel_id       TEXT PRIMARY KEY,
    last_event_at_ms INTEGER NOT NULL DEFAULT 0,
    health_ok        INTEGER NOT NULL DEFAULT 1,
    health_reason    TEXT NOT NULL DEFAULT '',
    updated_at_ms    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS outbound_echoes (
    channel_id    TEXT NOT NULL,
    message_id    TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (channel_id, message_id)
);

CREATE TABLE IF NOT EXISTS chat_names (
    channel_id    TEXT NOT NULL,
    chat_id       TEXT NOT NULL,
    chat_name     TEXT NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (channel_id, chat_id)
);
`
	if _, err := s.db.Exec(ddl); err != nil {
		return err
	}
	return s.migrateAdmission()
}

func nowMs() int64 { return time.Now().UnixMilli() }

func (s *Store) RecordOutboundEcho(channelID, messageID string) error {
	if messageID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO outbound_echoes(channel_id, message_id, created_at_ms) VALUES(?, ?, ?)`,
		channelID, messageID, nowMs(),
	)
	return err
}

func (s *Store) IsOutboundEcho(channelID, messageID string) bool {
	if messageID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var cnt int
	_ = s.db.QueryRow(`SELECT COUNT(1) FROM outbound_echoes WHERE channel_id = ? AND message_id = ?`, channelID, messageID).Scan(&cnt)
	return cnt > 0
}

func (s *Store) CacheChatName(channelID, chatID, name string) {
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(
		`INSERT OR REPLACE INTO chat_names(channel_id, chat_id, chat_name, updated_at_ms) VALUES(?, ?, ?, ?)`,
		channelID, chatID, name, nowMs(),
	)
}

func (s *Store) GetCachedChatName(channelID, chatID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var name string
	var updated int64
	err := s.db.QueryRow(`SELECT chat_name, updated_at_ms FROM chat_names WHERE channel_id = ? AND chat_id = ?`, channelID, chatID).Scan(&name, &updated)
	if err != nil || nowMs()-updated > 24*3600*1000 {
		return ""
	}
	return name
}

// AcceptResult describes what AcceptEvent did with an inbound event.
type AcceptResult struct {
	Task      *model.Task
	Duplicate bool
	// Supplement is true when the event was attached to a task held by the admission gate;
	// NeedsRecheck is true when this call claimed that task for a re-check (caller must enqueue).
	Supplement   bool
	NeedsRecheck bool
}

// AcceptOrFilterEvent is kept for backward compatibility; see AcceptEvent.
func (s *Store) AcceptOrFilterEvent(ev model.IMEvent, filterOutcome, routeName string, windowMs, maxWaitMs int64) (*model.Task, bool, error) {
	r, err := s.AcceptEvent(ev, filterOutcome, routeName, windowMs, maxWaitMs)
	return r.Task, r.Duplicate, err
}

// AcceptEvent atomically enforces idempotency_key, updates channel checkpoint, and either
// attaches the event as an admission supplement or creates/extends an AGGREGATING task.
func (s *Store) AcceptEvent(ev model.IMEvent, filterOutcome, routeName string, windowMs, maxWaitMs int64) (AcceptResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out AcceptResult
	task, dup, sup, recheck, err := s.acceptLocked(ev, filterOutcome, routeName, windowMs, maxWaitMs)
	out.Task, out.Duplicate, out.Supplement, out.NeedsRecheck = task, dup, sup, recheck
	return out, err
}

func (s *Store) acceptLocked(ev model.IMEvent, filterOutcome, routeName string, windowMs, maxWaitMs int64) (task *model.Task, duplicate, supplement, recheck bool, err error) {

	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, false, false, err
	}
	defer func() { _ = tx.Rollback() }()

	now := nowMs()
	rawJSON, _ := json.Marshal(ev)
	res, err := tx.Exec(
		`INSERT INTO task_events(idempotency_key, channel_id, chat_id, message_id, raw_event_json, filter_outcome, received_at_ms, created_at_ms)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(idempotency_key) DO NOTHING`,
		ev.IdempotencyKey, ev.ChannelID, ev.ChatID, ev.MessageID, string(rawJSON), filterOutcome, ev.ReceivedAt, now,
	)
	if err != nil {
		return nil, false, false, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, true, false, false, nil
	}

	eventTs := ev.ReceivedAt
	if eventTs <= 0 {
		eventTs = now
	}
	_, err = tx.Exec(
		`INSERT INTO channel_checkpoints(channel_id, last_event_at_ms, health_ok, health_reason, updated_at_ms)
		 VALUES(?, ?, 1, '', ?)
		 ON CONFLICT(channel_id) DO UPDATE SET
		   last_event_at_ms = MAX(channel_checkpoints.last_event_at_ms, excluded.last_event_at_ms),
		   updated_at_ms = excluded.updated_at_ms`,
		ev.ChannelID, eventTs, now,
	)
	if err != nil {
		return nil, false, false, false, err
	}

	if filterOutcome != "accepted" {
		return nil, false, false, false, tx.Commit()
	}

	// Admission supplement: a mention from the asker (or a quote-reply to the anchor/reminder)
	// while a task is AWAITING_INFO is routed to that task instead of opening a new one.
	taskID, matched, err := s.matchAwaitingLocked(tx, ev)
	if err != nil {
		return nil, false, false, false, err
	}
	if matched {
		supplement = true
		if recheck, err = s.attachMentionSupplementLocked(tx, taskID, ev, now); err != nil {
			return nil, false, false, false, err
		}
	} else {
		taskID, err = s.aggregateLocked(tx, ev, routeName, windowMs, maxWaitMs, now)
		if err != nil {
			return nil, false, false, false, err
		}
	}

	if _, err = tx.Exec(`UPDATE task_events SET task_id = ? WHERE idempotency_key = ?`, taskID, ev.IdempotencyKey); err != nil {
		return nil, false, false, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, false, false, err
	}

	t, err := s.getTaskLocked(taskID)
	return t, false, supplement, recheck, err
}

const taskCols = `id, channel_id, chat_id, chat_name, thread_id, sender_id, sender_name, anchor_message_id,
route_name, state, debounce_first_ms, debounce_expire_ms, aggregated_text, context_json, attachments_json,
intent, intent_confidence, summary, keywords_json, executor_id, target_agent, dispatch_mode, dedup_decision,
external_task_id, external_task_url, l3_summary, l3_root_cause, l3_steps_json, l3_limitations, l3_references_json,
report_mode, report_sink_id, report_doc_id, report_url, report_sink_error, next_poll_at_ms, track_deadline_ms,
last_error, created_at_ms, updated_at_ms,
admission_rule, admission_status, admission_asks, admission_round, admission_last_json,
awaiting_cursor_ms, admission_deadline_ms, reminder_message_id`

func scanTask(scanner interface{ Scan(...any) error }) (*model.Task, error) {
	var t model.Task
	var ctxJSON, attJSON, kwJSON, stepsJSON, refJSON, admJSON string
	err := scanner.Scan(
		&t.ID, &t.ChannelID, &t.ChatID, &t.ChatName, &t.ThreadID, &t.SenderID, &t.SenderName, &t.AnchorMessageID,
		&t.RouteName, &t.State, &t.DebounceFirstMs, &t.DebounceExpireMs, &t.AggregatedText, &ctxJSON, &attJSON,
		&t.Intent, &t.IntentConfidence, &t.Summary, &kwJSON, &t.ExecutorID, &t.TargetAgent, &t.DispatchMode, &t.DedupDecision,
		&t.ExternalTaskID, &t.ExternalTaskURL, &t.L3Summary, &t.L3RootCause, &stepsJSON, &t.L3Limitations, &refJSON,
		&t.ReportMode, &t.ReportSinkID, &t.ReportDocID, &t.ReportURL, &t.ReportSinkError, &t.NextPollAtMs, &t.TrackDeadlineMs,
		&t.LastError, &t.CreatedAtMs, &t.UpdatedAtMs,
		&t.AdmissionRule, &t.AdmissionStatus, &t.AdmissionAsks, &t.AdmissionRound, &admJSON,
		&t.AwaitingCursorMs, &t.AdmissionDeadlineMs, &t.ReminderMessageID,
	)
	if err != nil {
		return nil, err
	}
	if admJSON != "" && admJSON != "null" {
		var chk model.AdmissionCheck
		if json.Unmarshal([]byte(admJSON), &chk) == nil {
			t.AdmissionLast = &chk
		}
	}
	_ = json.Unmarshal([]byte(ctxJSON), &t.Context)
	_ = json.Unmarshal([]byte(attJSON), &t.Attachments)
	_ = json.Unmarshal([]byte(kwJSON), &t.Keywords)
	_ = json.Unmarshal([]byte(stepsJSON), &t.L3Steps)
	_ = json.Unmarshal([]byte(refJSON), &t.L3References)
	return &t, nil
}

func (s *Store) getTaskLocked(id string) (*model.Task, error) {
	return scanTask(s.db.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id = ?`, id))
}

func (s *Store) GetTask(id string) (*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getTaskLocked(id)
}

func (s *Store) ListTasksByStates(states ...string) ([]*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ph := make([]string, len(states))
	args := make([]any, len(states))
	for i, st := range states {
		ph[i] = "?"
		args[i] = st
	}
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE state IN (`+strings.Join(ph, ",")+`) ORDER BY created_at_ms DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func (s *Store) ClaimReadyAggregatingTasks(now int64) ([]*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE state = 'AGGREGATING' AND debounce_expire_ms <= ?`, now)
	if err != nil {
		return nil, err
	}
	var ready []*model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		ready = append(ready, t)
	}
	rows.Close()

	var claimed []*model.Task
	for _, t := range ready {
		res, err := s.db.Exec(`UPDATE tasks SET state = 'TRIAGING', updated_at_ms = ? WHERE id = ? AND state = 'AGGREGATING'`, now, t.ID)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 1 {
				t.State = "TRIAGING"
				claimed = append(claimed, t)
			}
		}
	}
	return claimed, nil
}

func (s *Store) ListDueTrackingTasks(now int64) ([]*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE state = 'TRACKING' AND next_poll_at_ms <= ?`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func (s *Store) ListRecentChatTasksWithExternal(channelID, chatID string, withinHours int) ([]*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	since := nowMs() - int64(withinHours)*3600*1000
	rows, err := s.db.Query(
		`SELECT `+taskCols+` FROM tasks
		 WHERE channel_id = ? AND chat_id = ? AND external_task_id != '' AND created_at_ms >= ?
		 ORDER BY created_at_ms DESC LIMIT 10`,
		channelID, chatID, since,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func (s *Store) SaveTask(t *model.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveTaskLocked(s.db, t)
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func (s *Store) saveTaskLocked(ex execer, t *model.Task) error {
	_, err := s.saveTaskWhere(ex, t, "")
	return err
}

// saveTaskWhere persists all mutable task columns; when expectState != "" the write only
// applies if the row is still in that state (optimistic concurrency for HITL races).
func (s *Store) saveTaskWhere(ex execer, t *model.Task, expectState string) (bool, error) {
	t.UpdatedAtMs = nowMs()
	admBytes := []byte("")
	if t.AdmissionLast != nil {
		admBytes, _ = json.Marshal(t.AdmissionLast)
	}
	ctxBytes, _ := json.Marshal(t.Context)
	attBytes, _ := json.Marshal(t.Attachments)
	kwBytes, _ := json.Marshal(t.Keywords)
	stepsBytes, _ := json.Marshal(t.L3Steps)
	refBytes, _ := json.Marshal(t.L3References)
	where := " WHERE id=?"
	if expectState != "" {
		where = " WHERE id=? AND state=?"
	}
	args := []any{
		t.ChatName, t.ThreadID, t.State, t.AggregatedText, string(ctxBytes), string(attBytes),
		t.Intent, t.IntentConfidence, t.Summary, string(kwBytes),
		t.ExecutorID, t.TargetAgent, t.DispatchMode, t.DedupDecision,
		t.ExternalTaskID, t.ExternalTaskURL, t.L3Summary, t.L3RootCause, string(stepsBytes),
		t.L3Limitations, string(refBytes),
		t.ReportMode, t.ReportSinkID, t.ReportDocID, t.ReportURL, t.ReportSinkError,
		t.NextPollAtMs, t.TrackDeadlineMs, t.LastError, t.UpdatedAtMs,
		t.AdmissionRule, t.AdmissionStatus, t.AdmissionAsks, t.AdmissionRound, string(admBytes),
		t.AwaitingCursorMs, t.AdmissionDeadlineMs, t.ReminderMessageID,
		t.ID,
	}
	if expectState != "" {
		args = append(args, expectState)
	}
	res, err := ex.Exec(
		`UPDATE tasks SET
		 chat_name=?, thread_id=?, state=?, aggregated_text=?, context_json=?, attachments_json=?,
		 intent=?, intent_confidence=?, summary=?, keywords_json=?,
		 executor_id=?, target_agent=?, dispatch_mode=?, dedup_decision=?,
		 external_task_id=?, external_task_url=?, l3_summary=?, l3_root_cause=?, l3_steps_json=?,
		 l3_limitations=?, l3_references_json=?,
		 report_mode=?, report_sink_id=?, report_doc_id=?, report_url=?, report_sink_error=?,
		 next_poll_at_ms=?, track_deadline_ms=?, last_error=?, updated_at_ms=?,
		 admission_rule=?, admission_status=?, admission_asks=?, admission_round=?, admission_last_json=?,
		 awaiting_cursor_ms=?, admission_deadline_ms=?, reminder_message_id=?`+where,
		args...,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SaveTaskAndCreateDraft atomically updates Task and creates Draft.
// When kind == "final", any PENDING_REVIEW interim draft on the same task is marked SUPERSEDED.
func (s *Store) SaveTaskAndCreateDraft(t *model.Task, kind, text, sanitizeProfile string, hits []model.SanitizeHit, expireHours int) (*model.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.saveTaskLocked(tx, t); err != nil {
		return nil, err
	}

	now := nowMs()
	if kind == "final" {
		if _, err := tx.Exec(
			`UPDATE drafts SET state = 'SUPERSEDED', updated_at_ms = ?
			 WHERE task_id = ? AND kind = 'interim' AND state = 'PENDING_REVIEW'`,
			now, t.ID,
		); err != nil {
			return nil, err
		}
	}

	d := &model.Draft{
		ID:              "drf_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
		TaskID:          t.ID,
		Kind:            kind,
		State:           "PENDING_REVIEW",
		GeneratedText:   text,
		CurrentText:     text,
		SanitizeProfile: sanitizeProfile,
		SanitizeHits:    hits,
		ExpiresAtMs:     now + int64(expireHours)*3600*1000,
		CreatedAtMs:     now,
		UpdatedAtMs:     now,
		Task:            t,
	}
	hitsBytes, _ := json.Marshal(hits)
	if _, err := tx.Exec(
		`INSERT INTO drafts(id, task_id, kind, state, generated_text, current_text, sanitize_profile,
		 sanitize_hits_json, expires_at_ms, created_at_ms, updated_at_ms)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.TaskID, d.Kind, d.State, d.GeneratedText, d.CurrentText, d.SanitizeProfile,
		string(hitsBytes), d.ExpiresAtMs, d.CreatedAtMs, d.UpdatedAtMs,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d, nil
}

const draftCols = `id, task_id, kind, state, generated_text, current_text, sanitize_profile, sanitize_hits_json,
edited, edit_distance, dismiss_reason, approval_sha256, approved_at_ms, sent_message_id, sent_at_ms, send_error,
expires_at_ms, created_at_ms, updated_at_ms`

func scanDraft(scanner interface{ Scan(...any) error }) (*model.Draft, error) {
	var d model.Draft
	var hitsJSON string
	var editedInt int
	err := scanner.Scan(
		&d.ID, &d.TaskID, &d.Kind, &d.State, &d.GeneratedText, &d.CurrentText, &d.SanitizeProfile, &hitsJSON,
		&editedInt, &d.EditDistance, &d.DismissReason, &d.ApprovalSha256, &d.ApprovedAtMs, &d.SentMessageID,
		&d.SentAtMs, &d.SendError, &d.ExpiresAtMs, &d.CreatedAtMs, &d.UpdatedAtMs,
	)
	if err != nil {
		return nil, err
	}
	d.Edited = editedInt != 0
	_ = json.Unmarshal([]byte(hitsJSON), &d.SanitizeHits)
	return &d, nil
}

func (s *Store) GetDraft(id string) (*model.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := scanDraft(s.db.QueryRow(`SELECT `+draftCols+` FROM drafts WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	if t, err := s.getTaskLocked(d.TaskID); err == nil {
		d.Task = t
	}
	return d, nil
}

func (s *Store) ListDrafts(stateFilter string) ([]*model.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows *sql.Rows
	var err error
	if stateFilter != "" && stateFilter != "ALL" {
		rows, err = s.db.Query(`SELECT `+draftCols+` FROM drafts WHERE state = ? ORDER BY created_at_ms DESC LIMIT 200`, stateFilter)
	} else {
		rows, err = s.db.Query(`SELECT ` + draftCols + ` FROM drafts ORDER BY created_at_ms DESC LIMIT 200`)
	}
	if err != nil {
		return nil, err
	}
	var drafts []*model.Draft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		drafts = append(drafts, d)
	}
	rows.Close()

	for _, d := range drafts {
		if t, err := s.getTaskLocked(d.TaskID); err == nil {
			d.Task = t
		}
	}
	return drafts, nil
}

// HasReplyDraft reports whether the task already has a reply draft (interim / final / failure / manual).
// Admission reminders are questions to the asker, not replies, so they do not count.
func (s *Store) HasReplyDraft(taskID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cnt int
	_ = s.db.QueryRow(`SELECT COUNT(1) FROM drafts WHERE task_id = ? AND kind != 'admission'`, taskID).Scan(&cnt)
	return cnt > 0
}

func (s *Store) SupersedePendingDrafts(taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE drafts SET state = 'SUPERSEDED', updated_at_ms = ? WHERE task_id = ? AND state = 'PENDING_REVIEW'`, nowMs(), taskID)
	return err
}

func (s *Store) MarkDraftSending(draftID, finalText string, hits []model.SanitizeHit, approval model.ApprovalRecord) (*model.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	d, err := scanDraft(s.db.QueryRow(`SELECT `+draftCols+` FROM drafts WHERE id = ?`, draftID))
	if err != nil {
		return nil, err
	}
	if d.State != "PENDING_REVIEW" && d.State != "SEND_FAILED" && d.State != "EXPIRED" {
		return nil, fmt.Errorf("draft in state %s cannot be sent", d.State)
	}
	dist := levenshteinRunes(d.GeneratedText, finalText)
	edited := 0
	if dist > 0 {
		edited = 1
	}
	hitsBytes, _ := json.Marshal(hits)
	now := nowMs()
	_, err = s.db.Exec(
		`UPDATE drafts SET state='SENDING', current_text=?, sanitize_hits_json=?, edited=?, edit_distance=?,
		 approval_sha256=?, approved_at_ms=?, send_error='', updated_at_ms=? WHERE id=?`,
		finalText, string(hitsBytes), edited, dist, approval.TextSha256, approval.ApprovedAt, now, draftID,
	)
	if err != nil {
		return nil, err
	}
	out, err := scanDraft(s.db.QueryRow(`SELECT `+draftCols+` FROM drafts WHERE id = ?`, draftID))
	if err == nil {
		if t, terr := s.getTaskLocked(out.TaskID); terr == nil {
			out.Task = t
		}
	}
	return out, err
}

func (s *Store) FinishDraftSend(draftID, newState, sentMessageID, sendErr string, sentAtMs int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := nowMs()
	var taskID string
	_ = tx.QueryRow(`SELECT task_id FROM drafts WHERE id = ?`, draftID).Scan(&taskID)
	if _, err := tx.Exec(
		`UPDATE drafts SET state=?, sent_message_id=?, sent_at_ms=?, send_error=?, updated_at_ms=? WHERE id=?`,
		newState, sentMessageID, sentAtMs, sendErr, now, draftID,
	); err != nil {
		return err
	}
	if newState == "SENT" {
		s.tryCloseTaskLocked(tx, taskID, now)
	}
	return tx.Commit()
}

func (s *Store) MarkDraftCopied(draftID, finalText string, hits []model.SanitizeHit) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	d, err := scanDraft(tx.QueryRow(`SELECT `+draftCols+` FROM drafts WHERE id = ?`, draftID))
	if err != nil {
		return err
	}
	dist := levenshteinRunes(d.GeneratedText, finalText)
	edited := 0
	if dist > 0 {
		edited = 1
	}
	hitsBytes, _ := json.Marshal(hits)
	now := nowMs()
	if _, err := tx.Exec(
		`UPDATE drafts SET state='COPIED', current_text=?, sanitize_hits_json=?, edited=?, edit_distance=?, updated_at_ms=? WHERE id=?`,
		finalText, string(hitsBytes), edited, dist, now, draftID,
	); err != nil {
		return err
	}
	s.tryCloseTaskLocked(tx, d.TaskID, now)
	return tx.Commit()
}

func (s *Store) DismissDraft(draftID, reason string, stopTracking bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(reason) == "" {
		return errors.New("dismiss reason is required")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := nowMs()
	var taskID string
	if err := tx.QueryRow(`SELECT task_id FROM drafts WHERE id = ?`, draftID).Scan(&taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE drafts SET state='DISMISSED', dismiss_reason=?, updated_at_ms=? WHERE id=?`, reason, now, draftID); err != nil {
		return err
	}
	if stopTracking {
		_, _ = tx.Exec(`UPDATE tasks SET state='CLOSED', updated_at_ms=? WHERE id=? AND state='TRACKING'`, now, taskID)
	}
	s.tryCloseTaskLocked(tx, taskID, now)
	return tx.Commit()
}

func (s *Store) ResolveUnknownDraft(draftID string, markSent bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := nowMs()
	var taskID, curState string
	if err := tx.QueryRow(`SELECT task_id, state FROM drafts WHERE id = ?`, draftID).Scan(&taskID, &curState); err != nil {
		return err
	}
	if curState != "SEND_UNKNOWN" {
		return fmt.Errorf("draft state is %s, want SEND_UNKNOWN", curState)
	}
	next := "SEND_FAILED"
	if markSent {
		next = "SENT"
	}
	if _, err := tx.Exec(`UPDATE drafts SET state=?, updated_at_ms=? WHERE id=?`, next, now, draftID); err != nil {
		return err
	}
	if markSent {
		s.tryCloseTaskLocked(tx, taskID, now)
	}
	return tx.Commit()
}

func (s *Store) ExpireStaleDrafts(now int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE drafts SET state='EXPIRED', updated_at_ms=? WHERE state='PENDING_REVIEW' AND expires_at_ms <= ?`, now, now)
	if err != nil {
		return 0, err
	}
	_, _ = s.db.Exec(`DELETE FROM outbound_echoes WHERE created_at_ms < ?`, now-24*3600*1000)
	return res.RowsAffected()
}

func (s *Store) tryCloseTaskLocked(tx *sql.Tx, taskID string, now int64) {
	if taskID == "" {
		return
	}
	var openCnt int
	_ = tx.QueryRow(
		`SELECT COUNT(1) FROM drafts WHERE task_id = ? AND state IN ('PENDING_REVIEW','SENDING','SEND_FAILED','SEND_UNKNOWN')`,
		taskID,
	).Scan(&openCnt)
	if openCnt == 0 {
		_, _ = tx.Exec(`UPDATE tasks SET state='CLOSED', updated_at_ms=? WHERE id=? AND state IN ('RESOLVED','FAILED','MANUAL')`, now, taskID)
	}
}

func (s *Store) GetCheckpoint(channelID string) (model.ChannelCheckpoint, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cp model.ChannelCheckpoint
	var okInt int
	err := s.db.QueryRow(`SELECT channel_id, last_event_at_ms, health_ok, health_reason, updated_at_ms FROM channel_checkpoints WHERE channel_id = ?`, channelID).
		Scan(&cp.ChannelID, &cp.LastEventAtMs, &okInt, &cp.HealthReason, &cp.UpdatedAtMs)
	if err != nil {
		return cp, false
	}
	cp.HealthOK = okInt != 0
	return cp, true
}

func (s *Store) UpdateChannelHealth(channelID string, ok bool, reason string) (recovered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var prevOK = 1
	_ = s.db.QueryRow(`SELECT health_ok FROM channel_checkpoints WHERE channel_id = ?`, channelID).Scan(&prevOK)
	okInt := 0
	if ok {
		okInt = 1
	}
	now := nowMs()
	_, _ = s.db.Exec(
		`INSERT INTO channel_checkpoints(channel_id, last_event_at_ms, health_ok, health_reason, updated_at_ms)
		 VALUES(?, 0, ?, ?, ?)
		 ON CONFLICT(channel_id) DO UPDATE SET health_ok=excluded.health_ok, health_reason=excluded.health_reason, updated_at_ms=excluded.updated_at_ms`,
		channelID, okInt, reason, now,
	)
	return prevOK == 0 && ok
}

func (s *Store) ListCheckpoints() ([]model.ChannelCheckpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT channel_id, last_event_at_ms, health_ok, health_reason, updated_at_ms FROM channel_checkpoints ORDER BY channel_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ChannelCheckpoint
	for rows.Next() {
		var cp model.ChannelCheckpoint
		var okInt int
		if err := rows.Scan(&cp.ChannelID, &cp.LastEventAtMs, &okInt, &cp.HealthReason, &cp.UpdatedAtMs); err != nil {
			return nil, err
		}
		cp.HealthOK = okInt != 0
		out = append(out, cp)
	}
	return out, nil
}

func levenshteinRunes(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := 0; j <= len(rb); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			m := curr[j-1] + 1
			if del := prev[j] + 1; del < m {
				m = del
			}
			if sub := prev[j-1] + cost; sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

// aggregateLocked creates or extends the sender's AGGREGATING task (sliding debounce window).
func (s *Store) aggregateLocked(tx *sql.Tx, ev model.IMEvent, routeName string, windowMs, maxWaitMs, now int64) (string, error) {
	var existingID, aggText, attJSON string
	var firstMs int64
	err := tx.QueryRow(
		`SELECT id, aggregated_text, attachments_json, debounce_first_ms FROM tasks
		 WHERE state = 'AGGREGATING' AND channel_id = ? AND chat_id = ? AND thread_id = ? AND sender_id = ?
		 LIMIT 1`,
		ev.ChannelID, ev.ChatID, ev.ThreadID, ev.Sender.UserID,
	).Scan(&existingID, &aggText, &attJSON, &firstMs)

	var taskID string
	if errors.Is(err, sql.ErrNoRows) {
		taskID = "tsk_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		firstMs = now
		expireMs := now + windowMs
		attBytes, _ := json.Marshal(ev.Attachments)
		_, err = tx.Exec(
			`INSERT INTO tasks(id, channel_id, chat_id, chat_name, thread_id, sender_id, sender_name, anchor_message_id,
			 route_name, state, debounce_first_ms, debounce_expire_ms, aggregated_text, attachments_json, created_at_ms, updated_at_ms)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 'AGGREGATING', ?, ?, ?, ?, ?, ?)`,
			taskID, ev.ChannelID, ev.ChatID, ev.ChatName, ev.ThreadID, ev.Sender.UserID, ev.Sender.Name, ev.MessageID,
			routeName, firstMs, expireMs, strings.TrimSpace(ev.TriggerText), string(attBytes), now, now,
		)
		if err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else {
		taskID = existingID
		expireMs := now + windowMs
		if capMs := firstMs + maxWaitMs; expireMs > capMs {
			expireMs = capMs
		}
		var atts []model.Attachment
		_ = json.Unmarshal([]byte(attJSON), &atts)
		atts = append(atts, ev.Attachments...)
		attBytes, _ := json.Marshal(atts)
		combined := strings.TrimSpace(aggText + "\n" + strings.TrimSpace(ev.TriggerText))
		_, err = tx.Exec(
			`UPDATE tasks SET debounce_expire_ms = ?, aggregated_text = ?, attachments_json = ?,
			 chat_name = CASE WHEN ? != '' THEN ? ELSE chat_name END, updated_at_ms = ?
			 WHERE id = ?`,
			expireMs, combined, string(attBytes), ev.ChatName, ev.ChatName, now, taskID,
		)
		if err != nil {
			return "", err
		}
	}

	return taskID, nil
}
