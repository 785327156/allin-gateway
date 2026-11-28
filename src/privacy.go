package main

import (
	"regexp"
	"strings"
)

var (
	reKey   = regexp.MustCompile(`(?i)\b(sk-[A-Za-z0-9_\-]{16,}|AIza[0-9A-Za-z_\-]{20,}|gh[pousr]_[A-Za-z0-9]{20,})\b`)
	reEmail = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)
	rePhone = regexp.MustCompile(`\b1[3-9]\d{9}\b`)
)

// ScrubRaw 对出站请求体做脱敏，返回新字节和命中次数。
func (p PrivacyConfig) ScrubRaw(raw []byte) ([]byte, int) {
	if !p.Enabled || len(raw) == 0 {
		return raw, 0
	}
	s := string(raw)
	hits := 0
	apply := func(re *regexp.Regexp, repl string) {
		n := len(re.FindAllStringIndex(s, -1))
		if n > 0 {
			hits += n
			s = re.ReplaceAllString(s, repl)
		}
	}
	if p.MaskKeys {
		apply(reKey, "[REDACTED_KEY]")
	}
	if p.MaskEmails {
		apply(reEmail, "[REDACTED_EMAIL]")
	}
	if p.MaskPhones {
		apply(rePhone, "[REDACTED_PHONE]")
	}
	for _, pat := range p.Patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		apply(re, "[REDACTED]")
	}
	if hits == 0 {
		return raw, 0
	}
	return []byte(s), hits
}

// PreviewMask 给 WebUI 做命中预览。
func (p PrivacyConfig) PreviewMask(text string) map[string]any {
	out, hits := p.ScrubRaw([]byte(text))
	return map[string]any{"hits": hits, "result": string(out)}
}
