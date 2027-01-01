package main

// What is kept of a build, by an allowlist: a field that isn't read here is never stored. Bazel's events
// also hold its command line, options, environment, workspace status and metadata, and keys are in those.

import (
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxPagePatterns = 50
	maxPageFailures = 200
	maxPageErrors   = 50 // stretches of error output
	maxPageError    = 32 << 10
	maxPageTerminal = 256 << 10
	maxPageLabel    = 300
	maxPageRunners  = 20
)

// The states of a page.
const (
	stateRunning  = "running"
	stateLost     = "lost" // no more events came, and there was no end
	stateFinished = "finished"
)

// buildPage is what goes to `proxy results`, as a line of JSON. Times are Unix milliseconds of Bazel's
// clock, except Seen.
type buildPage struct {
	Tenant       string     `json:"tenant"`
	Invocation   string     `json:"invocation"`
	State        string     `json:"state"`
	Seen         int64      `json:"seen"`
	Connections  int        `json:"connections"`
	Partial      bool       `json:"partial,omitempty"`
	Rival        bool       `json:"rival,omitempty"`
	Command      string     `json:"command,omitempty"`
	Bazel        string     `json:"bazel,omitempty"`
	Patterns     []string   `json:"patterns,omitempty"`
	MorePatterns int        `json:"more_patterns,omitempty"`
	Started      int64      `json:"started,omitempty"`
	Finished     int64      `json:"finished,omitempty"`
	ExitKnown    bool       `json:"exit_known,omitempty"`
	ExitCode     int64      `json:"exit_code,omitempty"`
	ExitName     string     `json:"exit_name,omitempty"`
	Built        int        `json:"built,omitempty"`
	NotBuilt     int        `json:"not_built,omitempty"` // skipped, or the build ended before them
	TestsPassed  int        `json:"tests_passed,omitempty"`
	TestsFlaky   int        `json:"tests_flaky,omitempty"`
	TestsFailed  int        `json:"tests_failed,omitempty"`
	Failures     []*failure `json:"failures,omitempty"`
	MoreFailures int        `json:"more_failures,omitempty"`
	Errors       []string   `json:"errors,omitempty"` // that name none of the failures
	MoreErrors   int        `json:"more_errors,omitempty"`
	Metrics      *metrics   `json:"metrics,omitempty"`
	Terminal     string     `json:"terminal,omitempty"`
	TerminalCut  bool       `json:"terminal_cut,omitempty"`
}

// failure is a label that something went wrong with.
type failure struct {
	Label   string       `json:"label"`
	Target  bool         `json:"target,omitempty"` // it was asked for, and wasn't built
	Reason  string       `json:"reason,omitempty"`
	Actions []failedStep `json:"actions,omitempty"`
	Test    *failedTest  `json:"test,omitempty"`
	Errors  []string     `json:"errors,omitempty"`
}

type failedStep struct {
	Mnemonic string `json:"mnemonic"`
	Exit     int64  `json:"exit"`
}

type failedTest struct {
	Status   string `json:"status"`
	Attempts int64  `json:"attempts"`
	Millis   int64  `json:"millis"`
}

type metrics struct {
	Actions      int64    `json:"actions"`
	WallMillis   int64    `json:"wall"`
	CPUMillis    int64    `json:"cpu"`
	CriticalPath int64    `json:"critical"`
	CacheHits    int64    `json:"cache_hits"` // of Bazel's own action cache, on the client
	CacheMisses  int64    `json:"cache_misses"`
	Runners      []runner `json:"runners,omitempty"`
}

type runner struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// besBuild is a build whose events arrive.
type besBuild struct {
	// Under besIngest.mu.
	tenant      string
	owner       *besConn  // the stream that counts
	taken       time.Time // when owner took it over
	left        time.Time // when owner ended; zero while it is open
	over        bool      // the same as done
	connections int
	rival       bool

	// The rest is under mu, which is held while an event is scrubbed.
	mu     sync.Mutex
	last   int64 // the highest sequence number taken
	began  time.Time
	sent   time.Time
	dirty  bool
	sawEnd bool // BuildFinished
	done   bool // its last page is sent
	failed int

	scrub          scrubber
	stdout, stderr lineScrubber
	page           buildPage
	failures       map[string]*failure
	passed         map[string]int // tests that are counted, by label, with their status
	terminal       []byte
	errors         []errorText
	inError        bool
}

