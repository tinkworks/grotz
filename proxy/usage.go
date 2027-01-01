package main

// How much each tenant writes, and the limits on it (#90). The cache drops the files used longest ago, whoever
// made them, so a tenant that writes a lot pushes out the others' files. What counts is therefore what was
// written in the last 24 hours, not what is stored: files are shared by content, and nobody owns one.
//
// Counted are the bytes of uploads, while they pass, and the sizes of what remote actions made, which the
// workers store without passing here, from the answers to the caller. Over the soft limit nothing is
// refused. Over the hard one the tenant can only read until enough of it is more than 24 hours old.
//
// Without GROTZ_LIMITS nothing here runs: newUsage returns nil, and every method takes that.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	limitsEnv     = "GROTZ_LIMITS"
	usageFileName = "usage.json" // in recordsDir
	saveEvery     = time.Minute

	// The window is this hour and the 23 before it.
	windowHours = 24

	gigabyte  = 1e9
	maxLimit  = 1e6     // GB
	maxAmount = 1 << 56 // of anything in one hour; 48 of them still fit in an int64

	everyTenant = "*" // in GROTZ_LIMITS: the tenants it doesn't name, but not the legacy one
)

// The calls that add to the cache. Everything else is a read and never limited.
const (
	writePath         = "/google.bytestream.ByteStream/Write"
	batchUpdatePath   = "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchUpdateBlobs"
	updateResultPath  = "/build.bazel.remote.execution.v2.ActionCache/UpdateActionResult"
	executePath       = "/build.bazel.remote.execution.v2.Execution/Execute"
	waitExecutionPath = "/build.bazel.remote.execution.v2.Execution/WaitExecution"
)

// errOverLimit ends an upload that passes the hard limit.
var errOverLimit = errors.New("over the hard limit")

// limit is what a tenant may write in the window, in bytes.
type limit struct{ soft, hard int64 }

