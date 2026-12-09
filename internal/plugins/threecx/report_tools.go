package threecx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spoked/mcpd/internal/plugins"
)

func (p *Plugin) registerReportTools(r *plugins.Registry) {
	plugins.Tool(r, plugins.ToolSpec{
		Name:  "aggregate_call_history",
		Title: "Build a call report",
		Description: "Reads every call in a window in the background: totals, plus a CSV " +
			"file. For counts or long windows, instead of search_call_history. Returns a " +
			"job at once; poll get_call_report. Also resumes or cancels one.",
	}, p.startReport)
	plugins.Tool(r, plugins.ToolSpec{
		Name:  "get_call_report",
		Title: "Read a call report",
		Description: "A call report's progress, totals and one breakdown, and where its " +
			"CSV is downloaded. Counts calls, not legs; only trust a report that is complete.",
		Idempotent: true,
	}, p.getReport)
	plugins.Tool(r, plugins.ToolSpec{
		Name:  "get_call_history_check",
		Title: "Check call history",
		Description: "Why call history is failing or empty: tests sign-in, permission, the " +
			"call log and its parsing on one hour, and names the fault. No call details.",
		Idempotent: true,
	}, p.checkCalls)
}

type reportArgs struct {
	Customer  string `json:"customer,omitempty" jsonschema:"which customer's phone system, by business name or alias; needed when this instance serves more than one"`
	System    string `json:"system,omitempty" jsonschema:"which of that customer's phone systems; the id list_customers gives, when it has more than one"`
	Since     string `json:"since,omitempty" jsonschema:"first day or time, as 2026-09-01"`
	Until     string `json:"until,omitempty" jsonschema:"last day or time, as 2026-11-30; a date includes that whole day"`
	Timezone  string `json:"timezone,omitempty" jsonschema:"zone for days and hours, as America/New_York; defaults to UTC"`
	Direction string `json:"direction,omitempty" jsonschema:"only these legs in the CSV: inbound, outbound or internal; totals always cover all"`
	Resume    string `json:"resume,omitempty" jsonschema:"job_id of an interrupted, failed, cancelled or partial report to go on with; a partial one reads its missing stretches again. Leave the window out"`
	Cancel    string `json:"cancel,omitempty" jsonschema:"job_id of a report to stop"`
}

// ReportStatus is where a report has got to.
type ReportStatus struct {
	Source
	JobID    string  `json:"job_id"`
	State    string  `json:"state"`
	Complete bool    `json:"complete"`
	Percent  float64 `json:"percent"`
	From     string  `json:"window_from"`
	To       string  `json:"window_to"`
	Timezone string  `json:"timezone"`
	At       string  `json:"read_up_to"`
	RowsRead int     `json:"rows_read"`
	Written  int     `json:"rows_in_csv"`
	Repeats  int     `json:"repeats_dropped"`
	Batches  int     `json:"batches"`
	// BatchesLeft is an estimate: batches change size as they go.
	BatchesLeft int              `json:"batches_left_about"`
	Retries     int              `json:"retries"`
	Gaps        []missingStretch `json:"missing,omitempty"`
	FileBytes   int64            `json:"file_bytes"`
	Started     string           `json:"started_at"`
	Finished    string           `json:"finished_at,omitempty"`
	Error       string           `json:"error,omitempty"`
	Note        string           `json:"note,omitempty"`
}

// missingStretch is a stretch a report could not read, as a caller sees it.
type missingStretch struct {
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	Error string    `json:"error"`
}

