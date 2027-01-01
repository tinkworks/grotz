package main

// Keeps secrets off a page, before its text leaves this network namespace: the caller's own key and the
// machine's exactly, and what looks like a secret by pattern. That second part is best effort: a program
// that prints a secret in some other form has put it on the page, and so pages need a login.

import (
	"encoding/base64"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	removed = "[removed]"
	// Lines are scrubbed whole, so this much is held for a line whose end hasn't come.
	maxScrubLine = 64 << 10
	maxShownLine = 16 << 10
	// A command or a private key that never ends must not swallow the rest.
	maxScrubBlock = 500
)

var (
	// Terminal control: CSI, OSC, other strings, and what else begins with ESC.
	terminalCodes = regexp.MustCompile("(?:\x1b\\[|\u009b)[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|\x1b[PX^_][^\x1b]*(?:\x1b\\\\)?|\x1b[ -/]*[0-~]?")

	secretWords = []string{"key", "token", "secret", "passw", "passphrase", "pwd", "credential"}
	// The value of each match's last group, or the whole match without one, is removed. A pattern is tried
	// only on a line that has one of its words, in lower case: a long log would take seconds otherwise.
	secretPatterns = []struct {
		words   []string
		pattern *regexp.Regexp
	}{
		{[]string{"authorization"}, regexp.MustCompile(`(?i)(?:proxy-)?authorization["']?\s*[:=]\s*(.+)`)},
		{[]string{"cookie"}, regexp.MustCompile(`(?i)\b(?:set-)?cookie["']?\s*:\s*(.+)`)},
		{[]string{"x-grotz-key"}, regexp.MustCompile(`(?i)x-grotz-key["']?\s*[:=]\s*["']?([^\s"']+)`)},
		// Bazel's flags that carry headers and environment.
		{[]string{"--"}, regexp.MustCompile(`--[a-z_]*(?:header|_env|credential_helper)[= ]('[^']*'|"[^"]*"|\S+)`)},
		// NAME=value with no space, or "name": "value".
		{secretWords, regexp.MustCompile(`(?i)[a-z0-9_.-]*(?:key|token|secret|passwd|password|passphrase|pwd|credential)[a-z0-9_.-]*["']?=("[^"]*"|'[^']*'|[^\s=][^\s]*)`)},
		{secretWords, regexp.MustCompile(`(?i)[a-z0-9_.-]*(?:key|token|secret|passwd|password|passphrase|pwd|credential)[a-z0-9_.-]*["']?\s*[:=]\s*("[^"]{4,}"|'[^']{4,}')`)},
		{secretWords, regexp.MustCompile(`(?i)[a-z0-9_.-]*(?:key|token|secret|passwd|password|passphrase|pwd|credential)[a-z0-9_.-]*["']?\s*[:=]\s+([a-z0-9+/_=.-]{16,})`)},
		{[]string{"secret", "passw", "passphrase", "pwd"}, regexp.MustCompile(`(?i)(?:secret|passwd|password|passphrase|pwd)["']?\s*:\s*(\S+)`)},
		{[]string{"bearer"}, regexp.MustCompile(`(?i)\bbearer\s+([a-z0-9+/_=.~-]{8,})`)},
		{[]string{"://"}, regexp.MustCompile(`[a-z][a-z0-9+.-]*://([^\s/@:]*:[^\s/@]+)@`)},
		{[]string{"gh"}, regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{16,}`)},
		{[]string{"github_pat_"}, regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}`)},
		{[]string{"akia", "asia"}, regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{12,}`)},
		{[]string{"sk-"}, regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`)},
		{[]string{"xox"}, regexp.MustCompile(`\bxox[a-z]-[A-Za-z0-9-]{8,}`)},
		{[]string{"aiza"}, regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{20,}`)},
		{[]string{"flyv1"}, regexp.MustCompile(`\bFlyV1 \S+`)},
		{[]string{"eyj"}, regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]*)?`)},
		{[]string{"-----begin"}, regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)},
	}
	beginsKey = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	endsKey   = regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)

	// What --announce_rc prints.
	optionsInText = regexp.MustCompile(`^(\s*(?:Inherited )?'[a-z-]+' options:|.*[Ff]ound applicable config definition \S+ in file [^:]*:) .*`)
	// The command of a failed action, with its environment under --verbose_failures. Its first group stays.
	commandInText = regexp.MustCompile(`^(.*: error executing .*? command(?: \(from [^)]*\))?)( .*)?$`)
	commandAlone  = regexp.MustCompile(`^\s*\(cd .* && \\$`)
)

// scrubber removes secrets from a line.
type scrubber struct{ exact *strings.Replacer }

func newScrubber(secrets []string) scrubber {
	var forms []string
	for _, secret := range secrets {
		if len(secret) < 8 {
			continue
		}
		forms = append(forms, secret, strings.ToUpper(secret),
			strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(secret)), "="),
			strings.TrimRight(base64.URLEncoding.EncodeToString([]byte(secret)), "="))
	}
	// The longest first: at one place, the first that fits is taken.
	slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, form := range slices.Compact(forms) {
		pairs = append(pairs, form, removed)
	}
	return scrubber{strings.NewReplacer(pairs...)}
}

