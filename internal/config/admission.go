package config

import (
	"fmt"
	"regexp"
	"strings"
)

// AdmissionRule describes the minimum context a question must carry before it is
// dispatched to a downstream executor (the "admission gate").
type AdmissionRule struct {
	Description     string                 `yaml:"description" json:"description"`
	Items           []AdmissionRequirement `yaml:"items" json:"items"`
	MinConfidence   float64                `yaml:"min_confidence" json:"min_confidence"`       // AI 判定通过的最低置信度，低于则转人工确认
	MaxRounds       int                    `yaml:"max_rounds" json:"max_rounds"`               // 最多追问轮次，超过转人工
	AskMode         string                 `yaml:"ask_mode" json:"ask_mode"`                   // confirm（审视台确认后发群）| auto（自动发群追问）
	OnPass          string                 `yaml:"on_pass" json:"on_pass"`                     // auto（通过即派单）| confirm（人工确认放行）
	TimeoutMin      int                    `yaml:"timeout_min" json:"timeout_min"`             // 等待补充超时（分钟）
	OnTimeout       string                 `yaml:"on_timeout" json:"on_timeout"`               // manual | dispatch | close
	PollIntervalSec int                    `yaml:"poll_interval_sec" json:"poll_interval_sec"` // 拉取群内非 @ 补充消息的间隔
	QuestionPrefix  string                 `yaml:"question_prefix" json:"question_prefix"`     // 追问话术前缀（可选）
}

type AdmissionRequirement struct {
	Key                   string   `yaml:"key" json:"key"`
	Label                 string   `yaml:"label" json:"label"`
	Description           string   `yaml:"description" json:"description"`
	Examples              []string `yaml:"examples" json:"examples,omitempty"`
	Required              *bool    `yaml:"required" json:"required"`
	SatisfiedByAttachment bool     `yaml:"satisfied_by_attachment" json:"satisfied_by_attachment"`
	Patterns              []string `yaml:"patterns" json:"patterns,omitempty"` // 正则快速通道：命中即视为满足，可省一次 LLM 判定

	compiled []*regexp.Regexp
}

func (r AdmissionRequirement) IsRequired() bool { return r.Required == nil || *r.Required }

// Match returns the first regex hit in text (used as deterministic evidence).
func (r AdmissionRequirement) Match(text string) string {
	for _, re := range r.compiled {
		if m := re.FindString(text); m != "" {
			return m
		}
	}
	return ""
}

var admissionKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func (c *Config) normalizeAdmission() error {
	for name, rule := range c.AdmissionRules {
		if name == "none" {
			return fmt.Errorf("config validation failed: admission rule name %q is reserved", name)
		}
		if len(rule.Items) == 0 {
			return fmt.Errorf("config validation failed: admission rule %q has no items", name)
		}
		if rule.MinConfidence <= 0 {
			rule.MinConfidence = 0.6
		}
		if rule.MinConfidence > 1 {
			return fmt.Errorf("config validation failed: admission rule %q min_confidence must be within (0,1]", name)
		}
		if rule.MaxRounds <= 0 {
			rule.MaxRounds = 2
		}
		if rule.AskMode == "" {
			rule.AskMode = "confirm"
		}
		if rule.AskMode != "confirm" && rule.AskMode != "auto" {
			return fmt.Errorf("config validation failed: admission rule %q invalid ask_mode %q (want confirm|auto)", name, rule.AskMode)
		}
		if rule.OnPass == "" {
			rule.OnPass = "auto"
		}
		if rule.OnPass != "confirm" && rule.OnPass != "auto" {
			return fmt.Errorf("config validation failed: admission rule %q invalid on_pass %q (want auto|confirm)", name, rule.OnPass)
		}
		if rule.TimeoutMin <= 0 {
			rule.TimeoutMin = 240
		}
		if rule.OnTimeout == "" {
			rule.OnTimeout = "manual"
		}
		switch rule.OnTimeout {
		case "manual", "dispatch", "close":
		default:
			return fmt.Errorf("config validation failed: admission rule %q invalid on_timeout %q (want manual|dispatch|close)", name, rule.OnTimeout)
		}
		if rule.PollIntervalSec <= 0 {
			rule.PollIntervalSec = 30
		}
		seen := map[string]bool{}
		requiredCnt := 0
		for i := range rule.Items {
			it := &rule.Items[i]
			if !admissionKeyPattern.MatchString(it.Key) {
				return fmt.Errorf("config validation failed: admission rule %q item[%d] invalid key %q (want snake_case)", name, i, it.Key)
			}
			if seen[it.Key] {
				return fmt.Errorf("config validation failed: admission rule %q duplicate item key %q", name, it.Key)
			}
			seen[it.Key] = true
			if strings.TrimSpace(it.Label) == "" {
				it.Label = it.Key
			}
			if it.IsRequired() {
				requiredCnt++
			}
			it.compiled = nil
			for _, p := range it.Patterns {
				re, err := regexp.Compile(p)
				if err != nil {
					return fmt.Errorf("config validation failed: admission rule %q item %q bad pattern %q: %v", name, it.Key, p, err)
				}
				it.compiled = append(it.compiled, re)
			}
		}
		if requiredCnt == 0 {
			return fmt.Errorf("config validation failed: admission rule %q has no required item", name)
		}
		c.AdmissionRules[name] = rule
	}
	return nil
}

func (c *Config) checkAdmissionRef(scope, name string) error {
	if name == "" || name == "none" {
		return nil
	}
	if _, ok := c.AdmissionRules[name]; !ok {
		return fmt.Errorf("config validation failed: %s references undefined admission_rule %q", scope, name)
	}
	return nil
}

// EffectiveAdmission resolves intent -> route -> defaults precedence. "none" disables the gate.
func (c *Config) EffectiveAdmission(r *Route, d *IntentDispatch) (string, *AdmissionRule) {
	name := c.Defaults.AdmissionRule
	if r != nil && r.AdmissionRule != "" {
		name = r.AdmissionRule
	}
	if d != nil && d.AdmissionRule != "" {
		name = d.AdmissionRule
	}
	if name == "" || name == "none" {
		return "", nil
	}
	rule, ok := c.AdmissionRules[name]
	if !ok {
		return "", nil
	}
	return name, &rule
}

// AdmissionRuleByName returns a copy of a rule.
func (c *Config) AdmissionRuleByName(name string) (*AdmissionRule, bool) {
	rule, ok := c.AdmissionRules[name]
	if !ok {
		return nil, false
	}
	return &rule, true
}
