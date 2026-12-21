package config

import (
	"strings"
	"testing"
)

const admissionYAML = `
version: "1.2"
defaults:
  admission_rule: "basic"
channels:
  dingtalk_main: { adapter: "dingtalk-dws", enabled: true }
executors:
  multica_internal: { adapter: "multica-mcp" }
admission_rules:
  basic:
    items:
      - { key: version, label: "版本/环境", patterns: ['(?i)co-\d\.\d'] }
      - { key: evidence, label: "报错截图或日志", satisfied_by_attachment: true }
      - { key: note, label: "备注", required: false }
  strict_incident:
    max_rounds: 3
    ask_mode: auto
    on_pass: confirm
    on_timeout: dispatch
    items:
      - { key: repro, label: "复现步骤" }
routes:
  - name: "support"
    match: { chats: [ { channel: "dingtalk_main", chat_id: "cid_1" } ] }
    admission_rule: "strict_incident"
    intent_dispatch:
      - { intent: "incident_debug", executor: "multica_internal", target_agent: "oncall", mode: "slow" }
      - { intent: "doc_consult", executor: "multica_internal", target_agent: "expert", mode: "fast", admission_rule: "none" }
      - { intent: "data_query", executor: "multica_internal", target_agent: "data", mode: "slow", admission_rule: "basic" }
`

func TestAdmissionRuleDefaultsAndPrecedence(t *testing.T) {
	cfg, err := Parse([]byte(admissionYAML))
	if err != nil {
		t.Fatal(err)
	}
	basic := cfg.AdmissionRules["basic"]
	if basic.MaxRounds != 2 || basic.AskMode != "confirm" || basic.OnPass != "auto" || basic.OnTimeout != "manual" ||
		basic.TimeoutMin != 240 || basic.PollIntervalSec != 30 || basic.MinConfidence != 0.6 {
		t.Fatalf("unexpected defaults: %+v", basic)
	}
	if basic.Items[2].IsRequired() || !basic.Items[0].IsRequired() {
		t.Fatal("required flag defaults wrong")
	}
	if got := basic.Items[0].Match("环境是 CO-1.8 delivery"); got != "CO-1.8" {
		t.Fatalf("pattern match = %q", got)
	}

	r, _ := cfg.MatchRoute("dingtalk_main", "cid_1")
	cases := map[string]string{"incident_debug": "strict_incident", "doc_consult": "", "data_query": "basic"}
	for intent, want := range cases {
		d, _ := r.FindDispatch(intent)
		got, _ := cfg.EffectiveAdmission(r, d)
		if got != want {
			t.Fatalf("intent %s: effective admission = %q, want %q", intent, got, want)
		}
	}
}

func TestAdmissionRuleValidation(t *testing.T) {
	bad := map[string]string{
		"undefined ref":   strings.Replace(admissionYAML, `admission_rule: "strict_incident"`, `admission_rule: "nope"`, 1),
		"bad ask_mode":    strings.Replace(admissionYAML, "ask_mode: auto", "ask_mode: always", 1),
		"bad pattern":     strings.Replace(admissionYAML, `patterns: ['(?i)co-\d\.\d']`, `patterns: ['(']`, 1),
		"bad key":         strings.Replace(admissionYAML, "key: repro", "key: Repro-Steps", 1),
		"no required":     strings.Replace(admissionYAML, `{ key: repro, label: "复现步骤" }`, `{ key: repro, label: "复现步骤", required: false }`, 1),
		"bad on_timeout":  strings.Replace(admissionYAML, "on_timeout: dispatch", "on_timeout: drop", 1),
		"reserved name":   strings.Replace(admissionYAML, "  strict_incident:\n", "  none:\n", 1),
		"duplicate items": strings.Replace(admissionYAML, `{ key: note, label: "备注", required: false }`, `{ key: version, label: "x" }`, 1),
	}
	for name, raw := range bad {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}
