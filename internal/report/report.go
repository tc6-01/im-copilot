package report

import (
	"fmt"
	"strings"
	"time"

	"im-copilot/internal/model"
	"im-copilot/internal/sanitize"
)

// Build assembles a standardized, sanitized InvestigationReport with pre-rendered GFM Markdown.
func Build(t *model.Task, sanitizeProfile string, scanner *sanitize.Scanner) model.InvestigationReport {
	now := time.Now().UnixMilli()
	redact := func(s string) string {
		if scanner == nil || s == "" {
			return s
		}
		return scanner.Redact(sanitizeProfile, s)
	}

	summary := strings.TrimSpace(t.Summary)
	if summary == "" {
		summary = firstLine(t.AggregatedText, 30)
	}
	dateStr := time.UnixMilli(now).Format("2006-01-02")
	title := fmt.Sprintf("[排查记录] %s (%s)", redact(summary), dateStr)

	durSec := int64(0)
	if t.CreatedAtMs > 0 && now >= t.CreatedAtMs {
		durSec = (now - t.CreatedAtMs) / 1000
	}

	steps := make([]model.InvestigationStep, 0, len(t.L3Steps))
	for i, st := range t.L3Steps {
		no := st.StepNo
		if no <= 0 {
			no = i + 1
		}
		status := st.Status
		if status == "" {
			status = "info"
		}
		steps = append(steps, model.InvestigationStep{
			StepNo:  no,
			Action:  redact(st.Action),
			Source:  redact(st.Source),
			Finding: redact(st.Finding),
			Status:  status,
		})
	}

	var ctxLines []string
	for _, c := range t.Context {
		if len(ctxLines) >= 4 {
			break
		}
		if strings.TrimSpace(c.Text) != "" {
			ctxLines = append(ctxLines, fmt.Sprintf("%s: %s", c.Sender.Name, redact(firstLine(c.Text, 120))))
		}
	}

	rep := model.InvestigationReport{
		ReportID:        t.ID,
		Title:           title,
		GeneratedAtMs:   now,
		SanitizeProfile: sanitizeProfile,
		Meta: model.ReportMeta{
			ChannelID:    t.ChannelID,
			ChatName:     t.ChatName,
			AskerName:    t.SenderName,
			AskedAtMs:    t.CreatedAtMs,
			ExecutorID:   t.ExecutorID,
			AgentName:    t.TargetAgent,
			NativeTaskID: t.ExternalTaskID,
			DurationSec:  durSec,
		},
		Problem: model.ReportProblem{
			Summary:          redact(summary),
			OriginalQuestion: redact(t.AggregatedText),
			ContextExcerpt:   strings.Join(ctxLines, " | "),
		},
		Process: model.ReportProcess{
			Steps: steps,
		},
		Resolution: model.ReportResolution{
			RootCause:   redact(t.L3RootCause),
			Conclusion:  redact(t.L3Summary),
			Limitations: redact(t.L3Limitations),
		},
		References:  t.L3References,
		Attachments: t.Attachments,
	}
	rep.RenderedMarkdown = RenderMarkdown(rep)
	return rep
}

func RenderMarkdown(r model.InvestigationReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", r.Title)
	fmt.Fprintf(&b, "> **来源群聊**：%s ｜ **提问人**：%s ｜ **排查专家**：%s（耗时 %ds）\n\n",
		fallback(r.Meta.ChatName, r.Meta.ChannelID),
		fallback(r.Meta.AskerName, "群成员"),
		fallback(r.Meta.AgentName, r.Meta.ExecutorID),
		r.Meta.DurationSec,
	)

	b.WriteString("## 一、问题现象与上下文\n")
	fmt.Fprintf(&b, "- **核心诉求**：%s\n", r.Problem.Summary)
	fmt.Fprintf(&b, "- **原始提问**：%s\n", r.Problem.OriginalQuestion)
	if r.Problem.ContextExcerpt != "" {
		fmt.Fprintf(&b, "- **背景摘录**：%s\n", r.Problem.ContextExcerpt)
	}
	b.WriteString("\n")

	b.WriteString("## 二、排查过程与关键证据\n")
	if len(r.Process.Steps) == 0 {
		b.WriteString("- 下游未返回细分步骤，请参考下方结论。\n")
	} else {
		for _, st := range r.Process.Steps {
			src := ""
			if st.Source != "" {
				src = fmt.Sprintf("（`%s`）", st.Source)
			}
			fmt.Fprintf(&b, "%d. **[%s] %s**%s\n", st.StepNo, statusLabel(st.Status), st.Action, src)
			if st.Finding != "" {
				fmt.Fprintf(&b, "   - 发现与依据：%s\n", st.Finding)
			}
		}
	}
	b.WriteString("\n")

	b.WriteString("## 三、根因与处理结论\n")
	if r.Resolution.RootCause != "" {
		fmt.Fprintf(&b, "- **根因定位**：%s\n", r.Resolution.RootCause)
	}
	fmt.Fprintf(&b, "- **结论与建议**：%s\n", fallback(r.Resolution.Conclusion, "暂无明确结论"))
	if r.Resolution.Limitations != "" {
		fmt.Fprintf(&b, "- **排查边界说明**：%s\n", r.Resolution.Limitations)
	}

	if len(r.References) > 0 {
		b.WriteString("\n## 四、参考资料\n")
		for _, ref := range r.References {
			if ref.URL != "" {
				fmt.Fprintf(&b, "- [%s](%s)\n", fallback(ref.Title, ref.URL), ref.URL)
			} else if ref.Title != "" {
				fmt.Fprintf(&b, "- %s\n", ref.Title)
			}
		}
	}
	return b.String()
}

func statusLabel(s string) string {
	switch s {
	case "anomaly":
		return "异常"
	case "ok":
		return "正常"
	default:
		return "记录"
	}
}

func fallback(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func firstLine(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}
