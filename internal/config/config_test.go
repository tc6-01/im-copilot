package config

import (
	"strings"
	"testing"
)

const validBaseYAML = `
version: "1.2"
channels:
  dingtalk_main:
    adapter: "dingtalk-dws"
    enabled: true
executors:
  multica_internal:
    adapter: "multica-mcp"
report_sinks:
  feishu_doc:
    adapter: "feishu-doc"
    enabled: true
sanitize_profiles:
  strict:
    warn: [private_ip, secret]
routes:
  - name: "support"
    match:
      chats:
        - { channel: "dingtalk_main", chat_id: "cid_1" }
    report_output:
      mode: "optional"
      sink: "feishu_doc"
    intent_dispatch:
      - intent: "incident_debug"
        executor: "multica_internal"
        target_agent: "oncall"
        mode: "slow"
        report_output:
          mode: "auto"
          sink: "feishu_doc"
`

func TestConfigValidationAndOverrides(t *testing.T) {
	cfg, err := Parse([]byte(validBaseYAML))
	if err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}
	r, ok := cfg.MatchRoute("dingtalk_main", "cid_1")
	if !ok {
		t.Fatal("expected route match")
	}
	d, ok := r.FindDispatch("incident_debug")
	if !ok {
		t.Fatal("expected dispatch match")
	}
	ro := cfg.EffectiveReportOutput(r, d)
	if ro.Mode != "auto" || ro.Sink != "feishu_doc" {
		t.Fatalf("expected intent override auto/feishu_doc, got %+v", ro)
	}
}

func TestConfigRejectsForbiddenAndBrokenConfigs(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "forbid send_policy auto",
			yaml: "defaults:\n  send_policy: auto\n" + validBaseYAML,
			want: "send_policy",
		},
		{
			name: "unregistered channel",
			yaml: strings.ReplaceAll(validBaseYAML, `channel: "dingtalk_main"`, `channel: "missing_ch"`),
			want: "unregistered channel",
		},
		{
			name: "auto mode disabled sink",
			yaml: strings.ReplaceAll(validBaseYAML, "feishu_doc:\n    adapter: \"feishu-doc\"\n    enabled: true", "feishu_doc:\n    adapter: \"feishu-doc\"\n    enabled: false"),
			want: "disabled report_sink",
		},
		{
			name: "duplicate chat across routes",
			yaml: validBaseYAML + `
  - name: "dup"
    match:
      chats:
        - { channel: "dingtalk_main", chat_id: "cid_1" }
    intent_dispatch: []
`,
			want: "duplicate chat",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestValidateLoopbackListen(t *testing.T) {
	if err := ValidateLoopbackListen("127.0.0.1:18890"); err != nil {
		t.Fatalf("expected 127.0.0.1 allowed: %v", err)
	}
	if err := ValidateLoopbackListen("0.0.0.0:18890"); err == nil {
		t.Fatal("expected 0.0.0.0 rejected")
	}
}