var limitAmount = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]{1,3})?$`)

// parseLimits reads GROTZ_LIMITS: owner/repo=SOFT:HARD in GB, with commas between them. * stands for the
// tenants that aren't named, and legacy for the old shared key. Its errors don't repeat what it can't read,
// which may be a secret in the wrong place.
func parseLimits(list string) (map[string]limit, error) {
	limits := map[string]limit{}
	if list == "" {
		return limits, nil
	}
	for i, item := range strings.Split(list, ",") {
		malformed := func(why string) error { return fmt.Errorf("%s: entry %d %s", limitsEnv, i+1, why) }
		name, amounts, _ := strings.Cut(item, "=")
		if name != everyTenant && name != legacyTenant && !validTenant(name) {
			return nil, malformed("is not owner/repo=SOFT:HARD, *=SOFT:HARD or legacy=SOFT:HARD")
		}
		if _, twice := limits[name]; twice {
			return nil, malformed("names a tenant a second time")
		}
		soft, hard, _ := strings.Cut(amounts, ":")
		var l limit
		var softOK, hardOK bool
		l.soft, softOK = parseGigabytes(soft)
		l.hard, hardOK = parseGigabytes(hard)
		if !softOK || !hardOK {
			return nil, malformed("needs two numbers of GB above 0 after the =, SOFT:HARD")
		}
		if l.soft > l.hard {
			return nil, malformed("has a soft limit above its hard limit")
		}
		limits[name] = l
	}
	return limits, nil
}

func parseGigabytes(s string) (int64, bool) {
	if !limitAmount.MatchString(s) {
		return 0, false
	}
	gb, err := strconv.ParseFloat(s, 64)
	if err != nil || gb <= 0 || gb > maxLimit {
		return 0, false
	}
	return int64(math.Round(gb * gigabyte)), true
}

// hourUse is what a tenant did in one hour, counted from 1970.
type hourUse struct {
	Hour     int64 `json:"hour"`
	Uploaded int64 `json:"uploaded"` // bytes
	Outputs  int64 `json:"outputs"`  // bytes that remote actions made
	Updates  int64 `json:"updates"`  // UpdateActionResult calls
	Executes int64 `json:"executes"`
}

func (h *hourUse) add(o hourUse) {
	h.Uploaded += o.Uploaded
	h.Outputs += o.Outputs
	h.Updates += o.Updates
	h.Executes += o.Executes
}

func (h hourUse) bytes() int64 { return h.Uploaded + h.Outputs }

// The sides of the limits that a tenant can be on, as the history has them.
const (
	underLimits = ""
	overSoft    = "soft"
	overHard    = "hard"
)

// tenantUse is one tenant's window.
type tenantUse struct {
	hours   [windowHours]hourUse // by the hour modulo windowHours
	over    string               // the last side that crossed saw
	refused int64                // calls, since the start
}

func (t *tenantUse) window(hour int64) hourUse {
	sum := hourUse{Hour: hour}
	for _, h := range t.hours {
		if h.Hour > hour-windowHours && h.Hour <= hour {
			sum.add(h)
		}
	}
	return sum
}

func (t *tenantUse) add(hour int64, more hourUse) {
	h := &t.hours[hour%windowHours]
	if h.Hour != hour {
		*h = hourUse{Hour: hour}
	}
	h.add(more)
}

// usage counts for all tenants. mu is held only to count, never while a byte or the file is waited for.
type usage struct {
	limits map[string]limit
	file   string
	now    func() time.Time // tests change it

	mu      sync.Mutex
	tenants map[string]*tenantUse
	changed bool // since the last save

	saving  sync.Mutex
	failing bool // the last save failed; under saving
}

// newUsage reads GROTZ_LIMITS and what was counted before the last stop. It is nil without limits.
func newUsage(list, file string) (*usage, error) {
	limits, err := parseLimits(list)
	if err != nil || len(limits) == 0 {
		return nil, err
	}
	u := &usage{limits: limits, file: file, now: time.Now, tenants: map[string]*tenantUse{}}
	u.load()
	return u, nil
}

func (u *usage) hour() int64 { return u.now().Unix() / 3600 }

func (u *usage) limitOf(tenant string) (limit, bool) {
	l, ok := u.limits[tenant]
	if !ok && tenant != legacyTenant {
		l, ok = u.limits[everyTenant]
	}
	return l, ok
}

func (u *usage) side(tenant string, written int64) string {
	l, limited := u.limitOf(tenant)
	switch {
	case limited && written > l.hard:
		return overHard
	case limited && written > l.soft:
		return overSoft
	}
	return underLimits
}

// tenant needs u.mu.
func (u *usage) tenant(name string) *tenantUse {
	t := u.tenants[name]
	if t == nil {
		t = &tenantUse{}
		u.tenants[name] = t
	}
	return t
}

// count books more to a tenant and returns the side of its limits it is on now. The log gets a line when it
// crosses one.
func (u *usage) count(name string, more hourUse) string {
	hour := u.hour()
	u.mu.Lock()
	t := u.tenant(name)
	if more != (hourUse{}) {
		t.add(hour, more)
		u.changed = true
	}
	written := t.window(hour).bytes()
	before, side := t.over, u.side(name, written)
	t.over = side
	u.mu.Unlock()

	l, _ := u.limitOf(name)
	switch {
	case side == overHard && before != overHard:
		log.Printf("limits: %s wrote %s in 24 hours, over its hard limit of %s: it can only read for now",
			name, amount(written), amount(l.hard))
	case side == overSoft && before == underLimits:
		log.Printf("limits: %s wrote %s in 24 hours, over its soft limit of %s; from %s on it can only read",
			name, amount(written), amount(l.soft), amount(l.hard))
	}
	return side
}

// sideOf is the history's mark on a tenant's calls.
func (u *usage) sideOf(name string) string {
	if u == nil {
		return underLimits
	}
	hour := u.hour()
	u.mu.Lock()
	defer u.mu.Unlock()
	t := u.tenants[name]
	if t == nil {
		return underLimits
	}
	return u.side(name, t.window(hour).bytes())
}

// refusal counts a refused call and returns what its caller is told.
func (u *usage) refusal(name string) string {
	hour := u.hour()
	l, _ := u.limitOf(name)
	u.mu.Lock()
	t := u.tenant(name)
	t.refused++
	written := t.window(hour).bytes()
	hours := t.hours
	u.mu.Unlock()

	// When enough hours have left the window.
	slices.SortFunc(hours[:], func(a, b hourUse) int { return int(a.Hour - b.Hour) })
	left, until := written, hour+1
	for _, h := range hours {
		if h.Hour <= hour-windowHours || h.Hour > hour {
			continue
		}
		if left <= l.hard {
			break
		}
		left -= h.bytes()
		until = h.Hour + windowHours
	}
	// A gRPC message is ASCII without '%'. So is this.
	return fmt.Sprintf("grotz: %s is over its storage limit: it wrote %s in the last 24 hours, and its limit is %s. "+
		"Until about %s it can only read: cached results still work, but nothing new is stored or run",
		name, amount(written), amount(l.hard), time.Unix(until*3600, 0).UTC().Format("15:04 UTC on 2 January"))
}

// amount is a number of bytes as GROTZ_LIMITS counts them, or in MB below one GB.
func amount(bytes int64) string {
	value, unit := float64(bytes)/gigabyte, "GB"
	if bytes < gigabyte {
		value, unit = float64(bytes)/1e6, "MB"
	}
	return strings.TrimSuffix(strconv.FormatFloat(value, 'f', 1, 64), ".0") + " " + unit
}

// wrap returns next with the limits in front of it. It needs the tenant in the context, so it belongs after the
// key check.
func (u *usage) wrap(next http.Handler) http.Handler {
	if u == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { u.serve(next, w, r) })
}

func (u *usage) serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	tenant := tenantOf(r.Context())
	switch r.URL.Path {
	case writePath, batchUpdatePath, updateResultPath, executePath:
		if u.count(tenant, hourUse{}) == overHard {
			// Don't wait for a body that never ends.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			refuse(w, r, "7", u.refusal(tenant), http.StatusForbidden)
			return
		}
	case waitExecutionPath: // never refused, but Bazel can get an action's answer here
	default:
		next.ServeHTTP(w, r)
		return
	}
	switch r.URL.Path {
	case updateResultPath:
		u.count(tenant, hourUse{Updates: 1})
		next.ServeHTTP(w, r)
	case executePath, waitExecutionPath:
		if r.URL.Path == executePath {
			u.count(tenant, hourUse{Executes: 1})
		}
		counted := false
		next.ServeHTTP(&outputWriter{ResponseWriter: w, sniff: &queueSniffer{onResponse: func(response []byte) {
			if bytes := outputBytes(response); bytes > 0 && !counted {
				counted = true
				u.count(tenant, hourUse{Outputs: bytes})
			}
		}}}, r)
	default:
		u.upload(next, tenant, w, r)
	}
}

// upload forwards an upload and counts its bytes as they pass, whatever becomes of it. It is cut off where it
// goes over the hard limit, or one call could write without end.
func (u *usage) upload(next http.Handler, tenant string, w http.ResponseWriter, r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody {
		next.ServeHTTP(w, r)
		return
	}
	body := &limitedBody{ReadCloser: r.Body, usage: u, tenant: tenant}
	r.Body = body
	answer := &answerWriter{ResponseWriter: w}
	next.ServeHTTP(answer, r)
	// ReverseProxy takes the end of the body for a fault of Buildfarm's. If that has answered already, for
	// example because it has the file, its answer stands.
	if body.cut.Load() && !answer.started {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		refuse(w, r, "7", u.refusal(tenant), http.StatusForbidden)
	}
}

// limitedBody counts an upload. The transport reads it on its own goroutine.
type limitedBody struct {
	io.ReadCloser
	usage  *usage
	tenant string
	cut    atomic.Bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.cut.Load() {
		return 0, errOverLimit
	}
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.usage.count(b.tenant, hourUse{Uploaded: int64(n)}) == overHard {
		b.cut.Store(true)
		return 0, errOverLimit
	}
	return n, err
}

// answerWriter knows whether the answer has begun. Unwrap is for http.ResponseController.
type answerWriter struct {
	http.ResponseWriter
	started bool
}

func (w *answerWriter) WriteHeader(status int) {
	w.started = w.started || status >= 200
	w.ResponseWriter.WriteHeader(status)
}

func (w *answerWriter) Write(p []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(p)
}

func (w *answerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// outputWriter shows the sniffer an answer before the caller gets it, so that the caller's next call finds it
// counted.
type outputWriter struct {
	http.ResponseWriter
	sniff *queueSniffer
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.sniff.Write(p)
	return w.ResponseWriter.Write(p)
}

// setHeld passes on how long the call was held back (admit.go), for the history.
func (w *outputWriter) setHeld(held time.Duration) {
	if recorder, ok := w.ResponseWriter.(interface{ setHeld(time.Duration) }); ok {
		recorder.setHeld(held)
	}
}

func (w *outputWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// outputBytes is the size of what an action stored, from ExecuteResponse.result (1): output_files (2) and
// output_directories (3), each with a digest (2, 3), stdout_digest (6) and stderr_digest (8). Of a directory
// it is the size of the list of its files, because the answer has no more. A result from the cache
// (cached_result, 2) stored nothing.
func outputBytes(executeResponse []byte) int64 {
	if cached, _ := varintField(executeResponse, 2); cached != 0 {
		return 0
	}
	var total int64
	digest := func(d []byte) {
		if size, _ := varintField(d, 2); size <= maxAmount {
			total = min(total+int64(size), maxAmount)
		}
	}
	_ = eachField(lengthField(executeResponse, 1), func(field uint64, value []byte) error {
		switch field {
		case 2:
			digest(lengthField(value, 2))
		case 3:
			digest(lengthField(value, 3))
		case 6, 8:
			digest(value)
		}
		return nil
	})
	return total
}

// savedUsage is the file.
type savedUsage struct {
	Tenants map[string]savedTenant `json:"tenants"`
}

type savedTenant struct {
	Over  string    `json:"over,omitempty"` // so that a start doesn't log a crossing again
	Hours []hourUse `json:"hours"`
}

// load reads the file. With none, or one that makes no sense, everybody starts at 0.
func (u *usage) load() {
	data, err := os.ReadFile(u.file)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err == nil {
		err = u.parse(data)
	}
	if err != nil {
		log.Printf("limits: what was counted before is lost, so all tenants start at 0: %v", err)
	}
}

func (u *usage) parse(data []byte) error {
	var saved savedUsage
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if saved.Tenants == nil {
		return errors.New("the file has no tenants")
	}
	hour := u.hour()
	tenants := map[string]*tenantUse{}
	for name, s := range saved.Tenants {
		t := &tenantUse{over: s.Over}
		for _, h := range s.Hours {
			for _, n := range []int64{h.Hour, h.Uploaded, h.Outputs, h.Updates, h.Executes} {
				if n < 0 || n > maxAmount {
					return errors.New("the file has an impossible number")
				}
			}
			if h.Hour > hour-windowHours && h.Hour <= hour {
				t.hours[h.Hour%windowHours] = h
			}
		}
		tenants[name] = t
	}
	u.tenants = tenants
	return nil
}

// run saves each minute, for ever.
func (u *usage) run() {
	if u == nil {
		return
	}
	for range time.Tick(saveEvery) {
		u.save()
	}
}

// save writes the file if anything changed. The new one takes the old one's place only when it is whole.
func (u *usage) save() {
	if u == nil {
		return
	}
	u.saving.Lock()
	defer u.saving.Unlock()
	hour := u.hour()
	saved := savedUsage{Tenants: map[string]savedTenant{}}
	u.mu.Lock()
	changed := u.changed
	u.changed = false
	for name, t := range u.tenants {
		s := savedTenant{Over: t.over}
		for _, h := range t.hours {
			if h.Hour > hour-windowHours && h != (hourUse{Hour: h.Hour}) {
				s.Hours = append(s.Hours, h)
			}
		}
		if len(s.Hours) > 0 {
			saved.Tenants[name] = s
		}
	}
	u.mu.Unlock()
	if !changed {
		return
	}
	err := writeWhole(u.file, saved)
	if err != nil {
		u.mu.Lock()
		u.changed = true // try again
		u.mu.Unlock()
		if !u.failing {
			log.Printf("limits: can't save what was counted: %v", err)
		}
	}
	u.failing = err != nil
}

func writeWhole(name string, content any) error {
	data, err := json.Marshal(content)
	if err != nil {
		return err
	}
	part := name + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(part, name)
}

// writeMetrics adds the tenants to /metrics/proxy. The gauges are sums over the window.
func (u *usage) writeMetrics(w io.Writer) {
	if u == nil {
		return
	}
	type row struct {
		name    string
		use     hourUse
		refused int64
	}
	hour := u.hour()
	u.mu.Lock()
	rows := make([]row, 0, len(u.tenants))
	for name, t := range u.tenants {
		rows = append(rows, row{name, t.window(hour), t.refused})
	}
	u.mu.Unlock()
	slices.SortFunc(rows, func(a, b row) int { return strings.Compare(a.name, b.name) })

	for _, m := range []struct {
		name, kind string
		value      func(r row) (int64, bool)
	}{
		{"grotz_tenant_uploaded_bytes", "gauge", func(r row) (int64, bool) { return r.use.Uploaded, true }},
		{"grotz_tenant_output_bytes", "gauge", func(r row) (int64, bool) { return r.use.Outputs, true }},
		{"grotz_tenant_result_updates", "gauge", func(r row) (int64, bool) { return r.use.Updates, true }},
		{"grotz_tenant_executions", "gauge", func(r row) (int64, bool) { return r.use.Executes, true }},
		{"grotz_tenant_soft_limit_bytes", "gauge", func(r row) (int64, bool) { l, ok := u.limitOf(r.name); return l.soft, ok }},
		{"grotz_tenant_hard_limit_bytes", "gauge", func(r row) (int64, bool) { l, ok := u.limitOf(r.name); return l.hard, ok }},
		{"grotz_tenant_refused_calls_total", "counter", func(r row) (int64, bool) { return r.refused, true }},
	} {
		fmt.Fprintf(w, "# TYPE %s %s\n", m.name, m.kind)
		for _, r := range rows {
			if value, ok := m.value(r); ok {
				fmt.Fprintf(w, "%s{tenant=\"%s\"} %d\n", m.name, r.name, value)
			}
		}
	}
}
