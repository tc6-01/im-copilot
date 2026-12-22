package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var validDispatchIntents = map[string]bool{
	"doc_consult":    true,
	"incident_debug": true,
	"data_query":     true,
	"other":          true,
}

var validReportModes = map[string]bool{
	"":         true,
	"none":     true,
	"optional": true,
	"auto":     true,
}

type Config struct {
	Version          string                     `yaml:"version"`
	Defaults         Defaults                   `yaml:"defaults"`
	Channels         map[string]ChannelConfig   `yaml:"channels"`
	Executors        map[string]ExecutorConfig  `yaml:"executors"`
	ReportSinks      map[string]SinkConfig      `yaml:"report_sinks"`
	SanitizeProfiles map[string]SanitizeProfile `yaml:"sanitize_profiles"`
	AdmissionRules   map[string]AdmissionRule   `yaml:"admission_rules"`
	Routes           []Route                    `yaml:"routes"`

	routeIndex map[string]*Route
}

type ReportOutputConfig struct {
	Mode         string `yaml:"mode"` // none | optional | auto
	Sink         string `yaml:"sink"`
	TargetFolder string `yaml:"target_folder"`
}

type Defaults struct {
	DebounceWindowSec   int                `yaml:"debounce_window_sec"`
	DebounceMaxWaitSec  int                `yaml:"debounce_max_wait_sec"`
	ContextBeforeLimit  int                `yaml:"context_before_limit"`
	FastTaskTimeoutSec  int                `yaml:"fast_task_timeout_sec"`
	FastPollIntervalSec int                `yaml:"fast_poll_interval_sec"`
	SlowPollIntervalSec int                `yaml:"slow_poll_interval_sec"`
	SlowTrackMaxHours   int                `yaml:"slow_track_max_hours"`
	DraftExpireHours    int                `yaml:"draft_expire_hours"`
	TriageMinConfidence float64            `yaml:"triage_min_confidence"`
	UnmatchedIntent     string             `yaml:"unmatched_intent"`
	SanitizeProfile     string             `yaml:"sanitize_profile"`
	InterimWithTaskURL  *bool              `yaml:"interim_with_task_url"`
	ReportOutput        ReportOutputConfig `yaml:"report_output"`
	SendPolicy          string             `yaml:"send_policy"`
	AdmissionRule       string             `yaml:"admission_rule"` // 全局默认准入规则，"none"/空 表示不启用
}

type ChannelConfig struct {
	Adapter string            `yaml:"adapter"`
	Enabled bool              `yaml:"enabled"`
	Config  map[string]string `yaml:"config"`
}

type ExecutorConfig struct {
	Adapter string            `yaml:"adapter"`
	Config  map[string]string `yaml:"config"`
}

type SinkConfig struct {
	Adapter string            `yaml:"adapter"`
	Enabled bool              `yaml:"enabled"`
	Config  map[string]string `yaml:"config"`
}

type SanitizeProfile struct {
	Warn       []string `yaml:"warn" json:"warn"`
	AllowHosts []string `yaml:"allow_hosts" json:"allow_hosts"`
	DBTables   []string `yaml:"db_tables" json:"db_tables"`
}

type ChatTarget struct {
	Channel string `yaml:"channel" json:"channel"`
	ChatID  string `yaml:"chat_id" json:"chat_id"`
}

type RouteMatch struct {
	Chats []ChatTarget `yaml:"chats"`
}

type IntentDispatch struct {
	Intent        string              `yaml:"intent"`
	Executor      string              `yaml:"executor"`
	TargetAgent   string              `yaml:"target_agent"`
	Mode          string              `yaml:"mode"` // fast | slow
	ReportOutput  *ReportOutputConfig `yaml:"report_output,omitempty"`
	AdmissionRule string              `yaml:"admission_rule"` // 覆盖路由级准入规则；"none" 关闭
}

type Route struct {
	Name               string              `yaml:"name"`
	Match              RouteMatch          `yaml:"match"`
	SanitizeProfile    string              `yaml:"sanitize_profile"`
	InterimWithTaskURL *bool               `yaml:"interim_with_task_url"`
	ReportOutput       *ReportOutputConfig `yaml:"report_output,omitempty"`
	AdmissionRule      string              `yaml:"admission_rule"` // 本群默认准入规则
	IntentDispatch     []IntentDispatch    `yaml:"intent_dispatch"`
}

var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return Parse(raw)
}