// errorText is a stretch of the terminal's output that is about label.
type errorText struct {
	label string
	text  []byte
	cut   bool
}

func newBesBuild(conn *besConn, invocation string, now time.Time) *besBuild {
	b := &besBuild{
		tenant: conn.tenant, owner: conn, connections: 1, began: now, taken: now, sent: now, scrub: newScrubber(conn.secrets),
		failures: map[string]*failure{}, passed: map[string]int{},
		page: buildPage{Tenant: conn.tenant, Invocation: invocation, State: stateRunning},
	}
	b.stdout = lineScrubber{scrub: &b.scrub, out: b.line}
	b.stderr = lineScrubber{scrub: &b.scrub, out: b.line}
	return b
}

// short keeps a name: no control codes, no keys, one line.
func (b *besBuild) short(value []byte) string {
	if len(value) > maxScrubName {
		return "[a name that is too long]" // not its beginning, which could end within a secret
	}
	s := b.scrub.line(strings.Join(strings.Fields(plain(string(value))), " "))
	if r := []rune(s); len(r) > maxPageLabel {
		s = string(r[:maxPageLabel]) + "…"
	}
	return s
}

// pageMillis keeps a time that can be shown.
func pageMillis(ms int64) int64 { return min(max(ms, 0), 253402300799999) }

func (b *besBuild) duration(data []byte, field uint64) int64 {
	value := lengthField(data, field)
	return pageMillis(number(value, 1)*1000 + number(value, 2)/1e6)
}

var testStatus = []string{"NO_STATUS", "PASSED", "FLAKY", "TIMEOUT", "FAILED", "INCOMPLETE", "REMOTE_FAILURE", "FAILED_TO_BUILD", "TOOL_HALTED_BEFORE_TESTING"}

// The reasons of an Aborted event that are failures. The others, such as SKIPPED and INCOMPLETE, are not
// the target's own.
var abortReasons = map[int64]string{2: "TIME_OUT", 3: "REMOTE_ENVIRONMENT_FAILURE", 4: "INTERNAL", 5: "LOADING_FAILURE", 6: "ANALYSIS_FAILURE", 11: "OUT_OF_MEMORY"}

