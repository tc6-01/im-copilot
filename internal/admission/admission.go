// Package admission holds the pure, side-effect-free parts of the admission gate:
// deterministic pre-checks, normalization of the LLM verdict, the next-step decision,
// and text templates. The engine owns persistence, IM I/O and state transitions.
package admission

import (
	"fmt"
	"strings"
	"time"

	"im-copilot/internal/config"
	"im-copilot/internal/llm"
	"im-copilot/internal/model"
)

// Decisions produced by Decide.
const (
	DecisionDispatch = "dispatch" // 通过 → 直接派单
	DecisionConfirm  = "confirm"  // 通过但需人工确认放行（on_pass=confirm 或置信度不足）
	DecisionAsk      = "ask"      // 缺项 → 追问
	DecisionHandoff  = "handoff"  // 超轮次 / 校验降级 → 转人工
)

// Specs converts a rule into the LLM-facing item specs.
func Specs(rule *config.AdmissionRule) []llm.AdmissionItemSpec {
	out := make([]llm.AdmissionItemSpec, 0, len(rule.Items))
	for _, it := range rule.Items {
		out = append(out, llm.AdmissionItemSpec{
			Key: it.Key, Label: it.Label, Description: it.Description, Examples: it.Examples, Required: it.IsRequired(),
		})
	}
	return out
}

// Precheck runs deterministic checks (regex patterns, attachment presence). Returns key -> evidence.
func Precheck(rule *config.AdmissionRule, corpus string, attachments []model.Attachment) map[string]string {
	out := map[string]string{}
	for _, it := range rule.Items {
		if it.SatisfiedByAttachment && len(attachments) > 0 {
			a := attachments[0]
			out[it.Key] = fmt.Sprintf("附件：%s", fallback(a.Name, a.Type))
			continue
		}
		if m := it.Match(corpus); m != "" {
			out[it.Key] = clip(m, 40)
		}
	}
	return out
}

// AllRequiredSatisfied reports whether the deterministic pre-check alone already passes the rule.
func AllRequiredSatisfied(rule *config.AdmissionRule, pre map[string]string) bool {
	for _, it := range rule.Items {
		if it.IsRequired() {
			if _, ok := pre[it.Key]; !ok {
				return false
			}
		}
	}
	return true
}

// Finalize merges deterministic and LLM verdicts into one authoritative check. The LLM's own
// "passed" flag is never trusted: passed is recomputed from item statuses against the rule.
func Finalize(ruleName string, rule *config.AdmissionRule, pre map[string]string, res *llm.AdmissionResult, llmErr error, round int, trigger, askerName string) model.AdmissionCheck {
	verdicts := map[string]llm.AdmissionItemVerdict{}
	if res != nil {
		for _, v := range res.Items {
			verdicts[v.Key] = v
		}
	}
	chk := model.AdmissionCheck{
		Round: round, Trigger: trigger, RuleName: ruleName, CreatedAtMs: time.Now().UnixMilli(),
	}
	passed := true
	for _, it := range rule.Items {
		item := model.AdmissionItem{Key: it.Key, Label: it.Label, Required: it.IsRequired(), Status: model.ItemMissing}
		if ev, ok := pre[it.Key]; ok {
			item.Status, item.Evidence = model.ItemSatisfied, ev
			item.Source = "pattern"
			if strings.HasPrefix(ev, "附件：") {
				item.Source = "attachment"
			}
		} else if v, ok := verdicts[it.Key]; ok {
			switch v.Status {
			case model.ItemSatisfied, model.ItemPartial:
				item.Status = v.Status
				item.Evidence = clip(v.Evidence, 60)
			}
			item.Source = "llm"
		}
		if item.Required && item.Status != model.ItemSatisfied {
			passed = false
			chk.Missing = append(chk.Missing, it.Key)
		}
		chk.Items = append(chk.Items, item)
	}
	chk.Passed = passed

	switch {
	case res != nil:
		chk.Confidence = clamp01(res.Confidence)
		chk.Reason = strings.TrimSpace(res.Reason)
		chk.UnrelatedSupplementIDs = res.UnrelatedSupplementIDs
		if !passed {
			chk.Question = strings.TrimSpace(res.Question)
		}
		// LLM claimed pass but items disagree (or vice versa): trust items, lower confidence.
		if res.Passed != passed {
			chk.Confidence = clamp01(chk.Confidence * 0.6)
			if chk.Reason == "" {
				chk.Reason = "AI 结论与逐项判定不一致，已按逐项结果处理"
			}
		}
	case passed:
		chk.Confidence = 1
		chk.Reason = "确定性校验已覆盖全部必填要素"
	default:
		chk.Degraded = true
		chk.Reason = "AI 准入校验不可用"
		if llmErr != nil {
			chk.Reason += "：" + clip(llmErr.Error(), 120)
		}
	}
	if !passed && chk.Question == "" {
		chk.Question = FallbackQuestion(rule, chk.Items, round, askerName)
	}
	if !passed && rule.QuestionPrefix != "" && !strings.HasPrefix(chk.Question, rule.QuestionPrefix) {
		chk.Question = rule.QuestionPrefix + chk.Question
	}
	return chk
}