func (s *scrubber) line(line string) string {
	line = s.exact.Replace(line)
	lower := strings.ToLower(line)
	for _, secret := range secretPatterns {
		if !slices.ContainsFunc(secret.words, func(word string) bool { return strings.Contains(lower, word) }) {
			continue
		}
		matches := secret.pattern.FindAllStringSubmatchIndex(line, -1)
		if matches == nil {
			continue
		}
		var out strings.Builder
		at := 0
		for _, m := range matches {
			from, to := m[len(m)-2], m[len(m)-1]
			if from < 0 || strings.HasPrefix(line[from:to], removed) {
				continue
			}
			out.WriteString(line[at:from])
			out.WriteString(removed)
			at = to
		}
		out.WriteString(line[at:])
		line = out.String()
	}
	return line
}

// plain removes terminal control codes and characters that can't be seen: one in the middle of a key
// would hide it from the scrubber, and one that turns the text around would mislead a reader.
func plain(s string) string {
	s = strings.ToValidUTF8(s, "\ufffd")
	if strings.ContainsAny(s, "\x1b\u009b") {
		s = terminalCodes.ReplaceAllString(s, "")
	}
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\r' || r == '\n' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, s)
}

// lineScrubber takes output in pieces of any size and gives it on in scrubbed lines. A secret that lies
// across two pieces is whole by then.
type lineScrubber struct {
	scrub *scrubber
	out   func(line string)

	partial []byte
	skip    bool // the rest of a line that was too long

	inKey   int // lines of a private key so far; 0: none
	command int // lines of a command so far; 0: none
	quoted  bool
	expect  bool // the command begins on the next line
}

func (l *lineScrubber) write(p []byte) {
	for len(p) > 0 {
		end := slices.Index(p, '\n')
		piece := p
		if end >= 0 {
			piece = p[:end]
		}
		if !l.skip {
			room := maxScrubLine - len(l.partial)
			l.partial = append(l.partial, piece[:min(len(piece), room)]...)
			if len(piece) > room {
				l.long()
			}
		}
		if end < 0 {
			return
		}
		if !l.skip {
			l.whole(string(l.partial))
		}
		l.partial, l.skip = l.partial[:0], false
		p = p[end+1:]
	}
}

// long gives on the beginning of a line that is too long. What the cut may have split goes: everything
// after the last space.
func (l *lineScrubber) long() {
	text := string(l.partial)
	l.partial, l.skip = nil, true
	if at := strings.LastIndexByte(text, ' '); at > 0 {
		l.whole(text[:at] + " [the rest of the line is cut]")
	} else {
		l.whole("[a long line is cut]")
	}
}

func (l *lineScrubber) flush() {
	if len(l.partial) > 0 {
		l.whole(string(l.partial))
	}
	l.partial, l.skip = nil, false
}

func (l *lineScrubber) whole(text string) {
	// A terminal shows each part over the last one.
	for part := range strings.SplitSeq(strings.Trim(plain(text), "\r"), "\r") {
		l.one(strings.TrimRight(part, " \t"))
	}
}

func (l *lineScrubber) one(line string) {
	if l.inKey > 0 {
		l.inKey++
		if endsKey.MatchString(line) || l.inKey > maxScrubBlock {
			l.inKey = 0
		}
		return
	}
	if l.command > 0 || l.expect && commandAlone.MatchString(line) || commandAlone.MatchString(line) {
		l.expect = false
		l.follow(line)
		return
	}
	l.expect = false
	if m := commandInText.FindStringSubmatch(line); m != nil {
		line = m[1] + " [command removed]"
		if strings.TrimSpace(m[2]) == "" {
			l.expect = true
		} else {
			l.follow(m[2])
		}
	}
	if m := optionsInText.FindStringSubmatch(line); m != nil {
		line = m[1] + " " + removed
	}
	if at := beginsKey.FindStringIndex(line); at != nil && !endsKey.MatchString(line[at[1]:]) {
		l.inKey = 1
	}
	line = l.scrub.line(line)
	if len(line) > maxShownLine {
		cut := maxShownLine
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		line = line[:cut] + " [the rest of the line is cut]"
	}
	l.out(line)
}

// follow reads a line of a command as a shell would, to see whether the command goes on: in quotes, or
// after a backslash.
func (l *lineScrubber) follow(line string) {
	escaped := false
	for i := 0; i < len(line); i++ {
		switch {
		case escaped:
			escaped = false
		case line[i] == '\'':
			l.quoted = !l.quoted
		case line[i] == '\\' && !l.quoted:
			escaped = true
		}
	}
	l.command++
	if !l.quoted && !escaped || l.command > maxScrubBlock {
		l.command, l.quoted = 0, false
	}
}