// take keeps what is on the list of a google.devtools.build.v1.BuildEvent, and says whether it was the
// last one. The numbers are the fields of build_event_stream.proto.
func (b *besBuild) take(wrapped []byte) (last bool) {
	event, finished := bazelEvent(wrapped)
	if finished {
		return true
	}
	id := lengthField(event, 1)
	_ = eachField(event, func(field uint64, value []byte) error {
		switch field {
		case 3: // progress. In one event, what went to stderr comes before what went to stdout.
			b.stderr.write(lengthField(value, 2))
			b.stdout.write(lengthField(value, 1))
		case 4: // aborted
			if target := lengthField(id, 5); target != nil {
				if reason, ok := abortReasons[number(value, 1)]; ok {
					if f := b.failure(lengthField(target, 1)); f != nil {
						f.Target, f.Reason = true, reason
					}
				} else {
					b.page.NotBuilt++
				}
			}
		case 5: // started
			b.page.Bazel = b.short(lengthField(value, 3))
			b.page.Command = b.short(lengthField(value, 5))
			if b.page.Started = pageMillis(number(value, 2)); b.page.Started == 0 {
				b.page.Started = b.duration(value, 9)
			}
		case 6: // expanded
			_ = eachField(lengthField(id, 4), func(field uint64, pattern []byte) error {
				switch {
				case field != 1:
				case len(b.page.Patterns) < maxPagePatterns:
					b.page.Patterns = append(b.page.Patterns, b.short(pattern))
				default:
					b.page.MorePatterns++
				}
				return nil
			})
		case 7: // action: only those that failed, unless --build_event_publish_all_actions
			if number(value, 1) != 0 {
				break
			}
			label := lengthField(value, 5)
			if label == nil {
				label = lengthField(lengthField(id, 6), 2)
			}
			exit := number(value, 2)
			// The program's own exit code is in failure_detail.spawn.spawn_exit_code.
			if code := number(lengthField(lengthField(value, 11), 123), 3); code != 0 {
				exit = code
			}
			if f := b.failure(label); f != nil && len(f.Actions) < 10 {
				f.Actions = append(f.Actions, failedStep{b.short(lengthField(value, 8)), int64(int32(exit))})
			}
		case 8: // completed
			if number(value, 1) != 0 {
				b.page.Built++
			} else if f := b.failure(lengthField(lengthField(id, 5), 1)); f != nil {
				f.Target = true
			}
		case 9: // test_summary
			b.test(lengthField(lengthField(id, 7), 1), number(value, 5), number(value, 15), b.duration(value, 12), true)
		case 10: // test_result: one attempt
			result := lengthField(id, 8)
			b.test(lengthField(result, 1), number(value, 5), number(result, 4), b.duration(value, 11), false)
		case 14: // finished
			exit := lengthField(value, 3)
			b.sawEnd, b.page.ExitKnown = true, exit != nil
			b.page.ExitName, b.page.ExitCode = b.short(lengthField(exit, 1)), number(exit, 2)
			if b.page.Finished = pageMillis(number(value, 2)); b.page.Finished == 0 {
				b.page.Finished = b.duration(value, 5)
			}
			if b.page.ExitCode != 0 {
				b.failed++
			}
		case 24: // build_metrics
			actions, timing := lengthField(value, 1), lengthField(value, 5)
			cache := lengthField(actions, 7)
			m := &metrics{
				Actions: number(actions, 2), CPUMillis: number(timing, 1), WallMillis: number(timing, 2),
				CriticalPath: b.duration(timing, 6), CacheHits: number(cache, 3), CacheMisses: number(cache, 4),
			}
			_ = eachField(actions, func(field uint64, count []byte) error {
				if field == 6 && len(m.Runners) < maxPageRunners {
					m.Runners = append(m.Runners, runner{b.short(lengthField(count, 1)), number(count, 2)})
				}
				return nil
			})
			b.page.Metrics = m
		}
		return nil
	})
	return number(event, 20) != 0
}

// failure finds or makes the entry of a label. It is nil past the bound.
func (b *besBuild) failure(label []byte) *failure {
	name := strings.TrimPrefix(b.short(label), "@@")
	if name == "" {
		name = "(no label)"
	}
	b.failed++
	f := b.failures[name]
	if f == nil {
		if len(b.failures) >= maxPageFailures {
			b.page.MoreFailures++
			return nil
		}
		f = &failure{Label: name}
		b.failures[name] = f
		b.page.Failures = append(b.page.Failures, f)
	}
	return f
}

// test notes a test's status. A failed attempt may be followed by one that passes; the summary decides.
func (b *besBuild) test(label []byte, status, attempts, millis int64, summary bool) {
	name := "UNKNOWN"
	if status >= 0 && status < int64(len(testStatus)) {
		name = testStatus[status]
	}
	if status <= 2 { // none, passed or flaky
		if !summary {
			return
		}
		switch status {
		case 1:
			b.page.TestsPassed++
		case 2:
			b.page.TestsFlaky++
		}
		key := strings.TrimPrefix(b.short(label), "@@")
		if f := b.failures[key]; f != nil && f.Test != nil && status != 0 {
			f.Test = nil
			if !f.Target && len(f.Actions) == 0 && f.Reason == "" {
				delete(b.failures, key)
				for i, other := range b.page.Failures {
					if other == f {
						b.page.Failures = append(b.page.Failures[:i:i], b.page.Failures[i+1:]...)
						break
					}
				}
			}
		}
		return
	}
	if summary {
		b.page.TestsFailed++
	}
	if f := b.failure(label); f != nil {
		f.Test = &failedTest{Status: name, Attempts: pageMillis(attempts), Millis: millis}
	}
}