// Decide maps a finalized check + rule + asks-so-far into the next step.
func Decide(rule *config.AdmissionRule, chk model.AdmissionCheck, asksSoFar int) string {
	if chk.Passed {
		if rule.OnPass == "confirm" || chk.Confidence < rule.MinConfidence {
			return DecisionConfirm
		}
		return DecisionDispatch
	}
	if chk.Degraded || asksSoFar >= rule.MaxRounds {
		return DecisionHandoff
	}
	return DecisionAsk
}

// FallbackQuestion renders a deterministic reminder listing only the unsatisfied required items.
func FallbackQuestion(rule *config.AdmissionRule, items []model.AdmissionItem, round int, askerName string) string {
	byKey := map[string]config.AdmissionRequirement{}
	for _, it := range rule.Items {
		byKey[it.Key] = it
	}
	var b strings.Builder
	if askerName != "" {
		fmt.Fprintf(&b, "@%s ", askerName)
	}
	if round >= 2 {
		b.WriteString("还差以下信息，补充后我马上安排排查：\n")
	} else {
		b.WriteString("收到～为了尽快定位，麻烦补充一下：\n")
	}
	n := 0
	for _, it := range items {
		if !it.Required || it.Status == model.ItemSatisfied {
			continue
		}
		n++
		req := byKey[it.Key]
		line := fmt.Sprintf("%d. %s", n, it.Label)
		if it.Status == model.ItemPartial {
			line += "（目前信息还不够具体）"
		}
		if len(req.Examples) > 0 {
			line += "，例如：" + req.Examples[0]
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimSpace(b.String())
}

// DispatchSection renders the admission checklist appended to the downstream task body.
func DispatchSection(t *model.Task) string {
	if t.AdmissionLast == nil && t.AdmissionStatus == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n### 准入校验\n")
	fmt.Fprintf(&b, "- 规则：`%s`，结论：%s\n", fallback(t.AdmissionRule, "-"), StatusLabel(t.AdmissionStatus))
	if c := t.AdmissionLast; c != nil {
		for _, it := range c.Items {
			mark := "✅"
			if it.Status != model.ItemSatisfied {
				mark = "❌"
			}
			ev := it.Evidence
			if ev == "" {
				ev = "未提供"
			}
			fmt.Fprintf(&b, "- %s %s：%s\n", mark, it.Label, ev)
		}
	}
	return b.String()
}

func StatusLabel(s string) string {
	switch s {
	case model.AdmissionPassed:
		return "通过"
	case model.AdmissionBypassed:
		return "人工跳过准入"
	case model.AdmissionTimeout:
		return "等待超时后放行"
	case model.AdmissionMissing:
		return "缺项"
	case model.AdmissionNeedsHuman:
		return "待人工裁决"
	case model.AdmissionChecking:
		return "校验中"
	}
	return "-"
}

func clamp01(f float64) float64 {
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

func fallback(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
