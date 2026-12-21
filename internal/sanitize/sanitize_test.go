package sanitize

import (
	"strings"
	"testing"

	"im-copilot/internal/config"
)

func TestScanAndRedact(t *testing.T) {
	sc := New(map[string]config.SanitizeProfile{
		"strict": {
			Warn:       []string{"private_ip", "secret", "sql", "stack_trace", "internal_hostname", "db_table"},
			AllowHosts: []string{"app.multica.internal"},
			DBTables:   []string{"t_tenant_quota"},
		},
	})

	input := "连到 10.20.30.40 查了 SELECT * FROM t_tenant_quota，访问 db.prod.internal，工单 https://app.multica.internal/issues/1，密钥 sk-abc12345678901234567890"
	hits := sc.Scan("strict", input)

	found := map[string]bool{}
	for _, h := range hits {
		found[h.Rule] = true
		if h.Match == "app.multica.internal" {
			t.Fatalf("allow_hosts entry should not be flagged: %+v", h)
		}
	}
	for _, want := range []string{"private_ip", "sql", "db_table", "internal_hostname", "secret"} {
		if !found[want] {
			t.Fatalf("expected rule %q to match, got hits=%+v", want, hits)
		}
	}

	redacted := sc.Redact("strict", input)
	if strings.Contains(redacted, "10.20.30.40") || strings.Contains(redacted, "sk-abc12345678901234567890") {
		t.Fatalf("expected secrets and IPs redacted, got: %s", redacted)
	}
	if !strings.Contains(redacted, "app.multica.internal") {
		t.Fatalf("expected allow_hosts preserved in redacted output, got: %s", redacted)
	}
}
