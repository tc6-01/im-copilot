package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"im-copilot/internal/cliexec"
)

func TestMulticaGetTaskStatusV017Payload(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "multica")
	script := `#!/bin/sh
case "$1 $2 $3" in
  "issue get DELIVERY-428")
    cat <<'EOF'
{"id":"01a28de9-448e-700a-a427-903cf127a9ef","identifier":"DELIVERY-428","status":"in_review","title":"时区展示错误"}
EOF
    ;;
  "issue runs DELIVERY-428")
    cat <<'EOF'
[
  {
    "id":"run-new-1",
    "status":"completed",
    "result":{"output":"run output fallback summary"},
    "delivered_comment_ids":["cmt-agent-2"]
  },
  {
    "id":"run-old-0",
    "status":"failed",
    "result":{"output":"old failure"}
  }
]
EOF
    ;;
  "issue comment list")
    cat <<'EOF'
[
  {"id":"cmt-agent-1","author_type":"agent","content":"初步排查中"},
  {"id":"cmt-agent-2","author_type":"agent","content":"已修复香港时区识别问题，提交 MR !5800。"},
  {"id":"cmt-user-3","author_type":"user","content":"好的谢谢，我待会儿看下"}
]
EOF
    ;;
  "issue run-messages run-new-1")
    cat <<'EOF'
[
  {"seq":1,"type":"tool_use","call_id":"call-1","tool":"exec_command","input":{"command":"grep -n tz config.ts"}},
  {"seq":2,"type":"tool_result","call_id":"call-1","tool":"exec_command","output":"config.ts:42: Asia/Hong_Kong fallback missing"},
  {"seq":3,"type":"text","content":"已"},
  {"seq":4,"type":"text","content":"修"},
  {"seq":5,"type":"text","content":"复"}
]
EOF
    ;;
  *)
    echo "unexpected args: $@" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	m := NewMultica("multica-cli", "multica_internal", map[string]string{
		"bin":     fakeBin,
		"profile": "internal",
		"app_url": "http://multica.example.internal:3000/my-workspace",
	}, cliexec.New())

	st, err := m.GetTaskStatus(context.Background(), "DELIVERY-428")
	if err != nil {
		t.Fatalf("GetTaskStatus failed: %v", err)
	}
	if st.State != StateCompleted {
		t.Fatalf("expected StateCompleted, got %s", st.State)
	}
	wantURL := "http://multica.example.internal:3000/my-workspace/issues/DELIVERY-428#comment-cmt-agent-2"
	if st.NativeURL != wantURL {
		t.Fatalf("expected NativeURL %q, got %q", wantURL, st.NativeURL)
	}
	if st.Summary != "已修复香港时区识别问题，提交 MR !5800。" {
		t.Fatalf("expected delivered agent comment summary, got %q", st.Summary)
	}
	if len(st.Steps) != 1 {
		t.Fatalf("expected exactly 1 paired tool step (skipping streaming text tokens), got %d: %+v", len(st.Steps), st.Steps)
	}
	step := st.Steps[0]
	if step.Source != "exec_command" || !strings.Contains(step.Action, "exec_command: grep -n tz config.ts") {
		t.Fatalf("unexpected step Action/Source: %+v", step)
	}
	if !strings.Contains(step.Finding, "Asia/Hong_Kong fallback missing") {
		t.Fatalf("unexpected step Finding: %+v", step)
	}
}

func TestMulticaCreateTaskPassesTriggerStatusAndAllowDuplicate(t *testing.T) {
	dir := t.TempDir()
	argLog := filepath.Join(dir, "args.log")
	fakeBin := filepath.Join(dir, "multica")
	script := `#!/bin/sh
echo "$@" >> "` + argLog + `"
case "$1 $2" in
  "issue create")
    cat >/dev/null
    echo '{"id":"uuid-1","identifier":"SUP-9"}'
    ;;
  *)
    echo '{}'
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewMultica("multica-cli", "multica_internal", map[string]string{"bin": fakeBin, "app_url": "http://m.example/ws"}, cliexec.New())
	created, err := m.CreateTask(context.Background(), CreateParams{TargetAgent: "oncall", Title: "t", Description: "d"})
	if err != nil {
		t.Fatal(err)
	}
	if created.TaskURL != "http://m.example/ws/issues/SUP-9" {
		t.Fatalf("unexpected url %q", created.TaskURL)
	}
	raw, _ := os.ReadFile(argLog)
	first := strings.SplitN(string(raw), "\n", 2)[0]
	if !strings.Contains(first, "--status todo") || !strings.Contains(first, "--allow-duplicate") {
		t.Fatalf("expected --status todo and --allow-duplicate on create, got: %s", first)
	}

	m2 := NewMultica("multica-cli", "x", map[string]string{"bin": fakeBin, "create_status": "none", "allow_duplicate": "false"}, cliexec.New())
	_ = os.Remove(argLog)
	if _, err := m2.CreateTask(context.Background(), CreateParams{TargetAgent: "oncall", Title: "t", Description: "d"}); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(argLog)
	first = strings.SplitN(string(raw), "\n", 2)[0]
	if strings.Contains(first, "--status") || strings.Contains(first, "--allow-duplicate") {
		t.Fatalf("expected opt-out to drop flags, got: %s", first)
	}
}
