package threecx

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// reportPBX serves the call log and the directory a report reads.
type reportPBX struct {
	// legs by start time.
	legs []callRecord
	// fail answers a window instead, when it returns a status.
	fail   func(lo, hi time.Time) int
	reads  atomic.Int32
	logins atomic.Int32
	gate   chan struct{}
	// overlap also sends the row just before the window, as an inclusive bound would.
	overlap bool
	short   bool
}

func (f *reportPBX) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == loginPath {
		f.logins.Add(1)
		fmt.Fprintf(w, `{"Status":"AuthSuccess","Token":{"access_token":%q,"expires_in":3600}}`, testToken)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, apiPrefix) {
	case "SystemStatus":
		fmt.Fprint(w, `{"Version":"20.0.8"}`)
		return
	case "Groups":
		fmt.Fprint(w, collection(1, `{"Id":7,"Name":"Sales","Number":"GRP1"}`))
		return
	case "Users":
		fmt.Fprint(w, collection(1, `{"Number":"100","DisplayName":"Alice","PrimaryGroupId":7}`))
		return
	case "Queues":
		fmt.Fprint(w, collection(1, `{"Number":"800","Name":"Support"}`))
		return
	case "Trunks":
		fmt.Fprint(w, collection(1, `{"Number":"10000","Gateway":{"Name":"Carrier"}}`))
		return
	}
	m := windowOf.FindStringSubmatch(r.URL.Path)
	if m == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.reads.Add(1)
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-r.Context().Done():
			return
		}
	}
	lo, _ := time.Parse(time.RFC3339, m[1])
	hi, _ := time.Parse(time.RFC3339, m[2])
	if f.fail != nil {
		if st := f.fail(lo, hi); st != 0 {
			w.WriteHeader(st)
			return
		}
	}
	if f.overlap {
		lo = lo.Add(-10 * time.Minute)
	}
	rows := []callRecord{}
	for _, l := range f.legs {
		at, _ := time.Parse(time.RFC3339, l.Start)
		if !at.Before(lo) && !at.After(hi) {
			rows = append(rows, l)
		}
	}
	n := len(rows)
	if f.short && n > 0 {
		rows = rows[1:]
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"@odata.count": n, "value": rows})
}

