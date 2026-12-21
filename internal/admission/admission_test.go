package admission

import (
	"errors"
	"strings"
	"testing"

	"im-copilot/internal/config"
	"im-copilot/internal/llm"
	"im-copilot/internal/model"
)

func testRule(t *testing.T) *config.AdmissionRule {
	t.Helper()
	cfg, err := config.Parse([]byte(`
version: "1.2"
channels: { c: { adapter: "dingtalk-dws", enabled: true } }
executors: { e: { adapter: "multica-mcp" } }
admission_rules:
  incident:
    min_confidence: 0.7
    items:
      - { key: version, label: "版本/环境", examples: ["co-1.8-delivery"], patterns: ['(?i)co-\d\.\d+'] }
      - { key: repro, label: "复现步骤", examples: ["打开文件 → 点导出"] }
      - { key: evidence, label: "报错截图或日志", satisfied_by_attachment: true }
      - { key: note, label: "备注", required: false }
`))
	if err != nil {
		t.Fatal(err)
	}
	r, _ := cfg.AdmissionRuleByName("incident")
	return r
}

func TestPrecheckPatternsAndAttachments(t *testing.T) {
	rule := testRule(t)
	pre := Precheck(rule, "环境 co-1.8 导出 PDF 报错", []model.Attachment{{Type: "image", Name: "err.png"}})
	if pre["version"] != "co-1.8" || !strings.Contains(pre["evidence"], "err.png") {
		t.Fatalf("unexpected precheck: %+v", pre)
	}
	if _, ok := pre["repro"]; ok || AllRequiredSatisfied(rule, pre) {
		t.Fatal("repro must not be pre-satisfied")
	}
}

func TestFinalizeNeverTrustsLLMPassedFlag(t *testing.T) {
	rule := testRule(t)
	res := &llm.AdmissionResult{
		Passed: true, Confidence: 0.9, Question: "",
		Items: []llm.AdmissionItemVerdict{
			{Key: "version", Status: "satisfied", Evidence: "co-1.8"},
			{Key: "repro", Status: "partial", Evidence: "之前好好的"},
			// evidence omitted -> missing
		},
	}
	chk := Finalize("incident", rule, map[string]string{}, res, nil, 1, "initial", "张三")
	if chk.Passed {
		t.Fatal("partial/missing required items must fail the gate even if LLM says passed")
	}
	if strings.Join(chk.Missing, ",") != "repro,evidence" {
		t.Fatalf("missing = %v", chk.Missing)
	}
	if chk.Confidence >= 0.9 {
		t.Fatalf("confidence should be discounted on disagreement, got %v", chk.Confidence)
	}
	if !strings.Contains(chk.Question, "复现步骤") || !strings.Contains(chk.Question, "报错截图或日志") || strings.Contains(chk.Question, "版本/环境") {
		t.Fatalf("fallback question should list only missing items: %q", chk.Question)
	}
	if Decide(rule, chk, 0) != DecisionAsk || Decide(rule, chk, 2) != DecisionHandoff {
		t.Fatal("decide: missing items should ask until max_rounds then hand off")
	}
}

func TestFinalizeDegradedAndDeterministicPass(t *testing.T) {
	rule := testRule(t)
	chk := Finalize("incident", rule, map[string]string{"version": "co-1.8"}, nil, errors.New("LLM_API_KEY is not set"), 1, "initial", "")
	if chk.Passed || !chk.Degraded || Decide(rule, chk, 0) != DecisionHandoff {
		t.Fatalf("LLM outage must hand off to a human, got %+v", chk)
	}
	all := map[string]string{"version": "co-1.8", "repro": "x", "evidence": "附件：a.png"}
	chk = Finalize("incident", rule, all, nil, nil, 1, "initial", "")
	if !chk.Passed || chk.Confidence != 1 || Decide(rule, chk, 0) != DecisionDispatch {
		t.Fatalf("deterministic pass should dispatch, got %+v", chk)
	}
	lowConf := model.AdmissionCheck{Passed: true, Confidence: 0.5}
	if Decide(rule, lowConf, 0) != DecisionConfirm {
		t.Fatal("low-confidence pass must require human confirmation")
	}
}
