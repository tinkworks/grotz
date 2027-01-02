package main

// Keeps secrets off a page, before its text leaves this network namespace: the caller's own key and the
// machine's exactly, and what looks like a secret by pattern. That second part is best effort: a program
// that prints a secret in some other form has put it on the page, and so pages need a login.

import (
	"cmp"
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
	// If set, the pattern ends where a value begins, and this says where the value ends, or -1 if it is none.
	end func(l *scrubbed, name string, from int) int
}

func words(w ...string) []string       { return w }
func re(pattern string) *regexp.Regexp { return regexp.MustCompile(pattern) }

var secretWords = words("key", "token", "secret", "passw", "passphrase", "pwd", "credential", "_auth")

// A quote after a name, with backslashes before it if the text is JSON within a string.
const nameEnd = `(?:\\*["'])?`

var (
	// Terminal control: CSI, OSC, other strings, and what else begins with ESC.
	terminalCodes = regexp.MustCompile("(?:\x1b\\[|\u009b)[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|\x1b[PX^_][^\x1b]*(?:\x1b\\\\)?|\x1b[ -/]*[0-~]?")

	// The last group of each pattern's match is removed, or the whole match without one, or what end finds. A pattern is tried
	// only on a line that has one of its words, in lower case: a long log would take seconds otherwise.
	secretPatterns = []secretPattern{
		{words("authorization"), re(`(?i)(?:proxy-)?authorization` + nameEnd + `\s*[:=]\s*(.+)`), false, nil},
		{words("cookie"), re(`(?i)\b(?:set-)?cookie` + nameEnd + `\s*:\s*(.+)`), false, nil},
		{words("x-grotz-key"), re(`(?i)x-grotz-key` + nameEnd + `\s*[:=]\s*` + nameEnd + `([^\s"'\\]+)`), false, nil},
		// Bazel's flags that carry headers and environment.
		{words("--"), re(`--[a-z_]*(?:header|_env|credential_helper)[= ]`), false, optionEnd},

		// By name. NAME=value:
		{secretWords, re(`(?i)(?:key|token|secret|passwd|password|passphrase|pwd|credential|_auth)[a-z0-9_.-]*` + nameEnd + `=`), false, valueEnd},
		{words("pass"), re(`(?i)(?:\b|[a-z0-9]_)pass` + nameEnd + `=`), false, valueEnd},
		{words("pass"), re(`(?i)[a-z0-9][_-]pass` + nameEnd + `\s*[:=]\s*`), false, valueEnd},
		// With spaces, or a colon. These names are seldom anything else:
		{secretWords, re(`(?i)(?:secret|passwd|password|passphrase|pwd|(?:api|access|private|secret|auth)[_-]?(?:key|token)(?:[_-]id)?)` + nameEnd + `\s*[:=]\s*`), false, valueEnd},
		// and these are, in programs, so the value has to look like a secret.
		{secretWords, re(`(?i)(?:key|token|secret|credential)[a-z0-9_.-]*` + nameEnd + `\s*[:=]\s*`), false, likelyEnd},
		// As a flag's own word, and curl's.
		{words("--"), re(`(?i)--[a-z0-9_-]*(?:password|passphrase|token|secret|api-?key)\s+`), false, flagEnd},
		{words(" -u", "--user"), re(`\s(?:-u|--user)[= ]*["']?([^\s:"']+:[^\s"']+)`), false, nil},
		// In an address.
		{words("://"), re(`(?i)[a-z0-9]://`), false, loginEnd},
		{words("sig", "code=", "auth="), re(`(?i)[?&](?:sig|signature|x-(?:amz|goog)-(?:signature|credential)|code|auth)=([^\s&"']+)`), false, nil},
		{words("hooks.slack.com", "discord"), re(`(?:hooks\.slack\.com/(?:services|workflows|triggers)|discord(?:app)?\.com/api/webhooks)/([^\s"']+)`), false, nil},

		// By form.
		{words("bearer"), re(`(?i)\bbearer\s+([a-z0-9+/_=.~-]{8,})`), false, nil},
		{words("basic"), re(`(?i)\bbasic\s+`), false, basicEnd},
		{words("gh"), re(`gh[pousr]_[A-Za-z0-9]{16,}`), false, nil},
		{words("github_pat_"), re(`github_pat_[A-Za-z0-9_]{16,}`), false, nil},
		{words("gl"), re(`\bgl[a-z]{2,8}-[A-Za-z0-9_.-]{16,}`), true, nil},
		{words("npm_", "pypi-", "dckr_", "hf_", "dop_v1_", "npg_", "shp", "lin_api_", "nvapi-"), re(`(?:npm_|pypi-|dckr_[a-z]+_|hf_|dop_v1_|npg_|shp[a-z]{2}_|lin_api_|nvapi-)[A-Za-z0-9_-]{12,}`), true, nil},
		{words("akia", "asia", "abia", "acca"), re(`\b(?:AKIA|ASIA|ABIA|ACCA)[A-Z0-9]{12,}`), false, nil},
		{words("sk-", "sk_", "rk_", "whsec_"), re(`\b(?:sk-|[sr]k_(?:live|test)_|whsec_)[A-Za-z0-9_-]{16,}`), true, nil},
		{words("xox", "xapp-"), re(`\b(?:xox[a-z](?:\.[a-z]+)?|xapp)-[A-Za-z0-9-]{8,}`), false, nil},
		{words("aiza", "gocspx-", "ya29."), re(`\b(?:AIza|GOCSPX-|ya29\.)[A-Za-z0-9_.-]{16,}`), false, nil},
		// Cloudflare: user, account and global keys, and the key of an origin's certificate.
		{words("cf", "v1.0-"), re(`\b(?:cf(?:ut|at|k)_[A-Za-z0-9_-]{16,}|v1\.0-[0-9a-f]{16,}-[0-9a-f]{32,})`), false, nil},
		{words("flyv1", "fo1_", "fm1", "fm2_"), re(`(?:\bFlyV1 \S+|\b(?:fo1|fm1[a-z]?|fm2)_[A-Za-z0-9+/_=,-]{16,})`), false, nil},
		{words("hvs.", "hvb.", "sg."), re(`\b(?:hv[sb]\.[A-Za-z0-9_-]{16,}|SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,})`), false, nil},
		{words("age-secret-key-"), re(`AGE-SECRET-KEY-[A-Z0-9-]+`), false, nil},
		{words("eyj"), re(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]*)*`), false, nil},
		{words("private key"), re(keyBegin + `.*?(?:` + keyEnd + `|$)`), false, nil},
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
type scrubber struct {
	exact *strings.Replacer
	parts map[string]struct{} // each partSize bytes in a row of a known secret, in every form
}

// So much of a known secret in a row is removed even if the rest isn't there: a line can end within it, as
// base64's do after 76 characters, and what comes before or after it changes the base64 of its ends.
const partSize = 16

func newScrubber(secrets []string) scrubber {
	var forms []string
	for _, secret := range secrets {
		if len(secret) < 8 {
			continue
		}
		forms = append(forms, secret, strings.ToUpper(secret))
		for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			forms = append(forms, encoding.EncodeToString([]byte(secret)))
			// Base64 takes 3 bytes at a time, so a secret looks different after each number of bytes before it.
			for before := range 3 {
				text := encoding.EncodeToString(append(make([]byte, before), secret...))
				// Only the characters that hold nothing but the secret: the others depend on what is around it.
				forms = append(forms, text[(before*8+5)/6:(before+len(secret))*8/6])
			}
		}
	}
	// The longest first: at one place, the first that fits is taken.
	slices.SortFunc(forms, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	var pairs []string
	parts := map[string]struct{}{}
	for _, form := range slices.Compact(forms) {
		pairs = append(pairs, form, removed)
		for i := 0; i+partSize <= len(form); i++ {
			parts[form[i:i+partSize]] = struct{}{}
		}
	}
	return scrubber{strings.NewReplacer(pairs...), parts}
}

// removeParts removes what is left of a known secret that isn't there as a whole.
func (s *scrubber) removeParts(line string) string {
	if len(s.parts) == 0 {
		return line
	}
	var out strings.Builder
	at := 0
	for i := 0; i+partSize <= len(line); i++ {
		if _, known := s.parts[line[i:i+partSize]]; !known {
			continue
		}
		out.WriteString(line[at:i])
		out.WriteString(removed)
		at = i + partSize
		for at < len(line) {
			if _, known := s.parts[line[at+1-partSize:at+1]]; !known {
				break
			}
			at++
		}
		i = at - 1
	}
	return out.String() + line[at:]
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
		text := scrubbed{line: line}
		for _, m := range matches {
			from, to := m[len(m)-2], m[len(m)-1]
			if secret.end != nil {
				from = to
				// Within what the last match hid, nothing is looked at again: that could take a time that
				// grows with the square of the line.
				if from < at || from == len(line) {
					continue
				}
				to = secret.end(&text, line[m[0]:from], from)
			}
			if from < 0 || to <= from || strings.HasPrefix(line[from:to], removed) ||
				secret.digit && !strings.ContainsAny(line[from:to], "0123456789=") {
				continue
			}
			out.WriteString(line[at:from])
			out.WriteString(removed)
			at = to
		}
		out.WriteString(line[at:])
		line = out.String()
	}
	return s.removeParts(line) // last: a hole in another secret would hide it from its pattern
}

// scrubbed is a line while one pattern goes over it.
type scrubbed struct {
	line string
	// The end of the last word that loginEnd looked at, and its last @.
	wordEnd, lastAt int
}

// quotedEnd is the end of the quoted text that begins at from, maybe with backslashes before its quotes, and
// how many of those there are. Without an end, it is the line's. -1: no quote is there.
func quotedEnd(line string, from int) (end, slashes int) {
	i := from
	for i < len(line) && line[i] == '\\' {
		i++
	}
	if slashes = i - from; i == len(line) || line[i] != '"' && line[i] != '\'' {
		return -1, 0
	}
	quote, run := line[i], 0
	for i++; i < len(line); i++ {
		switch {
		case line[i] == '\\':
			run++
			continue
		// A quote within the text has more backslashes than the ones around it.
		case line[i] == quote && (slashes == 0 && run%2 == 0 || slashes > 0 && run <= slashes):
			return i + 1, slashes
		}
		run = 0
	}
	return len(line), slashes
}

// wordEnd is the end of a value: quoted text, or a word as a shell reads it, like it\'s or 'it'\”s.
func wordEnd(line string, from int) int {
	quoted := false
	for i := from; i < len(line); i++ {
		if i == from || line[i-1] == '=' || quoted && (line[i] == '"' || line[i] == '\'') {
			if end, slashes := quotedEnd(line, i); end >= 0 {
				if slashes > 0 || end == len(line) || !isLetterOrDigit(line[end]) && !strings.ContainsRune(`\"'`, rune(line[end])) {
					return end
				}
				i, quoted = end, true
				if line[i] == '"' || line[i] == '\'' {
					i-- // one more quoted part
					continue
				}
			}
		}
		if line[i] == '\\' {
			i++ // what comes after it belongs to the word, a space too
		} else if isSpace(line[i]) {
			return i
		}
	}
	return len(line)
}

