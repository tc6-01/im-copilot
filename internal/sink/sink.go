package sink

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"im-copilot/internal/cliexec"
	"im-copilot/internal/model"
)

type PublishRequest struct {
	ExistingDocID string                    `json:"existing_doc_id,omitempty"`
	TargetFolder  string                    `json:"target_folder,omitempty"`
	Report        model.InvestigationReport `json:"report"`
}

type PublishResult struct {
	DocID string `json:"doc_id"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

type ReportSink interface {
	AdapterType() string
	SinkID() string
	Publish(ctx context.Context, req PublishRequest) (PublishResult, error)
	Health(ctx context.Context) model.HealthStatus
}

// NoopSink keeps the investigation process in-place without publishing external documents.
type NoopSink struct{}

func (NoopSink) AdapterType() string { return "noop" }
func (NoopSink) SinkID() string      { return "noop" }
func (NoopSink) Publish(_ context.Context, req PublishRequest) (PublishResult, error) {
	return PublishResult{Title: req.Report.Title}, nil
}
func (NoopSink) Health(_ context.Context) model.HealthStatus { return model.HealthStatus{OK: true} }

// FeishuDocSink publishes InvestigationReport.RenderedMarkdown via lark-cli docs +create / +update.
type FeishuDocSink struct {
	sinkID       string
	bin          string
	folderToken  string
	runner       *cliexec.Runner
}

func NewFeishuDoc(sinkID string, cfg map[string]string, runner *cliexec.Runner) *FeishuDocSink {
	bin := strings.TrimSpace(cfg["bin"])
	if bin == "" {
		bin = "lark-cli"
	}
	return &FeishuDocSink{
		sinkID:      sinkID,
		bin:         bin,
		folderToken: strings.TrimSpace(cfg["folder_token"]),
		runner:      runner,
	}
}

func (f *FeishuDocSink) AdapterType() string { return "feishu-doc" }
func (f *FeishuDocSink) SinkID() string      { return f.sinkID }

func (f *FeishuDocSink) Publish(ctx context.Context, req PublishRequest) (PublishResult, error) {
	if req.ExistingDocID != "" {
		res, err := f.runner.Run(ctx, cliexec.RunSpec{
			Bin:     f.bin,
			Args:    []string{"docs", "+update", "--doc", req.ExistingDocID, "--mode", "overwrite", "--markdown", "-", "--as", "user", "--format", "json"},
			Stdin:   []byte(req.Report.RenderedMarkdown),
			Timeout: 30 * time.Second,
		})
		if err == nil {
			docID, url := extractDocIDAndURL(res.Stdout)
			if docID == "" {
				docID = req.ExistingDocID
			}
			return PublishResult{DocID: docID, URL: url, Title: req.Report.Title}, nil
		}
	}

	args := []string{"docs", "+create", "--title", req.Report.Title, "--markdown", "-", "--as", "user", "--format", "json"}
	folder := strings.TrimSpace(req.TargetFolder)
	if folder == "" {
		folder = f.folderToken
	}
	if folder != "" {
		args = append(args, "--folder-token", folder)
	}
	res, err := f.runner.Run(ctx, cliexec.RunSpec{
		Bin:     f.bin,
		Args:    args,
		Stdin:   []byte(req.Report.RenderedMarkdown),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return PublishResult{}, err
	}
	docID, url := extractDocIDAndURL(res.Stdout)
	if url == "" && docID == "" {
		return PublishResult{}, fmt.Errorf("feishu-doc publish returned no doc_id or url")
	}
	return PublishResult{DocID: docID, URL: url, Title: req.Report.Title}, nil
}

func (f *FeishuDocSink) Health(ctx context.Context) model.HealthStatus {
	if _, err := f.runner.Run(ctx, cliexec.RunSpec{
		Bin:     f.bin,
		Args:    []string{"auth", "status"},
		Timeout: 10 * time.Second,
	}); err != nil {
		return model.HealthStatus{OK: false, Reason: err.Error()}
	}
	return model.HealthStatus{OK: true}
}

// DingTalkDocSink publishes InvestigationReport.RenderedMarkdown via dws doc create / update.
type DingTalkDocSink struct {
	sinkID  string
	bin     string
	profile string
	runner  *cliexec.Runner
}

func NewDingTalkDoc(sinkID string, cfg map[string]string, runner *cliexec.Runner) *DingTalkDocSink {
	bin := strings.TrimSpace(cfg["bin"])
	if bin == "" {
		bin = "dws"
	}
	return &DingTalkDocSink{
		sinkID:  sinkID,
		bin:     bin,
		profile: strings.TrimSpace(cfg["profile"]),
		runner:  runner,
	}
}

func (d *DingTalkDocSink) AdapterType() string { return "dingtalk-doc" }
func (d *DingTalkDocSink) SinkID() string      { return d.sinkID }

func (d *DingTalkDocSink) Publish(ctx context.Context, req PublishRequest) (PublishResult, error) {
	args := []string{"doc", "create", "--title", req.Report.Title, "-f", "json"}
	if d.profile != "" {
		args = append(args, "--profile", d.profile)
	}
	res, err := d.runner.Run(ctx, cliexec.RunSpec{
		Bin:     d.bin,
		Args:    args,
		Stdin:   []byte(req.Report.RenderedMarkdown),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return PublishResult{}, err
	}
	docID, url := extractDocIDAndURL(res.Stdout)
	return PublishResult{DocID: docID, URL: url, Title: req.Report.Title}, nil
}

func (d *DingTalkDocSink) Health(ctx context.Context) model.HealthStatus {
	args := []string{"auth", "status", "-f", "json"}
	if d.profile != "" {
		args = append(args, "--profile", d.profile)
	}
	if _, err := d.runner.Run(ctx, cliexec.RunSpec{Bin: d.bin, Args: args, Timeout: 10 * time.Second}); err != nil {
		return model.HealthStatus{OK: false, Reason: err.Error()}
	}
	return model.HealthStatus{OK: true}
}

// WebhookSink posts standardized PublishRequest JSON to any external bridge (Google Drive, Shimo, Tencent Docs, etc.).
type WebhookSink struct {
	adapterType string
	sinkID      string
	endpoint    string
	bearerToken string
	client      *http.Client
}

func NewWebhook(adapterType, sinkID string, cfg map[string]string) *WebhookSink {
	return &WebhookSink{
		adapterType: adapterType,
		sinkID:      sinkID,
		endpoint:    strings.TrimSpace(cfg["webhook_url"]),
		bearerToken: strings.TrimSpace(cfg["bearer_token"]),
		client:      &http.Client{Timeout: 25 * time.Second},
	}
}

func (w *WebhookSink) AdapterType() string { return w.adapterType }
func (w *WebhookSink) SinkID() string      { return w.sinkID }

func (w *WebhookSink) Publish(ctx context.Context, req PublishRequest) (PublishResult, error) {
	if w.endpoint == "" {
		return PublishResult{}, fmt.Errorf("sink %s missing webhook_url", w.sinkID)
	}
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, w.endpoint, bytes.NewReader(body))
	if err != nil {
		return PublishResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if w.bearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+w.bearerToken)
	}
	resp, err := w.client.Do(httpReq)
	if err != nil {
		return PublishResult{}, err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PublishResult{}, fmt.Errorf("sink webhook HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var out PublishResult
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return PublishResult{}, err
	}
	if out.Title == "" {
		out.Title = req.Report.Title
	}
	return out, nil
}

func (w *WebhookSink) Health(_ context.Context) model.HealthStatus {
	if w.endpoint == "" {
		return model.HealthStatus{OK: false, Reason: "MISSING_WEBHOOK_URL"}
	}
	return model.HealthStatus{OK: true}
}

func extractDocIDAndURL(raw []byte) (string, string) {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return "", ""
	}
	find := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
		return ""
	}
	docID := find(root, "doc_id", "document_id", "docId", "token", "id")
	url := find(root, "url", "doc_url", "docUrl", "link")
	if data, ok := root["data"].(map[string]any); ok {
		if docID == "" {
			docID = find(data, "doc_id", "document_id", "docId", "token", "id")
		}
		if url == "" {
			url = find(data, "url", "doc_url", "docUrl", "link")
		}
	}
	return docID, url
}