func Parse(raw []byte) (*Config, error) {
	expanded := envPattern.ReplaceAllStringFunc(string(raw), func(m string) string {
		sub := envPattern.FindStringSubmatch(m)
		if len(sub) == 2 {
			return os.Getenv(sub[1])
		}
		return m
	})

	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func ValidateLoopbackListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "127.0.0.1" || h == "localhost" || h == "::1" {
		return nil
	}
	return fmt.Errorf("listen address %q is forbidden: only loopback (127.0.0.1 / localhost / ::1) is allowed", addr)
}

func (c *Config) applyDefaults() {
	d := &c.Defaults
	if d.DebounceWindowSec <= 0 {
		d.DebounceWindowSec = 12
	}
	if d.DebounceMaxWaitSec <= 0 {
		d.DebounceMaxWaitSec = 30
	}
	if d.ContextBeforeLimit <= 0 {
		d.ContextBeforeLimit = 10
	}
	if d.FastTaskTimeoutSec <= 0 {
		d.FastTaskTimeoutSec = 45
	}
	if d.FastPollIntervalSec <= 0 {
		d.FastPollIntervalSec = 3
	}
	if d.SlowPollIntervalSec <= 0 {
		d.SlowPollIntervalSec = 300
	}
	if d.SlowTrackMaxHours <= 0 {
		d.SlowTrackMaxHours = 24
	}
	if d.DraftExpireHours <= 0 {
		d.DraftExpireHours = 8
	}
	if d.TriageMinConfidence <= 0 {
		d.TriageMinConfidence = 0.7
	}
	if d.UnmatchedIntent == "" {
		d.UnmatchedIntent = "manual"
	}
	if d.SanitizeProfile == "" {
		d.SanitizeProfile = "strict"
	}
	if d.InterimWithTaskURL == nil {
		v := true
		d.InterimWithTaskURL = &v
	}
	if d.ReportOutput.Mode == "" {
		d.ReportOutput.Mode = "none"
	}
	if len(c.SanitizeProfiles) == 0 {
		c.SanitizeProfiles = map[string]SanitizeProfile{
			"strict": {
				Warn: []string{"private_ip", "secret", "sql", "stack_trace", "internal_hostname", "db_table"},
			},
			"engineering": {
				Warn: []string{"private_ip", "secret"},
			},
		}
	}
}

