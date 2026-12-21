package sanitize

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"im-copilot/internal/config"
	"im-copilot/internal/model"
)

var (
	rePrivateIP = regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|127\.0\.0\.1)\b`)
	reSecret    = regexp.MustCompile(`(?i)(?:\b(?:sk-[A-Za-z0-9_-]{20,}|mul_[A-Za-z0-9_-]{12,}|mcn_[A-Za-z0-9_-]{12,}|AKIA[0-9A-Z]{16}|ghp_[A-Za-z0-9]{20,}|xox[baprs]-[A-Za-z0-9-]{10,})\b|\b(?:password|passwd|secret|api[_-]?key|access[_-]?token)\s*[:=]\s*["']?[^\s"']{6,}["']?)`)
	reTokenCand = regexp.MustCompile(`\b[A-Za-z0-9_\-]{24,}\b`)
	reSQL       = regexp.MustCompile(`(?i)\b(?:SELECT\s+.+?\s+FROM\s+\w+|INSERT\s+INTO\s+\w+|UPDATE\s+\w+\s+SET\s+|DELETE\s+FROM\s+\w+)`)
	reStackLine = regexp.MustCompile(`(?m)^(?:\s*at\s+[\w.$<>]+\([^)]+:\d+\)|Traceback \(most recent call last\):|goroutine \d+ \[[^\]]+\]:)`)
	reIntHost   = regexp.MustCompile(`\b[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*\.(?:internal|corp|local|lan)\b`)
)

type Scanner struct {
	profiles map[string]config.SanitizeProfile
}

func New(profiles map[string]config.SanitizeProfile) *Scanner {
	return &Scanner{profiles: profiles}
}

func (s *Scanner) Scan(profileName, text string) []model.SanitizeHit {
	prof, ok := s.profiles[profileName]
	if !ok || text == "" {
		return nil
	}
	enabled := make(map[string]bool, len(prof.Warn))
	for _, r := range prof.Warn {
		enabled[r] = true
	}
	allowHost := make(map[string]bool, len(prof.AllowHosts))
	for _, h := range prof.AllowHosts {
		allowHost[strings.ToLower(h)] = true
	}

	var hits []model.SanitizeHit
	addRegex := func(rule string, re *regexp.Regexp, filter func(match string) bool) {
		for _, idx := range re.FindAllStringIndex(text, -1) {
			m := text[idx[0]:idx[1]]
			if filter != nil && !filter(m) {
				continue
			}
			hits = append(hits, model.SanitizeHit{
				Rule:  rule,
				Match: m,
				Start: utf8.RuneCountInString(text[:idx[0]]),
				End:   utf8.RuneCountInString(text[:idx[1]]),
			})
		}
	}

	if enabled["private_ip"] {
		addRegex("private_ip", rePrivateIP, nil)
	}
	if enabled["secret"] {
		addRegex("secret", reSecret, nil)
		// High-entropy token heuristic, skipping URLs or hex-only hashes already matched.
		for _, idx := range reTokenCand.FindAllStringIndex(text, -1) {
			m := text[idx[0]:idx[1]]
			if idx[0] > 0 && (text[idx[0]-1] == '/' || text[idx[0]-1] == '#') {
				continue
			}
			if looksHighEntropySecret(m) && !overlaps(hits, utf8.RuneCountInString(text[:idx[0]]), utf8.RuneCountInString(text[:idx[1]])) {
				hits = append(hits, model.SanitizeHit{
					Rule:  "secret",
					Match: m,
					Start: utf8.RuneCountInString(text[:idx[0]]),
					End:   utf8.RuneCountInString(text[:idx[1]]),
				})
			}
		}
	}
	if enabled["sql"] {
		addRegex("sql", reSQL, nil)
	}
	if enabled["stack_trace"] {
		matches := reStackLine.FindAllStringIndex(text, -1)
		if len(matches) >= 2 {
			start := matches[0][0]
			end := matches[len(matches)-1][1]
			hits = append(hits, model.SanitizeHit{
				Rule:  "stack_trace",
				Match: text[start:end],
				Start: utf8.RuneCountInString(text[:start]),
				End:   utf8.RuneCountInString(text[:end]),
			})
		}
	}
	if enabled["internal_hostname"] {
		addRegex("internal_hostname", reIntHost, func(m string) bool {
			return !allowHost[strings.ToLower(m)]
		})
	}
	if enabled["db_table"] && len(prof.DBTables) > 0 {
		for _, tbl := range prof.DBTables {
			t := strings.TrimSpace(tbl)
			if t == "" {
				continue
			}
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(t) + `\b`)
			addRegex("db_table", re, nil)
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Start != hits[j].Start {
			return hits[i].Start < hits[j].Start
		}
		return hits[i].End < hits[j].End
	})
	return hits
}

// Redact replaces all detected spans in text with "[REDACTED:<rule>]" for external report export.
func (s *Scanner) Redact(profileName, text string) string {
	hits := s.Scan(profileName, text)
	if len(hits) == 0 {
		return text
	}
	runes := []rune(text)
	var b strings.Builder
	cursor := 0
	for _, h := range hits {
		if h.Start < cursor || h.Start > len(runes) || h.End > len(runes) {
			continue
		}
		b.WriteString(string(runes[cursor:h.Start]))
		b.WriteString("[REDACTED:" + h.Rule + "]")
		cursor = h.End
	}
	b.WriteString(string(runes[cursor:]))
	return b.String()
}

func overlaps(hits []model.SanitizeHit, start, end int) bool {
	for _, h := range hits {
		if start < h.End && end > h.Start {
			return true
		}
	}
	return false
}

func looksHighEntropySecret(s string) bool {
	var hasUpper, hasLower, hasDigit bool
	freq := make(map[rune]int)
	for _, r := range s {
		freq[r]++
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	if !(hasUpper && hasLower && hasDigit) {
		return false
	}
	n := float64(len(s))
	var ent float64
	for _, c := range freq {
		p := float64(c) / n
		ent -= p * math.Log2(p)
	}
	return ent > 4.2
}
