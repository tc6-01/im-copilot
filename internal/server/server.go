package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"im-copilot/internal/config"
	"im-copilot/internal/engine"
	"im-copilot/internal/sanitize"
	"im-copilot/internal/store"
)

type Server struct {
	addr    string
	eng     *engine.Engine
	st      *store.Store
	scanner *sanitize.Scanner
	httpSrv *http.Server
}

func New(addr string, eng *engine.Engine, st *store.Store, scanner *sanitize.Scanner) (*Server, error) {
	if err := config.ValidateLoopbackListen(addr); err != nil {
		return nil, err
	}
	s := &Server{addr: addr, eng: eng, st: st, scanner: scanner}
	mux := http.NewServeMux()
	mux.Handle("GET /", staticHandler())
	mux.HandleFunc("GET /api/tasks", s.handleListTasks)
	mux.HandleFunc("GET /api/tasks/{id}", s.handleGetTask)
	mux.HandleFunc("POST /api/tasks/{id}/admission/supplement", s.handleAdmissionSupplement)
	mux.HandleFunc("POST /api/tasks/{id}/admission/recheck", s.handleAdmissionRecheck)
	mux.HandleFunc("POST /api/tasks/{id}/admission/release", s.handleAdmissionRelease)
	mux.HandleFunc("POST /api/tasks/{id}/close", s.handleCloseTask)
	mux.HandleFunc("POST /api/admission/dry-run", s.handleAdmissionDryRun)
	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("GET /api/events", s.handleSSE)
	mux.HandleFunc("GET /api/drafts", s.handleListDrafts)
	mux.HandleFunc("GET /api/tasks/ignored", s.handleListIgnored)
	mux.HandleFunc("POST /api/tasks/{id}/promote", s.handlePromote)
	mux.HandleFunc("POST /api/tasks/{id}/recreate-issue", s.handleRecreateIssue)
	mux.HandleFunc("POST /api/tasks/{id}/publish-report", s.handlePublishReport)
	mux.HandleFunc("POST /api/tasks/{id}/stop-tracking", s.handleStopTracking)
	mux.HandleFunc("POST /api/drafts/{id}/preview-sanitize", s.handlePreviewSanitize)
	mux.HandleFunc("POST /api/drafts/{id}/send", s.handleSendDraft)
	mux.HandleFunc("POST /api/drafts/{id}/mark-copied", s.handleMarkCopied)
	mux.HandleFunc("POST /api/drafts/{id}/dismiss", s.handleDismissDraft)
	mux.HandleFunc("POST /api/drafts/{id}/resolve-unknown", s.handleResolveUnknown)
	mux.HandleFunc("GET /api/attachments/{task_id}/{file}", s.handleAttachment)
	mux.HandleFunc("GET /api/health", s.handleHealth)

	s.httpSrv = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s, nil
}

func (s *Server) Start(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.httpSrv.Shutdown(shutCtx)
	}()
	err := s.httpSrv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Handler() http.Handler { return s.httpSrv.Handler }

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := s.eng.SubscribeSSE()
	defer unsub()

	_, _ = fmt.Fprintf(w, "event: connected\ndata: {}\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case ev := <-ch:
			b, _ := json.Marshal(ev.Payload)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, string(b))
			flusher.Flush()
		}
	}
}

func (s *Server) handleListDrafts(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	drafts, err := s.st.ListDrafts(state)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"drafts": drafts})
}

func (s *Server) handleListIgnored(w http.ResponseWriter, _ *http.Request) {
	tasks, err := s.st.ListTasksByStates("AUTO_IGNORED")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (s *Server) handlePromote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Intent string `json:"intent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	t, err := s.eng.PromoteIgnoredTask(r.Context(), r.PathValue("id"), body.Intent)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleRecreateIssue(w http.ResponseWriter, r *http.Request) {
	t, err := s.eng.RecreateIssue(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handlePublishReport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SinkID       string `json:"sink_id"`
		TargetFolder string `json:"target_folder"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	res, err := s.eng.PublishTaskReport(r.Context(), r.PathValue("id"), body.SinkID, body.TargetFolder)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStopTracking(w http.ResponseWriter, r *http.Request) {
	t, err := s.eng.StopTracking(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handlePreviewSanitize(w http.ResponseWriter, r *http.Request) {
	d, err := s.st.GetDraft(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	hits := s.scanner.Scan(d.SanitizeProfile, body.Text)
	writeJSON(w, http.StatusOK, map[string]any{"hits": hits})
}

func (s *Server) handleSendDraft(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text        string `json:"text"`
		ConfirmWarn bool   `json:"confirm_warn"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	d, err := s.eng.SendDraft(r.Context(), r.PathValue("id"), body.Text, body.ConfirmWarn)
	if err != nil {
		var warnErr *engine.WarnConfirmationError
		if errors.As(err, &warnErr) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "WARN_CONFIRMATION_REQUIRED",
				"hits":  warnErr.Hits,
			})
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleMarkCopied(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	d, err := s.eng.MarkDraftCopied(r.PathValue("id"), body.Text)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleDismissDraft(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason       string `json:"reason"`
		StopTracking bool   `json:"stop_tracking"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	d, err := s.eng.DismissDraft(r.PathValue("id"), body.Reason, body.StopTracking)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleResolveUnknown(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MarkSent bool `json:"mark_sent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	d, err := s.eng.ResolveUnknownDraft(r.PathValue("id"), body.MarkSent)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleAttachment(w http.ResponseWriter, r *http.Request) {
	taskSeg := filepath.Base(r.PathValue("task_id"))
	fileSeg := filepath.Base(r.PathValue("file"))
	if strings.Contains(taskSeg, "..") || strings.Contains(fileSeg, "..") {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	candidates := []string{
		filepath.Join(s.eng.DataDir(), "attachments", taskSeg, "files", fileSeg),
		filepath.Join(s.eng.DataDir(), "attachments", taskSeg, fileSeg),
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			http.ServeFile(w, r, p)
			return
		}
	}
	http.NotFound(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.eng.HealthSnapshot(r.Context()))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}