func (c *Config) Validate() error {
	if sp := strings.TrimSpace(c.Defaults.SendPolicy); sp != "" && sp != "approval" {
		return fmt.Errorf("config validation failed: send_policy=%q is forbidden; human approval is mandatory", sp)
	}
	if len(c.Channels) == 0 {
		return errors.New("config validation failed: at least one channel must be defined")
	}
	if len(c.Executors) == 0 {
		return errors.New("config validation failed: at least one executor must be defined")
	}
	if _, ok := c.SanitizeProfiles[c.Defaults.SanitizeProfile]; !ok {
		return fmt.Errorf("config validation failed: default sanitize_profile %q is not defined", c.Defaults.SanitizeProfile)
	}
	if err := c.validateReportOutput("defaults", c.Defaults.ReportOutput); err != nil {
		return err
	}
	if err := c.normalizeAdmission(); err != nil {
		return err
	}
	if err := c.checkAdmissionRef("defaults", c.Defaults.AdmissionRule); err != nil {
		return err
	}

	c.routeIndex = make(map[string]*Route)
	for i := range c.Routes {
		r := &c.Routes[i]
		if r.Name == "" {
			return fmt.Errorf("config validation failed: routes[%d] missing name", i)
		}
		if r.SanitizeProfile == "" {
			r.SanitizeProfile = c.Defaults.SanitizeProfile
		}
		if _, ok := c.SanitizeProfiles[r.SanitizeProfile]; !ok {
			return fmt.Errorf("config validation failed: route %q references unknown sanitize_profile %q", r.Name, r.SanitizeProfile)
		}
		if r.InterimWithTaskURL == nil {
			r.InterimWithTaskURL = c.Defaults.InterimWithTaskURL
		}
		if r.ReportOutput != nil {
			if err := c.validateReportOutput("route "+r.Name, *r.ReportOutput); err != nil {
				return err
			}
		}
		if err := c.checkAdmissionRef("route "+r.Name, r.AdmissionRule); err != nil {
			return err
		}
		if len(r.Match.Chats) == 0 {
			return fmt.Errorf("config validation failed: route %q has empty match.chats", r.Name)
		}
		for _, ch := range r.Match.Chats {
			if _, ok := c.Channels[ch.Channel]; !ok {
				return fmt.Errorf("config validation failed: route %q references unregistered channel %q", r.Name, ch.Channel)
			}
			if strings.TrimSpace(ch.ChatID) == "" {
				return fmt.Errorf("config validation failed: route %q has empty chat_id for channel %q", r.Name, ch.Channel)
			}
			key := ch.Channel + ":" + ch.ChatID
			if prev, dup := c.routeIndex[key]; dup {
				return fmt.Errorf("config validation failed: duplicate chat %q in routes %q and %q", key, prev.Name, r.Name)
			}
			c.routeIndex[key] = r
		}
		seenIntent := make(map[string]bool)
		for _, d := range r.IntentDispatch {
			if !validDispatchIntents[d.Intent] {
				return fmt.Errorf("config validation failed: route %q uses invalid intent %q", r.Name, d.Intent)
			}
			if seenIntent[d.Intent] {
				return fmt.Errorf("config validation failed: route %q defines duplicate intent %q", r.Name, d.Intent)
			}
			seenIntent[d.Intent] = true
			if _, ok := c.Executors[d.Executor]; !ok {
				return fmt.Errorf("config validation failed: route %q intent %q references unregistered executor %q", r.Name, d.Intent, d.Executor)
			}
			if strings.TrimSpace(d.TargetAgent) == "" {
				return fmt.Errorf("config validation failed: route %q intent %q missing target_agent", r.Name, d.Intent)
			}
			if d.Mode != "fast" && d.Mode != "slow" {
				return fmt.Errorf("config validation failed: route %q intent %q invalid mode %q (want fast|slow)", r.Name, d.Intent, d.Mode)
			}
			if d.ReportOutput != nil {
				if err := c.validateReportOutput(fmt.Sprintf("route %q intent %q", r.Name, d.Intent), *d.ReportOutput); err != nil {
					return err
				}
			}
			if err := c.checkAdmissionRef(fmt.Sprintf("route %q intent %q", r.Name, d.Intent), d.AdmissionRule); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Config) validateReportOutput(scope string, ro ReportOutputConfig) error {
	if !validReportModes[ro.Mode] {
		return fmt.Errorf("config validation failed: %s invalid report_output.mode %q (want none|optional|auto)", scope, ro.Mode)
	}
	if ro.Mode == "auto" {
		if strings.TrimSpace(ro.Sink) == "" {
			return fmt.Errorf("config validation failed: %s has report_output.mode=auto without report_output.sink", scope)
		}
		sc, ok := c.ReportSinks[ro.Sink]
		if !ok || !sc.Enabled {
			return fmt.Errorf("config validation failed: %s references unregistered or disabled report_sink %q", scope, ro.Sink)
		}
	}
	if ro.Mode == "optional" && strings.TrimSpace(ro.Sink) != "" {
		if _, ok := c.ReportSinks[ro.Sink]; !ok {
			return fmt.Errorf("config validation failed: %s references unregistered report_sink %q", scope, ro.Sink)
		}
	}
	return nil
}

func (c *Config) MatchRoute(channelID, chatID string) (*Route, bool) {
	r, ok := c.routeIndex[channelID+":"+chatID]
	return r, ok
}

func (c *Config) WhitelistedChats(channelID string) []string {
	var out []string
	for _, r := range c.Routes {
		for _, ch := range r.Match.Chats {
			if ch.Channel == channelID {
				out = append(out, ch.ChatID)
			}
		}
	}
	return out
}

func (r *Route) FindDispatch(intent string) (*IntentDispatch, bool) {
	for i := range r.IntentDispatch {
		if r.IntentDispatch[i].Intent == intent {
			return &r.IntentDispatch[i], true
		}
	}
	return nil, false
}

// EffectiveReportOutput resolves defaults -> route -> intent precedence.
func (c *Config) EffectiveReportOutput(r *Route, d *IntentDispatch) ReportOutputConfig {
	out := c.Defaults.ReportOutput
	if r != nil && r.ReportOutput != nil {
		if r.ReportOutput.Mode != "" {
			out.Mode = r.ReportOutput.Mode
		}
		if r.ReportOutput.Sink != "" {
			out.Sink = r.ReportOutput.Sink
		}
		if r.ReportOutput.TargetFolder != "" {
			out.TargetFolder = r.ReportOutput.TargetFolder
		}
	}
	if d != nil && d.ReportOutput != nil {
		if d.ReportOutput.Mode != "" {
			out.Mode = d.ReportOutput.Mode
		}
		if d.ReportOutput.Sink != "" {
			out.Sink = d.ReportOutput.Sink
		}
		if d.ReportOutput.TargetFolder != "" {
			out.TargetFolder = d.ReportOutput.TargetFolder
		}
	}
	if out.Mode == "" {
		out.Mode = "none"
	}
	return out
}