// valueEnd is the end of any value, but the second character of == and :: begins none.
func valueEnd(l *scrubbed, name string, from int) int {
	if l.line[from] == '=' || l.line[from] == ':' && !strings.HasSuffix(name, "=") {
		return -1
	}
	return wordEnd(l.line, from)
}

// flagEnd is the end of a flag's value in the next word, which is none if it is a flag too.
func flagEnd(l *scrubbed, _ string, from int) int {
	if l.line[from] == '-' {
		return -1
	}
	return wordEnd(l.line, from)
}

// optionEnd is the end of a flag's value, whatever it begins with.
func optionEnd(l *scrubbed, _ string, from int) int { return wordEnd(l.line, from) }

// likelyEnd is the end of a value that looks like a secret. Compilers print "expected token: identifier1"
// and "token: 'identifier'", so after a colon, a short plain word is none, except in JSON.
func likelyEnd(l *scrubbed, name string, from int) int {
	line := l.line
	name, colon := strings.CutSuffix(strings.TrimRight(name, spaces), ":")
	prose := colon && !strings.HasSuffix(name, `"`) && !strings.HasSuffix(name, "'")
	if end, _ := quotedEnd(line, from); end >= 0 {
		text := strings.Trim(line[from:end], `\"'`)
		if len(text) < 4 || prose && len(text) < 16 && plainWord.MatchString(text) && !strings.ContainsAny(text, "0123456789") {
			return -1
		}
		return wordEnd(line, from)
	}
	if !isSpace(line[from-1]) {
		return -1
	}
	end := from
	for end < len(line) && (isLetterOrDigit(line[end]) || strings.IndexByte("+/_=.-", line[end]) >= 0) {
		end++
	}
	text := line[from:end]
	if len(text) >= 16 {
		return end
	}
	if len(text) < 8 || !strings.ContainsAny(text, "0123456789=") || strings.Contains(text, ".") ||
		end < len(line) && !isSpace(line[end]) && line[end] != ',' && line[end] != ';' ||
		prose && plainWord.MatchString(text) {
		return -1
	}
	return end
}