func (f *reportPBX) plugin(t *testing.T, dir string) *Plugin {
	t.Helper()
	old, pause := reportBackoff, reportPause
	reportBackoff, reportPause = time.Millisecond, 0
	// After the shutdown below, which the cleanup order guarantees.
	t.Cleanup(func() { reportBackoff, reportPause = old, pause })
	srv := newServer(t, f.ServeHTTP)
	deps := testDeps()
	deps.Scratch = dir
	p, err := New(deps, Config{Systems: []System{
		{Name: "Acme", Host: srv.URL, Extension: "100", Password: "right-password"},
		{Name: "Globex", Host: "https://globex.example", Extension: "100", Password: "right-password"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	c := firstClient(p)
	c.http = readOnly(srv.Client(), p.accounts[0].host)
	c.limiter.SetLimit(1e6)
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return p
}

func leg(id, call, start, dir, kind, from, to string, answered bool) callRecord {
	talk := ""
	if answered {
		talk = "PT1M"
	}
	return callRecord{Cdr: id, Main: call, Start: start, Direction: dir, CallType: kind, Status: "Answered",
		Answered: answered, SrcDn: from, DstDn: to, DstNumber: to, Ringing: "PT10S", Talking: talk}
}

// dayOfLegs is one outbound call an hour.
func dayOfLegs(day string, n int) []callRecord {
	var out []callRecord
	for i, at := range hourly(day+"T00:30:00Z", n) {
		id := fmt.Sprintf("%s-%d", day, i)
		out = append(out, leg(id, "call-"+id, at.Format(time.RFC3339), "Outbound", "External", "100", "5550101", true))
	}
	return out
}

func start(t *testing.T, p *Plugin, args reportArgs) ReportStatus {
	t.Helper()
	args.Customer = "Acme"
	st, err := p.startReport(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func finish(t *testing.T, p *Plugin, id, group string) CallReport {
	t.Helper()
	for range 4000 {
		r, err := p.getReport(context.Background(), getReportArgs{Customer: "Acme", JobID: id, GroupBy: group})
		if err != nil {
			t.Fatal(err)
		}
		if r.State != jobRunning {
			p.reports.mu.Lock()
			busy := len(p.reports.cancels)
			p.reports.mu.Unlock()
			if busy == 0 {
				return r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the report did not end")
	return CallReport{}
}

func download(t *testing.T, p *Plugin, id string) [][]string {
	t.Helper()
	_, body, err := p.OpenFile(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(zr).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows[1:]
}

// Every leg once, across batches, with totals that agree with the file.
func TestReport_WholeWindowOnce(t *testing.T) {
	for _, overlap := range []bool{false, true} {
		f := &reportPBX{legs: dayOfLegs("2026-09-01", 72), overlap: overlap}
		// A row a minute before each hour, which the overlap sends twice.
		f.legs = append(f.legs, leg("edge", "edge", "2026-09-01T00:59:00Z", "Outbound", "External", "100", "5550102", false))
		p := f.plugin(t, t.TempDir())
		st := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-03"})
		r := finish(t, p, st.JobID, "day")
		if !r.Complete || r.Percent != 100 || r.Written != 73 || r.Totals.Calls != 73 || r.Totals.Outbound != 73 {
			t.Fatalf("overlap %v: %+v", overlap, r)
		}
		if overlap && r.Repeats == 0 {
			t.Error("the overlap should have produced repeats to drop")
		}
		if len(r.Rows) != 3 || r.Rows[0].Calls != 25 {
			t.Errorf("days: %+v", r.Rows)
		}
		if rows := download(t, p, st.JobID); len(rows) != 73 {
			t.Errorf("the file has %d rows", len(rows))
		}
		fi, err := os.Stat(p.reports.csv(st.JobID))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("the file should be private: %v %v", fi.Mode(), err)
		}
	}
}

// A report cut off by a shutdown resumes in a new process and ends with exactly
// what an uninterrupted one would have, even with a torn write after it.
func TestReport_ResumesAfterARestart(t *testing.T) {
	dir := t.TempDir()
	f := &reportPBX{legs: dayOfLegs("2026-09-01", 240), gate: make(chan struct{}, 100)}
	for range 3 {
		f.gate <- struct{}{}
	}
	p := f.plugin(t, dir)
	st := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-10"})
	for f.reads.Load() < 4 {
		time.Sleep(time.Millisecond)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.startReport(context.Background(), reportArgs{Customer: "Acme", Resume: st.JobID}); err == nil {
		t.Error("nothing should start while shutting down")
	}
	torn, _ := os.OpenFile(p.reports.csv(st.JobID), os.O_APPEND|os.O_WRONLY, 0)
	_, _ = torn.WriteString("half a slice")
	torn.Close()

	// A second fake over the same calls: the first may still be answering.
	f = &reportPBX{legs: f.legs}
	p2 := f.plugin(t, dir)
	logins := f.logins.Load()
	if err := p2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := finish(t, p2, st.JobID, ""); r.State != jobInterrupted || r.Complete {
		t.Fatalf("should be interrupted: %+v", r.ReportStatus)
	}
	if f.logins.Load() != logins {
		t.Error("starting must not sign in to a phone system")
	}
	start(t, p2, reportArgs{Resume: st.JobID})
	r := finish(t, p2, st.JobID, "")
	if !r.Complete || r.Written != 240 || r.Totals.Calls != 240 {
		t.Fatalf("after resuming: %+v %+v", r.ReportStatus, r.Totals)
	}
	if rows := download(t, p2, st.JobID); len(rows) != 240 {
		t.Errorf("the file has %d rows", len(rows))
	}
}

// A passing failure is tried again; a stretch that stays unreadable is named
// and the report is partial; a slow stretch is narrowed; a refusal ends it.
func TestReport_Failures(t *testing.T) {
	legs := dayOfLegs("2026-09-01", 24)
	noon := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	var n int
	for name, c := range map[string]struct {
		fail    func(lo, hi time.Time) int
		state   string
		written int
	}{
		"passing": {func(lo, hi time.Time) int { n++; return map[bool]int{true: 500, false: 0}[n%2 == 1] }, jobDone, 24},
		"limited": {func(lo, hi time.Time) int { n++; return map[bool]int{true: 429, false: 0}[n%3 == 1] }, jobDone, 24},
		"slow":    {func(lo, hi time.Time) int { return map[bool]int{true: 504, false: 0}[hi.Sub(lo) > 20*time.Minute] }, jobDone, 24},
		"stuck": {func(lo, hi time.Time) int {
			return map[bool]int{true: 500, false: 0}[!lo.After(noon) && hi.After(noon)]
		}, jobPartial, -1},
		"refused":  {func(lo, hi time.Time) int { return 403 }, jobFailed, 0},
		"sign-in":  {func(lo, hi time.Time) int { return 401 }, jobFailed, 0},
		"all dead": {func(lo, hi time.Time) int { return 500 }, jobFailed, 0},
	} {
		n = 0
		f := &reportPBX{legs: legs, fail: c.fail}
		p := f.plugin(t, t.TempDir())
		r := finish(t, p, start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID, "")
		if r.State != c.state || c.written >= 0 && r.Written != c.written {
			t.Errorf("%s: state %s written %d error %q", name, r.State, r.Written, r.Error)
		}
		if c.state == jobPartial && (len(r.Gaps) != 1 || r.Complete || r.Note == "") {
			t.Errorf("%s: the gap should be named: %+v", name, r.ReportStatus)
		}
		if name == "sign-in" && f.logins.Load() > 2 {
			t.Errorf("a refused sign-in was tried %d times", f.logins.Load())
		}
	}
}

// Fewer rows than the phone system counted is a failed read, not a short day.
func TestReport_CountMismatchIsNotComplete(t *testing.T) {
	f := &reportPBX{legs: dayOfLegs("2026-09-01", 24), short: true}
	p := f.plugin(t, t.TempDir())
	if r := finish(t, p, start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID, ""); r.Complete {
		t.Errorf("should not be complete: %+v", r.ReportStatus)
	}
}

func TestReport_CancelIsolationAndLimits(t *testing.T) {
	f := &reportPBX{legs: dayOfLegs("2026-09-01", 24), gate: make(chan struct{})}
	p := f.plugin(t, t.TempDir())
	ctx := context.Background()
	st := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"})
	if _, err := p.startReport(ctx, reportArgs{Customer: "Acme", Since: "2026-09-01", Until: "2026-09-01"}); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("one at a time per phone system, got %v", err)
	}
	// Another customer cannot see, cancel or resume it.
	if _, err := p.getReport(ctx, getReportArgs{Customer: "Globex", JobID: st.JobID}); err == nil {
		t.Error("another customer read the report")
	}
	for _, a := range []reportArgs{{Cancel: st.JobID}, {Resume: st.JobID}} {
		a.Customer = "Globex"
		if _, err := p.startReport(ctx, a); err == nil {
			t.Errorf("another customer reached the report: %+v", a)
		}
	}
	if _, err := p.getReport(ctx, getReportArgs{Customer: "Globex"}); err == nil {
		t.Error("newest should be this customer's own")
	}
	if _, _, err := p.OpenFile(ctx, st.JobID); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("a running report is not downloadable, got %v", err)
	}
	for _, id := range []string{"", "../../config.yaml", "calls_" + strings.Repeat("0", 32)} {
		if _, _, err := p.OpenFile(ctx, id); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%q: %v", id, err)
		}
	}
	start(t, p, reportArgs{Cancel: st.JobID})
	if r := finish(t, p, st.JobID, ""); r.State != jobCancelled || r.Complete {
		t.Errorf("cancelled: %+v", r.ReportStatus)
	}
	for _, a := range []reportArgs{{}, {Since: "2026-09-01"}, {Since: "2026-09-02", Until: "2026-09-01"},
		{Since: "2020-01-01", Until: "2026-09-01"}, {Since: "2026-09-01", Until: "2026-09-01", Direction: "up"}} {
		a.Customer = "Acme"
		if _, err := p.startReport(ctx, a); err == nil {
			t.Errorf("%+v should be refused", a)
		}
	}
	for _, g := range []string{"region", "outbound_rule", "shoe size"} {
		if _, err := p.getReport(ctx, getReportArgs{Customer: "Acme", JobID: st.JobID, GroupBy: g}); err == nil {
			t.Errorf("group_by %s should be refused", g)
		}
	}
}

func TestReport_OldOnesAreDeleted(t *testing.T) {
	f := &reportPBX{legs: dayOfLegs("2026-09-01", 2)}
	p := f.plugin(t, t.TempDir())
	st := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"})
	finish(t, p, st.JobID, "")
	p.reports.sweep(time.Now().Add(2 * 24 * time.Hour))
	if _, err := os.Stat(p.reports.csv(st.JobID)); err != nil {
		t.Fatal("removed too soon")
	}
	p.reports.sweep(time.Now().Add(4 * 24 * time.Hour))
	if _, err := os.Stat(p.reports.csv(st.JobID)); !os.IsNotExist(err) {
		t.Error("the file outlived its keeping time")
	}
}

// Calls, not legs.
func TestStats_CountsCalls(t *testing.T) {
	s := newCallStats()
	s.Dir = directory{Departments: map[string]string{"100": "Sales"}, Names: map[string]string{"800": "Support"},
		Trunks: map[string]string{"10000": "Carrier"}}
	const at = "2026-09-01T10:00:00Z"
	for _, l := range []callRecord{
		// One inbound call: greeting, queue, one ring, one answer.
		leg("1", "a", at, "Inbound", "Digital Receptionist", "10000", "900", true),
		leg("2", "a", at, "Inbound Queue", "Queue", "10000", "800", true),
		leg("3", "a", at, "Inbound", "Extension", "10000", "101", false),
		leg("4", "a", at, "Inbound", "Extension", "10000", "100", true),
		// Inbound, forwarded outside: still not an outbound call.
		leg("5", "b", at, "Inbound", "Extension", "10000", "100", false),
		leg("6", "b", at, "Outbound", "External", "100", "10000", true),
		// Dialled out, answered.
		leg("7", "c", at, "Outbound", "External", "100", "10000", true),
		// A greeting alone is not answered.
		leg("8", "d", at, "Inbound", "Digital Receptionist", "10000", "900", true),
		// Internal, passed on to a second extension.
		leg("9", "e", at, "Internal", "Extension", "102", "100", true),
		leg("10", "e", at, "Internal", "Extension", "100", "101", true),
	} {
		ts, _ := time.Parse(time.RFC3339, l.Start)
		s.leg(l, ts, time.UTC)
	}
	s.settle(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), time.UTC, nil)
	got := s.Total.totals("", "")
	want := CallTotals{Calls: 5, Outbound: 1, Inbound: 3, Internal: 1, Answered: 4, Unanswered: 1, AnswerRate: 80,
		OutAnswered: 1, Forwarded: 1, Transferred: 1, Legs: 10, TalkMinutes: 5, AvgTalk: 75, AvgRing: 10}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if s.Groups["department"]["Sales"].Calls != 2 || s.Groups["department"]["unmapped"].Calls != 3 {
		t.Errorf("departments: %+v", s.rows("", "department", time.Time{}, time.Time{}, time.UTC))
	}
	if s.Groups["queue"]["800"].Calls != 1 || s.Groups["trunk"]["10000"].Calls != 4 {
		t.Error("queue or trunk")
	}
}

// Days and hours are the caller's, across a clock change, and a part month
// yields no monthly change.
func TestStats_TimesAndMonths(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no zone data")
	}
	s := newCallStats()
	for i, at := range []string{"2026-11-01T03:30:00Z", "2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z", "2026-11-02T04:59:00Z"} {
		ts, _ := time.Parse(time.RFC3339, at)
		s.leg(leg(fmt.Sprint(i), fmt.Sprint(i), at, "Outbound", "External", "100", "1", true), ts, loc)
	}
	s.settle(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), loc, nil)
	if s.Groups["day"]["2026-10-31"].Calls != 1 || s.Groups["day"]["2026-11-01"].Calls != 3 || s.Groups["hour"]["01:00"].Calls != 2 {
		t.Errorf("days %v hours %v", s.rows("", "day", time.Time{}, time.Time{}, loc), s.rows("", "hour", time.Time{}, time.Time{}, loc))
	}
	full, part := time.Date(2026, 10, 1, 0, 0, 0, 0, loc), time.Date(2026, 10, 5, 0, 0, 0, 0, loc)
	to := time.Date(2026, 12, 1, 0, 0, 0, 0, loc)
	if r := s.rows("", "month", full, to, loc); r[1].Change == nil || *r[1].Change != 200 {
		t.Errorf("two whole months should compare: %+v", r)
	}
	if r := s.rows("", "month", part, to, loc); r[1].Change != nil {
		t.Error("a part month should not")
	}
	if d, w := s.averages("", time.Date(2026, 10, 31, 0, 0, 0, 0, loc), time.Date(2026, 11, 3, 0, 0, 0, 0, loc), loc); d != 1.3 || w != 0 {
		t.Errorf("averages %v %v", d, w)
	}
	for in, want := range map[string]float64{"PT1H2M3.5S": 3723.5, "P1DT1S": 86401, "": 0, "nope": 0} {
		if got := isoSeconds(in); got != want {
			t.Errorf("%s = %v", in, got)
		}
	}
}

func TestReport_CSVIsSafeToOpen(t *testing.T) {
	for in, want := range map[string]string{"=HYPERLINK(1)": "'=HYPERLINK(1)", "@x": "'@x", "-cmd": "'-cmd",
		"+15550101": "+15550101", "Alice": "Alice", "": ""} {
		if got := safeCell(in); got != want {
			t.Errorf("%q became %q", in, got)
		}
	}
}

// The check names the fault.
func TestCheckCalls(t *testing.T) {
	for status, want := range map[int]string{0: "working", 403: "call log: no_permission", 404: "call log: not_offered",
		429: "call log: rate_limited", 504: "call log: timed_out", 500: "call log: server_error", 400: "call log: bad_request"} {
		f := &reportPBX{legs: dayOfLegs("2026-09-01", 24), fail: func(lo, hi time.Time) int { return status }}
		p := f.plugin(t, t.TempDir())
		r, err := p.checkCalls(context.Background(), checkCallsArgs{Customer: "Acme", At: "2026-09-01T10:00:00Z"})
		if err != nil {
			t.Fatal(err)
		}
		if r.Verdict != want {
			t.Errorf("%d: %q, want %q", status, r.Verdict, want)
		}
		mustNotContain(t, r, "5550101", testToken)
	}
}

// A breakdown too long for one answer is read on past the cut.
func TestReport_BreakdownOffset(t *testing.T) {
	f := &reportPBX{legs: dayOfLegs("2026-09-01", 24)}
	p := f.plugin(t, t.TempDir())
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	finish(t, p, id, "")
	r, err := p.getReport(context.Background(), getReportArgs{Customer: "Acme", JobID: id, GroupBy: "hour", Offset: 20})
	if err != nil || len(r.Rows) != 4 || r.RowsTotal != 24 || r.Rows[0].Key != "20:00" {
		t.Errorf("%+v %v", r.Rows, err)
	}
}

// An outbound view counts only what was dialled from here: an inbound call the
// same extension answered, or one forwarded outside, stays out of it.
func TestReport_OneDirection(t *testing.T) {
	f := &reportPBX{legs: []callRecord{
		leg("1", "out", "2026-09-01T10:00:00Z", "Outbound", "External", "100", "5550101", true),
		leg("2", "in", "2026-09-01T11:00:00Z", "Inbound", "Extension", "5550102", "100", true),
		leg("3", "fwd", "2026-09-01T12:00:00Z", "Inbound", "Extension", "5550103", "100", false),
		leg("4", "fwd", "2026-09-01T12:00:05Z", "Outbound", "External", "100", "5550104", true),
		leg("5", "out2", "2026-09-01T13:00:00Z", "Outbound", "External", "100", "5550105", false),
	}}
	p := f.plugin(t, t.TempDir())
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	finish(t, p, id, "")
	r, err := p.getReport(context.Background(), getReportArgs{Customer: "Acme", JobID: id, GroupBy: "extension", Direction: "outbound"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Counting != "outbound" || r.Totals.Calls != 2 || r.Totals.Answered != 1 || r.Totals.Unanswered != 1 {
		t.Errorf("totals %+v", r.Totals)
	}
	if len(r.Rows) != 1 || r.Rows[0].Key != "100" || r.Rows[0].Calls != 2 {
		t.Errorf("rows %+v", r.Rows)
	}
	all, _ := p.getReport(context.Background(), getReportArgs{Customer: "Acme", JobID: id})
	if all.Counting != "all" || all.Totals.Calls != 4 || all.Totals.Forwarded != 1 {
		t.Errorf("all %+v", all.Totals)
	}
	if _, err := p.getReport(context.Background(), getReportArgs{Customer: "Acme", JobID: id, Direction: "sideways"}); err == nil {
		t.Error("an unknown direction must be refused")
	}
}

// A report by location is the department breakdown, and by region is that
// breakdown added up through the phone system's Regions list. The list is read
// when the report is, so one written after the report finished still applies.
func TestReport_LocationAndRegion(t *testing.T) {
	f := &reportPBX{legs: []callRecord{
		leg("1", "a", "2026-09-01T10:00:00Z", "Outbound", "External", "100", "5550101", true),
		leg("2", "b", "2026-09-01T11:00:00Z", "Outbound", "External", "100", "5550102", false),
		leg("3", "c", "2026-09-01T12:00:00Z", "Outbound", "External", "999", "5550103", true),
	}}
	p := f.plugin(t, t.TempDir())
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	finish(t, p, id, "")
	ctx := context.Background()
	r, err := p.getReport(ctx, getReportArgs{Customer: "Acme", JobID: id, GroupBy: "location", Direction: "outbound"})
	if err != nil || r.Basis == "" || len(r.Rows) != 2 || r.Rows[0].Key != "Sales" || r.Rows[0].Calls != 2 {
		t.Fatalf("by location: %+v %v", r.Rows, err)
	}
	if _, err := p.getReport(ctx, getReportArgs{Customer: "Acme", JobID: id, GroupBy: "region"}); err == nil ||
		!strings.Contains(err.Error(), "Regions") {
		t.Fatalf("with no Regions list, region must be refused with how to set one: %v", err)
	}
	acct, _ := p.resolve("Acme", "")
	acct.regions = " sales = East ;"
	r, err = p.getReport(ctx, getReportArgs{Customer: "Acme", JobID: id, GroupBy: "region", Direction: "outbound"})
	if err != nil || len(r.Rows) != 2 || r.Rows[0].Key != "East" || r.Rows[0].Calls != 2 || r.Rows[0].Answered != 1 ||
		r.Rows[1].Key != "unmapped" || r.Rows[1].Calls != 1 {
		t.Fatalf("by region: %+v %v", r.Rows, err)
	}
	if _, err := p.getReport(ctx, getReportArgs{Customer: "Acme", JobID: id, GroupBy: "outbound_rule"}); err == nil {
		t.Error("outbound rule is not in the call log and must be refused")
	}
}

func TestRegionsOf(t *testing.T) {
	m, err := regionsOf("Fairfield Clinic, North = East; Lake (A) = South;;")
	if err != nil || m[identifier("fairfield clinic, north")] != "East" || m[identifier("LAKE (A)")] != "South" {
		t.Errorf("%v %v", m, err)
	}
	for _, bad := range []string{"Clinic", "Clinic = ", "A = East; a = West"} {
		if _, err := regionsOf(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
	if err := (Config{Systems: []System{{Name: "Acme", Regions: "nonsense"}}}).Validate(); err == nil {
		t.Error("a malformed Regions list must be refused when saved")
	}
}

// Saving a setting builds a new plugin, starts it, and shuts the old one down.
// That shutdown used to cancel every running report, which the new plugin then
// read back as interrupted and nothing started again: adding a customer
// stopped an hours-long report. The new plugin takes the report over instead.
func TestReport_OutlivesASettingsSave(t *testing.T) {
	f := &reportPBX{legs: dayOfLegs("2026-09-01", 24), gate: make(chan struct{})}
	dir := t.TempDir()
	old := f.plugin(t, dir)
	if err := old.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	id := start(t, old, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	for f.reads.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	saved := f.plugin(t, dir)
	if err := saved.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := old.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(f.gate)
	r := finish(t, saved, id, "")
	if r.State != jobDone || r.Written != 24 {
		t.Errorf("the report should run on under the new plugin: state %s written %d error %q", r.State, r.Written, r.Error)
	}
	// And the last plugin to go still stops what is running.
	if err := saved.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	saved.reports.mu.Lock()
	closed := saved.reports.closed
	saved.reports.mu.Unlock()
	if !closed {
		t.Error("the last plugin's shutdown should close the reports")
	}
}

// A 503 that comes back at once is the phone system restarting, not a slice
// too wide. It used to narrow the slice to the minimum within a second and
// then record each stretch of the outage as missing, leaving the report
// partial and every later slice capped. It is tried again instead.
func TestReport_ABriefOutageLeavesNoGap(t *testing.T) {
	var n atomic.Int32
	f := &reportPBX{legs: dayOfLegs("2026-09-01", 24), fail: func(lo, hi time.Time) int {
		if n.Add(1) <= 6 {
			return http.StatusServiceUnavailable
		}
		return 0
	}}
	p := f.plugin(t, t.TempDir())
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	r := finish(t, p, id, "")
	if r.State != jobDone || len(r.Gaps) != 0 || r.Written != 24 {
		t.Errorf("a brief outage should cost retries, not stretches: state %s gaps %v written %d", r.State, r.Gaps, r.Written)
	}
	job, _ := p.reports.get(id, p.accounts[0].id)
	if job.Ceil != 0 {
		t.Errorf("a failure that came back at once should not cap the slice width, got %s", job.Ceil)
	}
}

// gapPBX is a day of calls, one of which has a leg either side of noon, with
// noon unreadable while broken is set.
func gapPBX(broken *atomic.Bool) *reportPBX {
	noon := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	legs := dayOfLegs("2026-09-01", 24)
	// One call with a leg on each side of the stretch that fails, 07:00 to
	// 15:00 as the slices fall, and one inside it. The phone system also sends
	// the ten minutes before a window, so the legs at 06:55 and 14:55 arrive
	// with the slices either side and again when the stretch is read.
	legs = append(legs,
		leg("held-1", "call-held", "2026-09-01T06:55:00Z", "Inbound", "Queue", "10000", "800", true),
		leg("held-2", "call-held", "2026-09-01T08:05:00Z", "Inbound", "Extension", "10000", "100", true),
		leg("held-3", "call-held", "2026-09-01T14:55:00Z", "Inbound", "Extension", "10000", "101", false))
	slices.SortFunc(legs, func(a, b callRecord) int { return strings.Compare(a.Start, b.Start) })
	return &reportPBX{legs: legs, overlap: true, fail: func(lo, hi time.Time) int {
		if broken.Load() && !lo.After(noon) && hi.After(noon) {
			return http.StatusInternalServerError
		}
		return 0
	}}
}

// A stretch that fails while the window is walked is read again at the end.
// Reports used to keep every such stretch as missing until somebody noticed
// and resumed -- and resuming a partial report was refused -- so a minute's
// restart of the phone system left a quarter's report too low for good. The
// call straddling the stretch is counted once, and no leg is written twice
// although the phone system sends the legs on a window's edge as well.
func TestReport_ReadsAFailedStretchAgain(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	f := gapPBX(&broken)
	inner := f.fail
	var failed atomic.Int32
	f.fail = func(lo, hi time.Time) int {
		st := inner(lo, hi)
		// Mended once the walk has gone well past noon.
		if st != 0 && failed.Add(1) > reportRetries {
			broken.Store(false)
		}
		return st
	}
	p := f.plugin(t, t.TempDir())
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	r := finish(t, p, id, "")
	if r.State != jobDone || len(r.Gaps) != 0 {
		t.Fatalf("the stretch should have been read again: state %s gaps %+v", r.State, r.Gaps)
	}
	if r.Written != 27 || r.Totals.Calls != 25 || r.Totals.Legs != 27 {
		t.Errorf("want 27 legs in 25 calls, got written %d calls %d legs %d", r.Written, r.Totals.Calls, r.Totals.Legs)
	}
	seen := map[string]bool{}
	for _, row := range download(t, p, id) {
		if seen[row[2]] {
			t.Errorf("leg %s written twice", row[2])
		}
		seen[row[2]] = true
	}
}

// A report left partial is resumed by reading its missing stretches, and the
// totals it already settled are corrected rather than added to.
func TestReport_ResumingAPartialReportFillsItsGaps(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	f := gapPBX(&broken)
	dir := t.TempDir()
	p := f.plugin(t, dir)
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	r := finish(t, p, id, "")
	if r.State != jobPartial || len(r.Gaps) != 1 || r.Gaps[0].From.Hour() != 7 || r.Gaps[0].To.Hour() != 15 {
		t.Fatalf("should be partial with the stretch the legs are placed around: %+v", r.ReportStatus)
	}
	broken.Store(false)
	start(t, p, reportArgs{Resume: id})
	r = finish(t, p, id, "")
	if r.State != jobDone || len(r.Gaps) != 0 || r.Written != 27 || r.Totals.Calls != 25 || r.Totals.Legs != 27 {
		t.Fatalf("after resuming: state %s gaps %d written %d %+v", r.State, len(r.Gaps), r.Written, r.Totals)
	}
	// The straddling call was counted from the legs either side; now it is one
	// call of three, in the hour it began, and its queue is counted once.
	job, _ := p.reports.get(id, p.accounts[0].id)
	if got := job.Stats.Groups["hour"]["06:00"]; got == nil || got.Calls != 2 || got.Legs != 4 {
		t.Errorf("06:00 should hold the hourly call and the straddling one: %+v", got)
	}
	if got := job.Stats.Groups["queue"]["800"]; got == nil || got.Calls != 1 {
		t.Errorf("the queue should count the call once: %+v", got)
	}
	if len(job.Stats.Edge) != 0 {
		t.Errorf("nothing should be kept once no stretch is missing: %d", len(job.Stats.Edge))
	}
}

// Taking a call back out leaves no breakdown row of zeros behind.
func TestStats_ACallTakenBackOutLeavesNoRow(t *testing.T) {
	s := newCallStats()
	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	gaps := []gap{{From: at.Add(time.Hour), To: at.Add(2 * time.Hour)}}
	s.leg(leg("1", "a", at.Format(time.RFC3339), "Outbound", "External", "100", "1", true), at, time.UTC)
	s.settle(at.Add(time.Minute), time.UTC, gaps)
	if s.Total.Calls != 1 || s.Edge["a"] == nil {
		t.Fatalf("a call beside a stretch is counted and kept: total %d edge %v", s.Total.Calls, s.Edge)
	}
	later := at.Add(90 * time.Minute)
	s.leg(leg("2", "a", later.Format(time.RFC3339), "Outbound", "External", "100", "1", false), later, time.UTC)
	if s.Total.Calls != 0 || len(s.Groups["day"]) != 0 {
		t.Errorf("reopening should take the call back out: total %d days %v", s.Total.Calls, s.Groups["day"])
	}
	s.settle(at.Add(24*time.Hour), time.UTC, nil)
	if s.Total.Calls != 1 || s.Total.Legs != 2 || s.Groups["hour"]["10:00"].Calls != 1 {
		t.Errorf("one call of two legs: %+v", s.Total)
	}
}

// A stretch recorded before stretches kept their edges is not read again:
// nothing kept the calls beside it, so a straddling call and the legs on its
// edges would be counted twice. The report stays partial instead.
func TestReport_AnOldRecordsStretchIsLeftMissing(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	f := gapPBX(&broken)
	p := f.plugin(t, t.TempDir())
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	before := finish(t, p, id, "")
	job, _ := p.reports.get(id, p.accounts[0].id)
	p.reports.mu.Lock()
	job.Gaps[0].Edges, job.Gaps[0].Before, job.Gaps[0].After = false, nil, nil
	job.Stats.Edge = nil
	p.reports.mu.Unlock()
	broken.Store(false)
	start(t, p, reportArgs{Resume: id})
	r := finish(t, p, id, "")
	if r.State != jobPartial || r.Written != before.Written || r.Totals.Calls != before.Totals.Calls {
		t.Errorf("an old stretch should stay missing: state %s written %d->%d calls %d->%d",
			r.State, before.Written, r.Written, before.Totals.Calls, r.Totals.Calls)
	}
}

// Filling that ends in a refusal still settles: the walk's last calls, and
// any call a stretch's leg reopened, are counted rather than left out of a
// report whose walk had counted them.
func TestReport_AFailedFillLeavesTheTotalsWhole(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	f := gapPBX(&broken)
	inner := f.fail
	var failed atomic.Int32
	f.fail = func(lo, hi time.Time) int {
		if inner(lo, hi) == 0 {
			return 0
		}
		if failed.Add(1) > reportRetries+1 {
			return http.StatusForbidden
		}
		return http.StatusInternalServerError
	}
	p := f.plugin(t, t.TempDir())
	id := start(t, p, reportArgs{Since: "2026-09-01", Until: "2026-09-01"}).JobID
	r := finish(t, p, id, "")
	// 07:00 to 15:00 unread: sixteen hourly calls, and the straddling call
	// from its legs at 06:55 and 14:55.
	if r.State != jobFailed || r.Totals.Calls != 17 || r.Unsettled != 0 {
		t.Errorf("want a failed report of 17 settled calls: state %s calls %d open %d", r.State, r.Totals.Calls, r.Unsettled)
	}
}

// A leg the call log returns in three windows running is kept once: each
// window is checked against every id the one before returned, skipped or not.
func TestSift_ALegInThreeWindowsIsKeptOnce(t *testing.T) {
	job := &callJob{}
	a := leg("a", "call-a", "2026-09-01T00:00:00Z", "Outbound", "External", "100", "1", true)
	var prev []string
	kept := 0
	for range 3 {
		keep, _, ids := sift(job, []callRecord{a}, prev)
		kept += len(keep)
		prev = ids
	}
	if kept != 1 {
		t.Errorf("kept %d times", kept)
	}
}