var (
	labelInText  = regexp.MustCompile(`(?:@{0,2}[A-Za-z0-9_.+~-]*)?//[A-Za-z0-9_/.+=,@~!#$%^-]*(?::[A-Za-z0-9_/.+=,@~!#$%^-]*[A-Za-z0-9_/+=@~])?`)
	ruleTarget   = regexp.MustCompile(`\(from .* target (\S+)\)`)
	startsError  = regexp.MustCompile(`^(?:(?:ERROR|FAIL|TIMEOUT|FLAKY): |={10,} Test output for )`)
	endsError    = regexp.MustCompile(`^(?:INFO: (?:From|Analyzed|Found|Elapsed|Build|Streaming|Invocation|Running|Repository|[0-9]+ process)|FAILED: |Target //|Use --verbose_failures|ERROR: Build did NOT|ERROR: Couldn't start the build|Executed [0-9]+ out of|//\S+ +(?:\(cached\) )?(?:PASSED|FAILED|TIMEOUT|FLAKY|NO STATUS))`)
	onlyProgress = regexp.MustCompile(`^(?:\[[0-9,]+ / [0-9,]+\]|(?:Loading|Analyzing|Computing main repo mapping): ?|    currently loading:|    .*; [0-9]+s(?: [a-z-]+)*(?: \.\.\.)?$)`)
	testRuler    = regexp.MustCompile(`^={80}$`)
)

// line takes a scrubbed line of the terminal's output.
func (b *besBuild) line(line string) {
	if onlyProgress.MatchString(line) || line == "" && len(b.terminal) == 0 {
		return
	}
	b.terminal = append(append(b.terminal, line...), '\n')
	if len(b.terminal) > maxPageTerminal+maxPageTerminal/4 {
		b.terminal = append([]byte(nil), b.terminal[cutAt(b.terminal):]...)
		b.page.TerminalCut = true
	}

	switch {
	case endsError.MatchString(line):
		b.inError = false
		return
	case startsError.MatchString(line):
		label := labelOf(line)
		if label == "" && b.inError {
			break // a program's own "ERROR:" in the output of its action
		}
		if b.inError = len(b.errors) < maxPageErrors; !b.inError {
			b.page.MoreErrors++
			return
		}
		b.errors = append(b.errors, errorText{label: label})
	}
	if !b.inError {
		return
	}
	e := &b.errors[len(b.errors)-1]
	if len(e.text)+len(line) >= maxPageError {
		if !e.cut {
			e.text = append(e.text, "[the rest is cut]\n"...)
		}
		e.cut = true
		return
	}
	if !e.cut {
		e.text = append(append(e.text, line...), '\n')
	}
	if testRuler.MatchString(line) {
		b.inError = false
	}
}

// labelOf is the target that an error is about.
func labelOf(line string) string {
	label := ""
	if m := ruleTarget.FindStringSubmatch(line); m != nil {
		label = m[1]
	} else {
		label = labelInText.FindString(line)
	}
	return strings.TrimPrefix(label, "@@")
}

// cutAt is where the last maxPageTerminal bytes begin, at a line.
func cutAt(text []byte) int {
	at := max(len(text)-maxPageTerminal, 0)
	for at > 0 && at < len(text) && text[at-1] != '\n' {
		at++
	}
	return at
}

// contents is the page as it stands, with each error at the failure it names.
func (b *besBuild) contents() buildPage {
	page := b.page
	page.Errors = nil
	page.Failures = make([]*failure, len(b.page.Failures))
	byLabel := map[string]*failure{}
	for i, f := range b.page.Failures {
		copied := *f
		copied.Errors = nil
		page.Failures[i], byLabel[f.Label] = &copied, &copied
	}
	for _, e := range b.errors {
		text := strings.TrimRight(string(e.text), "\n")
		if f := byLabel[e.label]; f != nil {
			f.Errors = append(f.Errors, text)
		} else {
			page.Errors = append(page.Errors, text)
		}
	}
	at := cutAt(b.terminal)
	page.Terminal = string(b.terminal[at:])
	page.TerminalCut = page.TerminalCut || at > 0
	return page
}