func (p *Plugin) statusOfReport(acct *account, job *callJob) ReportStatus {
	p.reports.mu.Lock()
	defer p.reports.mu.Unlock()
	whole, done := job.To.Sub(job.From), job.At.Sub(job.From)
	st := ReportStatus{Source: acct.source(), JobID: job.ID, State: job.State,
		Complete: job.State == jobDone, Percent: round1(100 * float64(done) / float64(whole)),
		From: job.From.UTC().Format(time.RFC3339), To: job.To.UTC().Format(time.RFC3339),
		Timezone: job.Timezone, At: job.At.UTC().Format(time.RFC3339), RowsRead: job.Read,
		Written: job.Written, Repeats: job.Repeats, Batches: job.Slices, Retries: job.Retries,
		FileBytes: job.Bytes,
		Started:   job.Started.UTC().Format(time.RFC3339), Error: job.Error}
	if left := job.To.Sub(job.At); left > 0 && job.Width > 0 {
		st.BatchesLeft = int((left + job.Width - 1) / job.Width)
	}
	if !job.Finished.IsZero() {
		st.Finished = job.Finished.UTC().Format(time.RFC3339)
	}
	for _, g := range job.Gaps[:min(len(job.Gaps), 10)] {
		st.Gaps = append(st.Gaps, missingStretch{From: g.From, To: g.To, Error: g.Error})
	}
	switch job.State {
	case jobRunning:
		st.Note = "still reading; ask again in a minute"
	case jobPartial:
		st.Note = "some stretches could not be read even on a second try, so every number here is too low; " +
			"see missing, and aggregate_call_history with resume tries them again"
	case jobInterrupted, jobFailed, jobCancelled:
		st.Note = "stopped part way, so these numbers cover only up to read_up_to; aggregate_call_history with resume goes on"
	}
	return st
}

