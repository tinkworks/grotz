package main

// Keeps secrets off a page, before its text leaves this network namespace: the caller's own key and the
// machine's exactly, and what looks like a secret by pattern. That second part is best effort: a program
// that prints a secret in some other form has put it on the page, and so pages need a login.

import (
	"encoding/base64"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	removed = "[removed]"
	// Lines are scrubbed whole, so this much is held for a line whose end hasn't come.
	maxScrubLine = 64 << 10
	maxShownLine = 16 << 10
	maxScrubName = 4 << 10
	// Of a large piece of output, only the lines that begin in its first and its last bytes are scrubbed and
	// shown: a page keeps no more, and scrubbing can take a second for each MB.
	maxScrubHead = 64 << 10
	maxScrubTail = maxPageTerminal
	// A private key or a command that never ends must not swallow the rest.
	maxKeyLines     = 500
	maxCommandLines = 5000
)

// The lines around a private key, PGP's and SSH2's too.
const (
	keyBegin = `-{4,5} ?BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)? ?-{4,5}`
	keyEnd   = `-{4,5} ?END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)? ?-{4,5}`
)

type secretPattern struct {
	words   []string
	pattern *regexp.Regexp
	digit   bool // what it finds is a secret only with a digit or a =, which words of prose don't have
}

func words(w ...string) []string       { return w }
func re(pattern string) *regexp.Regexp { return regexp.MustCompile(pattern) }

var secretWords = words("key", "token", "secret", "passw", "passphrase", "pwd", "credential", "_auth")