// basicEnd is the end of what comes after "basic" if it is a login, and not a word like "configuration2".
func basicEnd(l *scrubbed, _ string, from int) int {
	line, end := l.line, from
	for end < len(line) && (isLetterOrDigit(line[end]) || line[end] == '+' || line[end] == '/') {
		end++
	}
	text := line[from:end]
	for range 2 {
		if end < len(line) && line[end] == '=' {
			end++
		}
	}
	if len(text) < 8 || end < len(line) && !isSpace(line[end]) && strings.IndexByte(`\"'`, line[end]) < 0 {
		return -1
	}
	login, err := base64.RawStdEncoding.DecodeString(text)
	if err == nil && utf8.Valid(login) && strings.Contains(string(login), ":") ||
		strings.ContainsAny(line[from:end], "0123456789=") && !plainWord.MatchString(line[from:end]) {
		return end
	}
	return -1
}

// loginEnd is the end of the login in an address. A password can have an @ or a / that should have been
// escaped, so with one, all is hidden up to the word's last @. What looks like a port is no password:
// https://host:8080/a@b stays.
func loginEnd(l *scrubbed, _ string, from int) int {
	rest := l.line[from:]
	host := rest
	if i := strings.IndexAny(rest, "/?#"+spaces); i >= 0 {
		host = rest[:i]
	}
	login, end := host, -1
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		login, end = host[:at], from+at
	}
	if login == "git" { // git@host
		return -1
	}
	_, password, found := strings.Cut(login, ":")
	if !found || end < 0 && (host[0] == '[' || portOnly.MatchString(password)) {
		return end
	}
	if from >= l.wordEnd {
		word := rest
		if i := strings.IndexAny(rest, spaces+`"`); i >= 0 {
			word = rest[:i]
		}
		l.wordEnd, l.lastAt = from+len(word), from+strings.LastIndexByte(word, '@')
	}
	if l.lastAt < from {
		return end
	}
	return max(end, l.lastAt)
}

const spaces = " \t\n\f\r"

func isSpace(c byte) bool { return strings.IndexByte(spaces, c) >= 0 }
func isLetterOrDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

var (
	// A name or a word of prose: identifier, parseError2, BAD_NAME.
	plainWord = regexp.MustCompile(`^(?:[A-Z]{3,}(?:_[A-Z]{2,})*|[A-Za-z][a-z]{2,}(?:_?[A-Za-z][a-z]{2,})*)[0-9]?$`)
	portOnly  = regexp.MustCompile(`^[0-9]{0,5}(?:$|["'),;\]}>\\])`)
)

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