func (p *Plugin) startReport(_ context.Context, args reportArgs) (ReportStatus, error) {
	acct, err := p.resolve(args.Customer, args.System)
	if err != nil {
		return ReportStatus{}, err
	}
	p.reports.sweep(time.Now())
	if args.Cancel != "" {
		job, err := p.reports.get(args.Cancel, acct.id)
		if err != nil {
			return ReportStatus{}, err
		}
		p.cancelReport(job)
		return p.statusOfReport(acct, job), nil
	}
	if args.Resume != "" {
		job, err := p.reports.get(args.Resume, acct.id)
		if err != nil {
			return ReportStatus{}, err
		}
		p.reports.mu.Lock()
		state := job.State
		p.reports.mu.Unlock()
		if state != jobInterrupted && state != jobFailed && state != jobCancelled && state != jobPartial {
			return ReportStatus{}, fmt.Errorf("that report is %s, so there is nothing to resume", state)
		}
		if err := p.beginReport(acct, job); err != nil {
			return ReportStatus{}, err
		}
		return p.statusOfReport(acct, job), nil
	}
	if strings.TrimSpace(args.Since) == "" || strings.TrimSpace(args.Until) == "" {
		return ReportStatus{}, fmt.Errorf("a call report needs both since and until")
	}
	dir := strings.ToLower(strings.TrimSpace(args.Direction))
	if dir == "all" {
		dir = ""
	}
	if dir != "" && dir != "inbound" && dir != "outbound" && dir != "internal" {
		return ReportStatus{}, fmt.Errorf("direction %q is not one of inbound, outbound or internal", args.Direction)
	}
	w, err := callWindowOf(callHistoryArgs{Since: args.Since, Until: args.Until, Timezone: args.Timezone}, acct.client.now())
	if err != nil {
		return ReportStatus{}, err
	}
	if w.to.Sub(w.from) > maxReportWindow {
		return ReportStatus{}, fmt.Errorf("a call report covers at most %d days", int(maxReportWindow.Hours()/24))
	}
	id, err := newJobID()
	if err != nil {
		return ReportStatus{}, err
	}
	tz := strings.TrimSpace(args.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	job := &callJob{ID: id, SystemID: acct.id, Direction: dir, Timezone: tz, From: w.from, To: w.to,
		At: w.from, Started: time.Now(), Width: firstSlice, Stats: newCallStats()}
	if err := p.beginReport(acct, job); err != nil {
		return ReportStatus{}, err
	}
	return p.statusOfReport(acct, job), nil
}

type getReportArgs struct {
	Customer string `json:"customer,omitempty" jsonschema:"which customer's phone system, by business name or alias; needed when this instance serves more than one"`
	System   string `json:"system,omitempty" jsonschema:"which of that customer's phone systems; the id list_customers gives, when it has more than one"`
	JobID    string `json:"job_id,omitempty" jsonschema:"which report; defaults to the newest"`
	GroupBy  string `json:"group_by,omitempty" jsonschema:"one of month, week, day, hour, weekday, direction, department, location, region, extension, queue, trunk"`
	Offset   int    `json:"offset,omitempty" jsonschema:"rows of the breakdown to skip, to read past a truncated answer"`
	// Calls, not legs, of one direction: outbound is what somebody here dialled,
	// never an inbound call forwarded outside.
	Direction string `json:"direction,omitempty" jsonschema:"count only inbound, outbound or internal calls, in the totals and the breakdown; outbound means dialled from here, not forwarded"`
}

// CallReport is a report's totals.
type CallReport struct {
	ReportStatus
	Totals       CallTotals   `json:"totals"`
	AvgDay       float64      `json:"avg_calls_per_day"`
	AvgWeekday   float64      `json:"avg_calls_per_weekday"`
	BusiestDay   string       `json:"busiest_day,omitempty"`
	BusiestHour  string       `json:"busiest_hour,omitempty"`
	GroupBy      string       `json:"group_by,omitempty"`
	Counting     string       `json:"counting"`
	Basis        string       `json:"basis,omitempty"`
	NextOffset   int          `json:"next_offset,omitempty"`
	Rows         []CallTotals `json:"rows,omitempty"`
	RowsTotal    int          `json:"rows_total,omitempty"`
	DownloadPath string       `json:"download_path,omitempty"`
	Unsettled    int          `json:"calls_still_open"`
	truncation
}

func (p *Plugin) getReport(_ context.Context, args getReportArgs) (CallReport, error) {
	acct, err := p.resolve(args.Customer, args.System)
	if err != nil {
		return CallReport{}, err
	}
	p.reports.sweep(time.Now())
	group := strings.ToLower(strings.TrimSpace(args.GroupBy))
	if why, ok := notInCallLog[group]; ok {
		return CallReport{}, fmt.Errorf("3CX's call log does not say which %s a call belongs to, so a "+
			"breakdown by it would be a guess. Department, location, trunk and extension can be used instead", why)
	}
	if group == "user" {
		group = "extension"
	}
	if group != "" && !slices.Contains(reportGroups, group) && !slices.Contains(derivedGroups, group) {
		return CallReport{}, fmt.Errorf("group_by %q is not one of %s", args.GroupBy,
			strings.Join(append(slices.Clone(reportGroups), derivedGroups...), ", "))
	}
	var regions map[string]string
	if group == "region" {
		if strings.TrimSpace(acct.regions) == "" {
			return CallReport{}, fmt.Errorf("3CX does not record regions, and no Regions list is set for %s. "+
				"Add one on the Plugins page, on this phone system's row, as department = region separated by "+
				"semicolons; it applies to reports already built. Until then, group by location", acct.name)
		}
		if regions, err = regionsOf(acct.regions); err != nil {
			return CallReport{}, err
		}
	}
	dir := strings.ToLower(strings.TrimSpace(args.Direction))
	prefix := ""
	switch dir {
	case "", "all":
		dir = ""
	case "inbound", "outbound", "internal":
		prefix = dir + "/"
	default:
		return CallReport{}, fmt.Errorf("direction %q is not one of inbound, outbound or internal", args.Direction)
	}
	var job *callJob
	if args.JobID != "" {
		if job, err = p.reports.get(args.JobID, acct.id); err != nil {
			return CallReport{}, err
		}
	} else if job = p.reports.newest(acct.id); job == nil {
		return CallReport{}, fmt.Errorf("no call report has been built for this phone system; start one with aggregate_call_history")
	}
	out := CallReport{ReportStatus: p.statusOfReport(acct, job), GroupBy: group, Counting: dir}
	if out.Counting == "" {
		out.Counting = "all"
	}
	loc, err := time.LoadLocation(job.Timezone)
	if err != nil {
		return CallReport{}, err
	}
	p.reports.mu.Lock()
	out.Totals = job.Stats.Total.totals("", "")
	if dir != "" {
		t := job.Stats.Groups["direction"][dir]
		if t == nil {
			t = &tally{}
		}
		out.Totals = t.totals("", "")
	}
	// Only as far as was read: days nobody has read yet are not quiet days.
	out.AvgDay, out.AvgWeekday = job.Stats.averages(prefix, job.From, job.At, loc)
	out.BusiestDay, out.BusiestHour = job.Stats.busiest(prefix, "day"), job.Stats.busiest(prefix, "hour")
	out.Unsettled = len(job.Stats.Open)
	rows := []CallTotals{}
	switch group {
	case "":
	case "location":
		rows = job.Stats.rows(prefix, "department", job.From, job.At, loc)
		out.Basis = "location is the department each extension is in now, as set on the phone system; " +
			"it is not checked against an address"
	case "region":
		rows = job.Stats.byRegion(prefix, regions)
		out.Basis = "region is this phone system's Regions list applied to each extension's department; " +
			"unmapped is calls whose department the list does not name"
	default:
		rows = job.Stats.rows(prefix, group, job.From, job.At, loc)
	}
	running := job.State == jobRunning
	p.reports.mu.Unlock()
	if !running {
		out.DownloadPath = "/api/plugins/" + p.deps.Instance + "/files/" + job.ID
	}
	out.RowsTotal = len(rows)
	skip := min(max(args.Offset, 0), len(rows))
	out.Rows, out.truncation = bound(rows[skip:], "")
	if out.Truncated {
		out.NextOffset = skip + len(out.Rows)
		out.Reason = fmt.Sprintf("%d of %d rows fitted; ask again with offset %d for the rest", len(out.Rows), out.RowsTotal, out.NextOffset)
	}
	return out, nil
}

type checkCallsArgs struct {
	Customer string `json:"customer,omitempty" jsonschema:"which customer's phone system, by business name or alias; needed when this instance serves more than one"`
	System   string `json:"system,omitempty" jsonschema:"which of that customer's phone systems; the id list_customers gives, when it has more than one"`
	At       string `json:"at,omitempty" jsonschema:"start of the hour to test, as 2026-11-25T15:00:00Z; defaults to an hour ago"`
}

// CallCheck is one step of the check.
type CallCheck struct {
	Step   string `json:"step"`
	Result string `json:"result"`
	Took   string `json:"took"`
	Rows   *int   `json:"rows,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// CallCheckResult is what the check found.
type CallCheckResult struct {
	Source
	Version string      `json:"version,omitempty"`
	From    string      `json:"window_from"`
	Steps   []CallCheck `json:"steps"`
	Verdict string      `json:"verdict"`
}

// faultOf names the kind of failure an error is.
func faultOf(err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	var ue *url.Error
	var se *statusError
	switch {
	case err == nil:
		return "ok"
	case isTooSlow(err):
		return "timed_out"
	case missing(err):
		return "not_offered"
	case errors.As(err, &syn), errors.As(err, &typ):
		return "unreadable_answer"
	case errors.As(err, &se):
		switch {
		case se.status == 401:
			return "sign_in_refused"
		case se.status == 403:
			return "no_permission"
		case se.status == 429:
			return "rate_limited"
		case se.status == 400:
			return "bad_request"
		}
		return "server_error"
	case errors.As(err, &ue):
		return "unreachable"
	}
	return "failed"
}

func (p *Plugin) checkCalls(ctx context.Context, args checkCallsArgs) (CallCheckResult, error) {
	acct, err := p.resolve(args.Customer, args.System)
	if err != nil {
		return CallCheckResult{}, err
	}
	from := acct.client.now().Add(-time.Hour).Truncate(time.Minute)
	if strings.TrimSpace(args.At) != "" {
		at, _, err := parseTime("at", args.At)
		if err != nil {
			return CallCheckResult{}, err
		}
		from = at
	}
	out := CallCheckResult{Source: acct.source(), From: from.UTC().Format(time.RFC3339)}
	step := func(name string, run func() (*int, error)) bool {
		began := time.Now()
		n, err := run()
		c := CallCheck{Step: name, Result: faultOf(err), Took: time.Since(began).Round(time.Millisecond).String(), Rows: n}
		if err != nil {
			c.Detail = plugins.Explain(err).Error()
			if name == "sign in" && c.Result == "failed" {
				c.Result = "sign_in_refused"
			}
			out.Verdict = name + ": " + c.Result
		}
		out.Steps = append(out.Steps, c)
		acct.note(err)
		return err == nil
	}
	if !step("sign in", func() (*int, error) { _, err := acct.client.bearer(ctx); return nil, err }) {
		return out, nil
	}
	if !step("permission", func() (*int, error) {
		info, err := acct.client.Probe(ctx)
		out.Version = info.Version
		return nil, err
	}) {
		return out, nil
	}
	rows := 0
	if !step("call log", func() (*int, error) {
		got, err := readCounted(ctx, acct.client, from, from.Add(time.Hour))
		rows = len(got)
		for _, r := range got {
			if _, perr := time.Parse(time.RFC3339, r.Start); err == nil && perr != nil {
				err = &json.UnmarshalTypeError{Value: "StartTime", Field: "StartTime"}
			}
		}
		return &rows, err
	}) {
		return out, nil
	}
	out.Verdict = "working"
	if rows == 0 {
		out.Verdict = "working, with no calls in that hour"
	}
	return out, nil
}