var (
	// Terminal control: CSI, OSC, other strings, and what else begins with ESC.
	terminalCodes = regexp.MustCompile("(?:\x1b\\[|\u009b)[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|\x1b[PX^_][^\x1b]*(?:\x1b\\\\)?|\x1b[ -/]*[0-~]?")

	// The last group of each pattern's match is removed, or the whole match without one. A pattern is tried
	// only on a line that has one of its words, in lower case: a long log would take seconds otherwise.
	secretPatterns = []secretPattern{
		{words("authorization"), re(`(?i)(?:proxy-)?authorization["']?\s*[:=]\s*(.+)`), false},
		{words("cookie"), re(`(?i)\b(?:set-)?cookie["']?\s*:\s*(.+)`), false},
		{words("x-grotz-key"), re(`(?i)x-grotz-key["']?\s*[:=]\s*["']?([^\s"']+)`), false},
		// Bazel's flags that carry headers and environment.
		{words("--"), re(`--[a-z_]*(?:header|_env|credential_helper)[= ]("[^"]*(?:"|$)|'[^']*(?:'|$)|[^\s]+)`), false},

		// By name. NAME=value:
		{secretWords, re(`(?i)[a-z0-9_.-]*(?:key|token|secret|passwd|password|passphrase|pwd|credential|_auth)[a-z0-9_.-]*["']?=("[^"]*(?:"|$)|'[^']*(?:'|$)|[^\s=]\S*)`), false},
		{words("pass"), re(`(?i)(?:\b|[a-z0-9]_)pass["']?=("[^"]*(?:"|$)|'[^']*(?:'|$)|[^\s=]\S*)`), false},
		{words("pass"), re(`(?i)[a-z0-9][_-]pass["']?\s*[:=]\s*("[^"]*(?:"|$)|'[^']*(?:'|$)|[^\s:=]\S*)`), false},
		// With spaces, or a colon. These names are seldom anything else:
		{secretWords, re(`(?i)(?:secret|passwd|password|passphrase|pwd|(?:api|access|private|secret|auth)[_-]?(?:key|token)(?:[_-]id)?)["']?\s*[:=]\s*("[^"]*(?:"|$)|'[^']*(?:'|$)|[^\s:=]\S*)`), false},
		// and these are, in programs, so the value has to look like a secret.
		{secretWords, re(`(?i)[a-z0-9_.-]*(?:key|token|secret|credential)[a-z0-9_.-]*["']?\s*[:=]\s*("[^"]{4,}(?:"|$)|'[^']{4,}(?:'|$))`), false},
		{secretWords, re(`(?i)[a-z0-9_.-]*(?:key|token|secret|credential)[a-z0-9_.-]*["']?\s*[:=]\s+([a-z0-9+/_=.-]{16,})`), false},
		{secretWords, re(`(?i)[a-z0-9_.-]*(?:key|token|secret|credential)[a-z0-9_.-]*["']?\s*[:=]\s+([a-z0-9+/_=-]{8,})(?:[\s,;]|$)`), true},
		// As a flag's own word, and curl's.
		{words("--"), re(`(?i)--[a-z0-9_-]*(?:password|passphrase|token|secret|api-?key)\s+("[^"]*(?:"|$)|'[^']*(?:'|$)|[^\s-]\S*)`), false},
		{words(" -u", "--user"), re(`\s(?:-u|--user)[= ]*["']?([^\s:"']+:[^\s"']+)`), false},
		// In an address.
		{words("://"), re(`(?i)[a-z][a-z0-9+.-]*://([^\s/@]+)@`), false},
		{words("sig", "code=", "auth="), re(`(?i)[?&](?:sig|signature|x-(?:amz|goog)-(?:signature|credential)|code|auth)=([^\s&"']+)`), false},
		{words("hooks.slack.com", "discord"), re(`(?:hooks\.slack\.com/(?:services|workflows|triggers)|discord(?:app)?\.com/api/webhooks)/([^\s"']+)`), false},

		// By form.
		{words("bearer"), re(`(?i)\bbearer\s+([a-z0-9+/_=.~-]{8,})`), false},
		{words("basic"), re(`(?i)\bbasic\s+([a-z0-9+/]{8,}={0,2})(?:[\s"']|$)`), true},
		{words("gh"), re(`gh[pousr]_[A-Za-z0-9]{16,}`), false},
		{words("github_pat_"), re(`github_pat_[A-Za-z0-9_]{16,}`), false},
		{words("gl"), re(`\bgl[a-z]{2,8}-[A-Za-z0-9_.-]{16,}`), true},
		{words("npm_", "pypi-", "dckr_", "hf_", "dop_v1_", "npg_", "shp", "lin_api_", "nvapi-"), re(`(?:npm_|pypi-|dckr_[a-z]+_|hf_|dop_v1_|npg_|shp[a-z]{2}_|lin_api_|nvapi-)[A-Za-z0-9_-]{12,}`), true},
		{words("akia", "asia", "abia", "acca"), re(`\b(?:AKIA|ASIA|ABIA|ACCA)[A-Z0-9]{12,}`), false},
		{words("sk-", "sk_", "rk_", "whsec_"), re(`\b(?:sk-|[sr]k_(?:live|test)_|whsec_)[A-Za-z0-9_-]{16,}`), true},
		{words("xox", "xapp-"), re(`\b(?:xox[a-z](?:\.[a-z]+)?|xapp)-[A-Za-z0-9-]{8,}`), false},
		{words("aiza", "gocspx-", "ya29."), re(`\b(?:AIza|GOCSPX-|ya29\.)[A-Za-z0-9_.-]{16,}`), false},
		// Cloudflare: user, account and global keys, and the key of an origin's certificate.
		{words("cf", "v1.0-"), re(`\b(?:cf(?:ut|at|k)_[A-Za-z0-9_-]{16,}|v1\.0-[0-9a-f]{16,}-[0-9a-f]{32,})`), false},
		{words("flyv1", "fo1_", "fm1", "fm2_"), re(`(?:\bFlyV1 \S+|\b(?:fo1|fm1[a-z]?|fm2)_[A-Za-z0-9+/_=,-]{16,})`), false},
		{words("hvs.", "hvb.", "sg."), re(`\b(?:hv[sb]\.[A-Za-z0-9_-]{16,}|SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,})`), false},
		{words("age-secret-key-"), re(`AGE-SECRET-KEY-[A-Z0-9-]+`), false},
		{words("eyj"), re(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]*)*`), false},
		{words("private key"), re(keyBegin + `.*?(?:` + keyEnd + `|$)`), false},
	}
	beginsKey = re(keyBegin)
	endsKey   = re(keyEnd)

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
			if from < 0 || strings.HasPrefix(line[from:to], removed) ||
				secret.digit && !strings.ContainsAny(line[from:to], "0123456789=") || line[from:to] == "git" { // git@host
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
	if !strings.ContainsFunc(s, func(r rune) bool { return r != '\t' && (r < ' ' || r > '~') }) {
		return s
	}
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
	hide    bool // this line is in the middle of a large piece: nothing of it is shown
	hidden  int  // lines since the last one that was shown

	// A line that is too long. Only its beginning is shown, but all of it is looked at for where a command
	// or a private key begins or ends.
	skip bool   // its rest is coming
	end  []byte // its last bytes

	inKey   int // lines of a private key so far; 0: none
	command int // lines of a command so far; 0: none
	quoted  bool
	escaped bool
	follows bool // the command goes on in the rest of this line
}

func (l *lineScrubber) write(p []byte) {
	size := len(p)
	for len(p) > 0 {
		if len(l.partial) == 0 && !l.skip {
			at := size - len(p)
			l.hide = at >= maxScrubHead && at < size-maxScrubTail
		}
		end := slices.Index(p, '\n')
		piece := p
		if end >= 0 {
			piece = p[:end]
		}
		if !l.skip {
			room := min(len(piece), maxScrubLine-len(l.partial))
			l.partial = append(l.partial, piece[:room]...)
			if piece = piece[room:]; len(piece) > 0 {
				l.long()
			}
		}
		if l.skip {
			l.more(piece)
		}
		if end < 0 {
			return
		}
		l.finish()
		p = p[end+1:]
	}
}

// finish is the end of a line.
func (l *lineScrubber) finish() {
	if !l.skip {
		l.whole(string(l.partial))
		l.partial = l.partial[:0]
		return
	}
	l.skip = false
	if l.follows {
		l.follows = false
		l.endFollow()
	}
	// The last of each in the line.
	begin, end := lastMatch(beginsKey, l.end), lastMatch(endsKey, l.end)
	if begin > end {
		l.inKey = 1
	} else if end >= 0 {
		l.inKey = 0
	}
}

func lastMatch(pattern *regexp.Regexp, text []byte) int {
	all := pattern.FindAllIndex(text, -1)
	if all == nil {
		return -1
	}
	return all[len(all)-1][0]
}

// long shows the beginning of a line that is too long. What the cut may have split goes: everything after
// the last space.
func (l *lineScrubber) long() {
	text := string(l.partial)
	at := max(strings.LastIndexByte(text, ' '), 0)
	l.partial, l.end, l.skip = nil, nil, true
	l.one(strings.ReplaceAll(plain(text[:at]), "\r", " "))
	l.more([]byte(text[at:]))
}

// more looks at the rest of a line that is too long.
func (l *lineScrubber) more(piece []byte) {
	if l.follows {
		l.feed(string(piece))
	}
	const enough = 200 // for the lines around a private key
	l.end = append(l.end, piece[max(len(piece)-enough, 0):]...)
	l.end = l.end[max(len(l.end)-enough, 0):]
}

func (l *lineScrubber) flush() {
	if len(l.partial) > 0 || l.skip {
		l.finish()
	}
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
		if endsKey.MatchString(line) || l.inKey > maxKeyLines {
			l.inKey = 0
		}
		return
	}
	if l.command > 0 || commandAlone.MatchString(line) {
		l.follow(line)
		return
	}
	if strings.Contains(line, "error executing ") {
		if m := commandInText.FindStringSubmatch(line); m != nil {
			line = m[1] + " [command removed]"
			if strings.TrimSpace(m[2]) != "" {
				l.follow(m[2])
			}
		}
	}
	if strings.Contains(line, "options:") || strings.Contains(line, "applicable config definition") {
		if m := optionsInText.FindStringSubmatch(line); m != nil {
			line = m[1] + " " + removed
		}
	}
	if at := beginsKey.FindStringIndex(line); at != nil && !endsKey.MatchString(line[at[1]:]) {
		l.inKey = 1
	}
	if l.hide {
		l.hidden++
		return
	}
	if l.hidden > 0 {
		l.out("[" + strconv.Itoa(l.hidden) + " lines are left out]")
		l.hidden = 0
	}
	line = l.scrub.line(line)
	if len(line) > maxShownLine {
		cut := maxShownLine
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		line = line[:cut] + " [the rest of the line is cut]"
	} else if l.skip {
		line += " [the rest of the line is cut]"
	}
	l.out(line)
}

// follow reads a line of a command as a shell would, to see whether the command goes on: in quotes, or
// after a backslash. Of a line that is too long, the rest comes through more.
func (l *lineScrubber) follow(line string) {
	l.feed(line)
	if l.skip {
		l.follows = true
	} else {
		l.endFollow()
	}
}

func (l *lineScrubber) feed(text string) {
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] == '\r':
		case l.escaped:
			l.escaped = false
		case text[i] == '\'':
			l.quoted = !l.quoted
		case text[i] == '\\' && !l.quoted:
			l.escaped = true
		}
	}
}

func (l *lineScrubber) endFollow() {
	l.command++
	if !l.quoted && !l.escaped || l.command > maxCommandLines {
		l.command, l.quoted = 0, false
	}
	l.escaped = false
}
