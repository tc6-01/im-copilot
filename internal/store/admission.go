package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"im-copilot/internal/model"
)

func (s *Store) migrateAdmission() error {
	cols := []struct{ name, ddl string }{
		{"admission_rule", "TEXT NOT NULL DEFAULT ''"},
		{"admission_status", "TEXT NOT NULL DEFAULT ''"},
		{"admission_asks", "INTEGER NOT NULL DEFAULT 0"},
		{"admission_round", "INTEGER NOT NULL DEFAULT 0"},
		{"admission_last_json", "TEXT NOT NULL DEFAULT ''"},
		{"awaiting_cursor_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"admission_deadline_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"reminder_message_id", "TEXT NOT NULL DEFAULT ''"},
	}
	existing := map[string]bool{}
	rows, err := s.db.Query(`PRAGMA table_info(tasks)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	rows.Close()
	for _, c := range cols {
		if existing[c.name] {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE tasks ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
			return fmt.Errorf("migrate tasks.%s: %w", c.name, err)
		}
	}
	_, err = s.db.Exec(`
CREATE INDEX IF NOT EXISTS idx_tasks_awaiting ON tasks(channel_id, chat_id, sender_id) WHERE state = 'AWAITING_INFO';

-- Admission timeline: checks / reminders / supplements / human decisions.
CREATE TABLE IF NOT EXISTS admission_events (
    id             TEXT PRIMARY KEY,
    task_id        TEXT NOT NULL REFERENCES tasks(id),
    kind           TEXT NOT NULL,
    status         TEXT NOT NULL DEFAULT '',
    source         TEXT NOT NULL DEFAULT '',
    message_id     TEXT NOT NULL DEFAULT '',
    sender_id      TEXT NOT NULL DEFAULT '',
    sender_name    TEXT NOT NULL DEFAULT '',
    text           TEXT NOT NULL DEFAULT '',
    check_json     TEXT NOT NULL DEFAULT '',
    raw_event_json TEXT NOT NULL DEFAULT '',
    created_at_ms  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_admission_events_task ON admission_events(task_id, created_at_ms);
-- Same IM message can be supplied to a task only once (mention stream + poller + catch-up overlap).
CREATE UNIQUE INDEX IF NOT EXISTS uq_admission_supplement_msg ON admission_events(task_id, message_id)
    WHERE kind = 'supplement' AND message_id != '';
`)
	return err
}

func newID(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
}

// matchAwaitingLocked implements the anti-mismatch policy for IM supplements arriving as mentions:
//  1. quote-reply to the task's anchor or reminder message (any sender) — strongest signal;
//  2. otherwise same channel + chat + thread + sender, most recently awaiting task wins.
func (s *Store) matchAwaitingLocked(tx *sql.Tx, ev model.IMEvent) (string, bool, error) {
	var id string
	if q := strings.TrimSpace(ev.QuotedMessageID); q != "" {
		err := tx.QueryRow(
			`SELECT id FROM tasks WHERE state IN ('AWAITING_INFO','ADMISSION_CHECKING','PENDING_ADMISSION') AND channel_id = ? AND chat_id = ?
			 AND (anchor_message_id = ? OR (reminder_message_id != '' AND reminder_message_id = ?))
			 ORDER BY updated_at_ms DESC LIMIT 1`,
			ev.ChannelID, ev.ChatID, q, q,
		).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	err := tx.QueryRow(
		`SELECT id FROM tasks WHERE state IN ('AWAITING_INFO','ADMISSION_CHECKING','PENDING_ADMISSION') AND channel_id = ? AND chat_id = ? AND thread_id = ? AND sender_id = ?
		 ORDER BY updated_at_ms DESC LIMIT 1`,
		ev.ChannelID, ev.ChatID, ev.ThreadID, ev.Sender.UserID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// attachMentionSupplementLocked records the supplement and claims the task for a re-check.
// It returns true only when this call moved the task into ADMISSION_CHECKING (so exactly one
// caller enqueues it); a task already being checked picks the supplement up afterwards.
func (s *Store) attachMentionSupplementLocked(tx *sql.Tx, taskID string, ev model.IMEvent, now int64) (bool, error) {
	raw, _ := json.Marshal(ev)
	if _, err := tx.Exec(
		`INSERT INTO admission_events(id, task_id, kind, status, source, message_id, sender_id, sender_name, text, raw_event_json, created_at_ms)
		 VALUES(?, ?, 'supplement', 'pending', 'mention', ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		newID("adm_"), taskID, ev.MessageID, ev.Sender.UserID, ev.Sender.Name, strings.TrimSpace(ev.TriggerText), string(raw), now,
	); err != nil {
		return false, err
	}
	if len(ev.Attachments) > 0 {
		var attJSON string
		_ = tx.QueryRow(`SELECT attachments_json FROM tasks WHERE id = ?`, taskID).Scan(&attJSON)
		var atts []model.Attachment
		_ = json.Unmarshal([]byte(attJSON), &atts)
		atts = append(atts, ev.Attachments...)
		b, _ := json.Marshal(atts)
		if _, err := tx.Exec(`UPDATE tasks SET attachments_json = ? WHERE id = ?`, string(b), taskID); err != nil {
			return false, err
		}
	}
	res, err := tx.Exec(
		`UPDATE tasks SET state = 'ADMISSION_CHECKING', admission_status = 'checking', updated_at_ms = ?
		 WHERE id = ? AND state IN ('AWAITING_INFO','PENDING_ADMISSION')`,
		now, taskID,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// AddSupplements records supplements from the poller or manual input. Duplicate message IDs are skipped.
// Returns the number of newly inserted supplements.
func (s *Store) AddSupplements(taskID string, sups []model.AdmissionEvent) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := nowMs()
	inserted := 0
	for _, sp := range sups {
		if strings.TrimSpace(sp.Text) == "" {
			continue
		}
		ts := sp.CreatedAtMs
		if ts <= 0 {
			ts = now
		}
		res, err := tx.Exec(
			`INSERT INTO admission_events(id, task_id, kind, status, source, message_id, sender_id, sender_name, text, created_at_ms)
			 VALUES(?, ?, 'supplement', 'pending', ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			newID("adm_"), taskID, sp.Source, sp.MessageID, sp.SenderID, sp.SenderName, strings.TrimSpace(sp.Text), ts,
		)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			inserted++
		}
	}
	return inserted, tx.Commit()
}

// TransitionState is a compare-and-set on tasks.state. It returns false when the task is not in any of `from`.
func (s *Store) TransitionState(taskID string, from []string, to string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ph := make([]string, len(from))
	args := []any{to, nowMs(), taskID}
	for i, f := range from {
		ph[i] = "?"
		args = append(args, f)
	}
	res, err := s.db.Exec(`UPDATE tasks SET state = ?, updated_at_ms = ? WHERE id = ? AND state IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SaveTaskIfState persists the task only if its current DB state equals expect.
func (s *Store) SaveTaskIfState(t *model.Task, expect string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveTaskWhere(s.db, t, expect)
}

const admissionEventCols = `id, task_id, kind, status, source, message_id, sender_id, sender_name, text, check_json, raw_event_json, created_at_ms`

func scanAdmissionEvent(sc interface{ Scan(...any) error }) (*model.AdmissionEvent, error) {
	var e model.AdmissionEvent
	var checkJSON, rawJSON string
	if err := sc.Scan(&e.ID, &e.TaskID, &e.Kind, &e.Status, &e.Source, &e.MessageID, &e.SenderID, &e.SenderName, &e.Text, &checkJSON, &rawJSON, &e.CreatedAtMs); err != nil {
		return nil, err
	}
	if checkJSON != "" {
		var c model.AdmissionCheck
		if json.Unmarshal([]byte(checkJSON), &c) == nil {
			e.Check = &c
		}
	}
	if rawJSON != "" {
		var ev model.IMEvent
		if json.Unmarshal([]byte(rawJSON), &ev) == nil {
			e.RawEvent = &ev
		}
	}
	return &e, nil
}

func (s *Store) listAdmissionEventsLocked(where string, args ...any) ([]*model.AdmissionEvent, error) {
	rows, err := s.db.Query(`SELECT `+admissionEventCols+` FROM admission_events WHERE `+where+` ORDER BY created_at_ms ASC, rowid ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.AdmissionEvent
	for rows.Next() {
		e, err := scanAdmissionEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *Store) ListAdmissionEvents(taskID string) ([]*model.AdmissionEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listAdmissionEventsLocked(`task_id = ?`, taskID)
}

func (s *Store) ListPendingSupplements(taskID string) ([]*model.AdmissionEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listAdmissionEventsLocked(`task_id = ? AND kind = 'supplement' AND status = 'pending'`, taskID)
}

func (s *Store) MarkSupplements(ids []string, status string) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ph := make([]string, len(ids))
	args := []any{status}
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	_, err := s.db.Exec(`UPDATE admission_events SET status = ? WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
	return err
}

func (s *Store) AppendAdmissionEvent(e *model.AdmissionEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.ID == "" {
		e.ID = newID("adm_")
	}
	if e.CreatedAtMs == 0 {
		e.CreatedAtMs = nowMs()
	}
	checkJSON := ""
	if e.Check != nil {
		b, _ := json.Marshal(e.Check)
		checkJSON = string(b)
	}
	_, err := s.db.Exec(
		`INSERT INTO admission_events(id, task_id, kind, status, source, message_id, sender_id, sender_name, text, check_json, created_at_ms)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.TaskID, e.Kind, e.Status, e.Source, e.MessageID, e.SenderID, e.SenderName, e.Text, checkJSON, e.CreatedAtMs,
	)
	return err
}

// ListAwaitingDue returns AWAITING_INFO tasks whose supplement poll is due or whose admission deadline has passed.
func (s *Store) ListAwaitingDue(now int64) ([]*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE state = 'AWAITING_INFO' AND (next_poll_at_ms <= ? OR (admission_deadline_ms > 0 AND admission_deadline_ms <= ?))`, now, now)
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

// DetachSupplementAsNewTask re-ingests a mention supplement judged unrelated as a brand-new AGGREGATING task.
func (s *Store) DetachSupplementAsNewTask(supplementID, routeName string, windowMs, maxWaitMs int64) (*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	e, err := scanAdmissionEvent(tx.QueryRow(`SELECT `+admissionEventCols+` FROM admission_events WHERE id = ?`, supplementID))
	if err != nil {
		return nil, err
	}
	if e.RawEvent == nil {
		return nil, errors.New("supplement has no raw IM event to detach")
	}
	taskID, err := s.aggregateLocked(tx, *e.RawEvent, routeName, windowMs, maxWaitMs, nowMs())
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE admission_events SET status = 'detached' WHERE id = ?`, supplementID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE task_events SET task_id = ? WHERE idempotency_key = ?`, taskID, e.RawEvent.IdempotencyKey); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.getTaskLocked(taskID)
}

func (s *Store) SupersedePendingDraftsOfKind(taskID, kind string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE drafts SET state = 'SUPERSEDED', updated_at_ms = ? WHERE task_id = ? AND kind = ? AND state = 'PENDING_REVIEW'`, nowMs(), taskID, kind)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) SetReminderMessage(taskID, messageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE tasks SET reminder_message_id = ?, updated_at_ms = ? WHERE id = ?`, messageID, nowMs(), taskID)
	return err
}

// TaskFilter drives the inbox list.
type TaskFilter struct {
	States []string
	Query  string
	Limit  int
}

func (s *Store) ListTasks(f TaskFilter) ([]*model.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var conds []string
	var args []any
	if len(f.States) > 0 {
		ph := make([]string, len(f.States))
		for i, st := range f.States {
			ph[i] = "?"
			args = append(args, st)
		}
		conds = append(conds, `state IN (`+strings.Join(ph, ",")+`)`)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.ReplaceAll(strings.ReplaceAll(q, "%", ""), "_", "") + "%"
		conds = append(conds, `(aggregated_text LIKE ? OR summary LIKE ? OR chat_name LIKE ? OR sender_name LIKE ? OR id LIKE ? OR external_task_id LIKE ?)`)
		args = append(args, like, like, like, like, like, like)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks`+where+fmt.Sprintf(` ORDER BY updated_at_ms DESC LIMIT %d`, limit), args...)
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

func (s *Store) ListDraftsByTask(taskID string) ([]*model.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+draftCols+` FROM drafts WHERE task_id = ? ORDER BY created_at_ms DESC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Draft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// DraftStats aggregates per-task pending draft counts and sanitize hit counts for the inbox badges.
type DraftStats struct {
	Pending      int `json:"pending"`
	RiskHits     int `json:"risk_hits"`
	Sent         int `json:"sent"`
	UnknownOrErr int `json:"unknown_or_failed"`
}

func (s *Store) DraftStatsByTask() (map[string]DraftStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT task_id, state, sanitize_hits_json FROM drafts WHERE updated_at_ms >= ?`, nowMs()-14*24*3600*1000)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]DraftStats{}
	for rows.Next() {
		var tid, st, hits string
		if err := rows.Scan(&tid, &st, &hits); err != nil {
			return nil, err
		}
		ds := out[tid]
		switch st {
		case "PENDING_REVIEW":
			ds.Pending++
			var h []model.SanitizeHit
			_ = json.Unmarshal([]byte(hits), &h)
			ds.RiskHits += len(h)
		case "SENT", "COPIED":
			ds.Sent++
		case "SEND_UNKNOWN", "SEND_FAILED":
			ds.UnknownOrErr++
		}
		out[tid] = ds
	}
	return out, nil
}
