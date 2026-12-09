package threecx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var windowOf = regexp.MustCompile(`periodFrom=([^,]+),periodTo=([^,]+),`)

// fakeCallLog answers the call log report over a set of start times the way
// the report does: only what is inside the window, ordered, skipped and topped.
type fakeCallLog struct {
	starts []time.Time
	// slow answers 504 to any window wider than this, when set.
	slow  time.Duration
	reads []*url.URL
	reply func(w http.ResponseWriter) bool
}

func (f *fakeCallLog) plugin(t *testing.T, now string) *Plugin {
	t.Helper()
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == loginPath {
			fmt.Fprintf(w, `{"Status":"AuthSuccess","Token":{"access_token":%q,"expires_in":3600}}`, testToken)
			return
		}
		f.reads = append(f.reads, r.URL)
		// The real report answers a $select with a bare 500, and an empty time
		// of day with no rows.
		if strings.Contains(r.URL.Path, "GetCallLogData") {
			if r.URL.Query().Has("$select") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if strings.Contains(r.URL.Path, "callTimeFilterFrom=''") {
				fmt.Fprint(w, `{"value":[]}`)
				return
			}
		}
		if f.reply != nil && f.reply(w) {
			return
		}
		m := windowOf.FindStringSubmatch(r.URL.Path)
		if m == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		lo, _ := time.Parse(time.RFC3339, m[1])
		hi, _ := time.Parse(time.RFC3339, m[2])
		if f.slow > 0 && hi.Sub(lo) > f.slow {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		in := []time.Time{}
		for _, at := range f.starts {
			if !at.Before(lo) && !at.After(hi) {
				in = append(in, at)
			}
		}
		// As the report does: the newest page first, then the filter and the order.
		if top, err := strconv.Atoi(r.URL.Query().Get("$top")); err == nil {
			slices.Reverse(in)
			skip, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
			in = in[min(skip, len(in)):]
			in = in[:min(top, len(in))]
		}
		if strings.Contains(r.URL.Query().Get("$filter"), "'800'") {
			in = slices.DeleteFunc(in, func(at time.Time) bool { return at.Hour()%6 != 0 })
		}
		slices.SortFunc(in, func(a, b time.Time) int {
			if strings.Contains(r.URL.Query().Get("$orderby"), "desc") {
				return b.Compare(a)
			}
			return a.Compare(b)
		})
		rows := []map[string]any{}
		for _, at := range in {
			rows = append(rows, map[string]any{"CdrId": at.String(), "MainCallHistoryId": "c1",
				"StartTime": at.Format(time.RFC3339), "Direction": "Inbound Queue", "Status": "answered",
				"Answered": true, "TalkingDuration": "PT2M13.5S", "SourceCallerId": "5550101",
				"DestinationDn": "800", "RecordingUrl": "https://rec.example/1"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": rows})
	})
	p := pluginFor(t, srv.Client(), System{Name: "Acme", Host: srv.URL, Extension: "100", Password: "right-password"})
	at, err := time.Parse(time.RFC3339, now)
	if err != nil {
		t.Fatal(err)
	}
	firstClient(p).now = func() time.Time { return at }
	firstClient(p).limiter.SetLimit(1e6)
	return p
}

func hourly(from string, n int) []time.Time {
	at, _ := time.Parse(time.RFC3339, from)
	var out []time.Time
	for i := range n {
		out = append(out, at.Add(time.Duration(i)*time.Hour))
	}
	return out
}

func searchCalls(t *testing.T, p *Plugin, args callHistoryArgs) CallHistoryResult {
	t.Helper()
	r, err := p.searchCallHistory(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The bug: the newest rows of the last whole day were fetched and then held to
// the exact window, so a window with calls in it came back as none.
func TestCallHistory_FindsCallsInANarrowWindow(t *testing.T) {
	f := &fakeCallLog{starts: hourly("2026-09-01T00:30:00Z", 24)}
	p := f.plugin(t, "2026-12-01T00:00:00Z")
	r := searchCalls(t, p, callHistoryArgs{Since: "2026-09-01T12:00:00Z", Until: "2026-09-01T13:00:00Z", Limit: 10})
	if r.Returned != 1 || r.Calls[0].At != "2026-09-01T12:30:00Z" || r.Truncated {
		t.Fatalf("got %+v", r)
	}
	c := r.Calls[0]
	if c.Direction != "inbound queue" || !c.FromOutside || c.ToOutside || c.TalkTime != "2m13s" || c.To != "800" {
		t.Errorf("row: %+v", c)
	}
	mustNotContain(t, r, "rec.example")
	// A date as the end means that day, not its first instant.
	if r := searchCalls(t, p, callHistoryArgs{Since: "2026-09-01", Until: "2026-09-01"}); r.Returned != 24 {
		t.Errorf("a whole day should have 24 calls, got %d", r.Returned)
	}
}

// Following the cursor yields every row once, whichever end it starts from,
// across slice edges and page edges alike.
func TestCallHistory_CursorCoversTheWindowOnce(t *testing.T) {
	for _, sort := range []string{"newest", "oldest"} {
		f := &fakeCallLog{starts: hourly("2026-09-01T00:00:00Z", 24*10)}
		p := f.plugin(t, "2026-12-01T00:00:00Z")
		args := callHistoryArgs{Since: "2026-09-01", Until: "2026-09-10", Limit: 7, Sort: sort}
		var seen []string
		for range 100 {
			r := searchCalls(t, p, args)
			for _, c := range r.Calls {
				seen = append(seen, c.At)
			}
			if args.Cursor = r.NextCursor; args.Cursor == "" {
				break
			}
			if !r.Truncated {
				t.Fatal("a cursor should come with truncated")
			}
		}
		if len(seen) != 240 {
			t.Fatalf("%s: want 240 rows, got %d", sort, len(seen))
		}
		if !slices.IsSortedFunc(seen, func(a, b string) int {
			if sort == "newest" {
				a, b = b, a
			}
			return strings.Compare(a, b)
		}) || len(slices.Compact(seen)) != 240 {
			t.Errorf("%s: rows repeated or out of order", sort)
		}
	}
}

// Ten rows of a quarter is one small read, and a search without dates is
// bounded rather than a read of the whole history.
func TestCallHistory_AsksForNoMoreThanItNeeds(t *testing.T) {
	f := &fakeCallLog{starts: hourly("2026-09-01T00:00:00Z", 24*91)}
	p := f.plugin(t, "2026-12-03T00:00:00Z")
	if r := searchCalls(t, p, callHistoryArgs{Since: "2026-09-01", Until: "2026-11-30", Limit: 10}); r.Returned != 10 || len(f.reads) > 5 {
		t.Errorf("want 10 rows in a few reads, got %d in %d", r.Returned, len(f.reads))
	}
	r := searchCalls(t, p, callHistoryArgs{})
	if r.From != "2026-11-26T00:00:00Z" {
		t.Errorf("no dates should mean the last week, got %s", r.From)
	}
}

// A slice the phone system cuts off is asked for again smaller.
func TestCallHistory_NarrowsWhenTooSlow(t *testing.T) {
	f := &fakeCallLog{starts: hourly("2026-09-01T00:00:00Z", 48), slow: 2 * time.Hour}
	p := f.plugin(t, "2026-12-01T00:00:00Z")
	if r := searchCalls(t, p, callHistoryArgs{Since: "2026-09-01", Until: "2026-09-02", Limit: 100}); r.Returned != 48 {
		t.Errorf("want 48, got %d (%s)", r.Returned, r.Reason)
	}
}

// Failed is not empty: an error, or a 200 that carries no list.
func TestCallHistory_AFailureIsNotNoCalls(t *testing.T) {
	for name, reply := range map[string]func(http.ResponseWriter) bool{
		"refused":   func(w http.ResponseWriter) bool { w.WriteHeader(403); return true },
		"limited":   func(w http.ResponseWriter) bool { w.WriteHeader(429); return true },
		"wrong":     func(w http.ResponseWriter) bool { fmt.Fprint(w, `{"rows":[]}`); return true },
		"bad query": func(w http.ResponseWriter) bool { w.WriteHeader(400); return true },
	} {
		f := &fakeCallLog{reply: reply}
		p := f.plugin(t, "2026-12-01T00:00:00Z")
		r, err := p.searchCallHistory(context.Background(), callHistoryArgs{Since: "2026-09-01"})
		if err == nil {
			t.Errorf("%s: should fail, got %+v", name, r)
		} else if strings.Contains(err.Error(), "periodFrom") {
			t.Errorf("%s: the error should not carry the parameters: %v", name, err)
		}
	}
	f := &fakeCallLog{}
	r := searchCalls(t, f.plugin(t, "2026-12-01T00:00:00Z"), callHistoryArgs{Since: "2026-09-01", Until: "2026-09-02"})
	if r.Returned != 0 || r.Truncated || r.ReadFrom != "ReportCallLogData" {
		t.Errorf("a quiet window is a clean zero: %+v", r)
	}
}

// Filters reach the PBX escaped, and the window survives a clock change.
func TestCallHistory_FiltersAndZones(t *testing.T) {
	f := &fakeCallLog{}
	p := f.plugin(t, "2026-12-01T00:00:00Z")
	r := searchCalls(t, p, callHistoryArgs{Extension: "10'0", Number: "555", Direction: "Outbound",
		MissedOnly: true, Since: "2026-11-01", Until: "2026-11-01", Timezone: "America/New_York"})
	if r.From != "2026-11-01T04:00:00Z" || r.To != "2026-11-02T05:00:00Z" {
		t.Errorf("the day clocks go back is 25 hours: %s to %s", r.From, r.To)
	}
	got := f.reads[0].Query()
	for _, want := range []string{"SourceDn eq '10''0'", "contains(DestinationCallerId,'555')", "contains(Direction,'Outbound')", "Answered eq false"} {
		if !strings.Contains(got.Get("$filter"), want) {
			t.Errorf("filter should carry %s: %s", want, got.Get("$filter"))
		}
	}
	if got.Has("$count") {
		t.Error("the PBX should not be asked to count its call log")
	}
	for _, bad := range []callHistoryArgs{{Direction: "sideways"}, {Sort: "up"}, {Timezone: "Mars/Base"},
		{Since: "2026-09-02", Until: "2026-09-01"}, {Since: "yesterday"}, {Cursor: "nope"}} {
		if _, err := p.searchCallHistory(context.Background(), bad); err == nil {
			t.Errorf("%+v should be refused", bad)
		}
	}
	// A cursor from one question does not work for another.
	f.starts = hourly("2026-09-01T00:00:00Z", 20)
	first := searchCalls(t, p, callHistoryArgs{Since: "2026-09-01", Until: "2026-09-01", Limit: 5})
	if _, err := p.searchCallHistory(context.Background(), callHistoryArgs{Since: "2026-09-01", Until: "2026-09-01",
		Number: "9", Cursor: first.NextCursor}); err == nil || !strings.Contains(err.Error(), "different search") {
		t.Errorf("a borrowed cursor should be refused, got %v", err)
	}
}

// A build without the report is read from the old view, past rows outside the
// window, and the answer says what its silence is worth.
func TestCallHistory_FallsBackToTheView(t *testing.T) {
	rows := []string{}
	for range pageSize {
		rows = append(rows, `{"SegmentStartTime":"2026-09-01T22:00:00Z","CallAnswered":false}`)
	}
	f := &fakeCallLog{}
	f.reply = func(w http.ResponseWriter) bool {
		u := f.reads[len(f.reads)-1]
		if !strings.HasSuffix(u.Path, "CallHistoryView") {
			return false
		}
		if u.Query().Get("$skip") == "0" {
			fmt.Fprint(w, collection(0, rows...))
		} else {
			fmt.Fprint(w, collection(0, `{"SegmentStartTime":"2026-09-01T12:30:00Z","CallAnswered":true,"SrcExternal":true}`))
		}
		return true
	}
	p := f.plugin(t, "2026-12-01T00:00:00Z")
	inner := f.reply
	f.reply = func(w http.ResponseWriter) bool {
		if inner(w) {
			return true
		}
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	r := searchCalls(t, p, callHistoryArgs{Since: "2026-09-01T12:00:00Z", Until: "2026-09-01T13:00:00Z", Limit: 2})
	if r.Returned != 1 || r.ReadFrom != "CallHistoryView" || r.Note == "" || r.Calls[0].Direction != "inbound" {
		t.Errorf("got %+v", r)
	}
}

// Only the pinned form of the report passes the guard.
func TestGuard_CallLogIsPinned(t *testing.T) {
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ok := callLogPath(at, at.Add(time.Hour))
	for path, want := range map[string]bool{
		ok: true,
		strings.Replace(ok, "GetCallLogData", "DownloadCallLog", 1):            false,
		strings.Replace(ok, "sourceFilter=''", "sourceFilter='x'", 1):          false,
		strings.Replace(ok, "hidePcalls=false)", "hidePcalls=false)/Other", 1): false,
	} {
		got := slices.ContainsFunc(allowed, func(r rule) bool { return r.path.MatchString(path) })
		if got != want {
			t.Errorf("%s: allowed %v", path, got)
		}
	}
}

// Reading whole is for the call log alone, and does not open the other doors.
func TestGuard_OnlyTheCallLogIsReadWhole(t *testing.T) {
	whole := 0
	for _, r := range allowed {
		if r.whole {
			whole++
		}
	}
	if whole != 1 {
		t.Errorf("exactly one endpoint may be read without naming fields, got %d", whole)
	}
	for q, ok := range map[string]bool{
		"$top=1": true, "$filter=Answered eq false": true,
		"$select=CdrId": false, "$expand=Recordings": false, "$filter=RecordingUrl ne null": false, "$orderby=AuthPassword": false,
	} {
		k, v, _ := strings.Cut(q, "=")
		if err := checkWhole(url.Values{k: {v}}); (err == nil) != ok {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// The report filters after it pages, so a filtered search that paged returned a
// handful of the matches and called them all. Every match, once, either way.
func TestCallHistory_FilteredSearchFindsEveryMatch(t *testing.T) {
	for _, sort := range []string{"newest", "oldest"} {
		f := &fakeCallLog{starts: hourly("2026-09-01T00:00:00Z", 24*10)}
		p := f.plugin(t, "2026-12-01T00:00:00Z")
		args := callHistoryArgs{Since: "2026-09-01", Until: "2026-09-10", ToExtension: "800", Limit: 7, Sort: sort}
		seen := map[string]int{}
		for range 50 {
			r := searchCalls(t, p, args)
			for _, c := range r.Calls {
				seen[c.At]++
			}
			if args.Cursor = r.NextCursor; args.Cursor == "" {
				break
			}
		}
		if len(seen) != 40 {
			t.Errorf("%s: want 40 distinct matches, got %d", sort, len(seen))
		}
		for at, n := range seen {
			if n != 1 {
				t.Errorf("%s: %s came back %d times", sort, at, n)
			}
		}
		for _, u := range f.reads {
			if u.Query().Has("$top") {
				t.Fatal("a read must not be paged by the phone system")
			}
		}
	}
}

// More rows than fit in one answer still come with a way on. A month asked for
// 500 at a time came back as one evening's 122 rows, marked truncated and with
// no cursor, because the size ceiling cut rows the walk had already passed.
func TestCallHistory_ACutForSizeKeepsACursor(t *testing.T) {
	f := &fakeCallLog{starts: hourly("2026-09-01T00:00:00Z", 24*20)}
	p := f.plugin(t, "2026-12-01T00:00:00Z")
	args := callHistoryArgs{Since: "2026-09-01", Until: "2026-09-20", Limit: 480}
	var seen []string
	cut := false
	for range 20 {
		r := searchCalls(t, p, args)
		if r.Returned < 480 && r.NextCursor != "" && strings.Contains(r.Reason, "fitted") {
			cut = true
		}
		if r.Truncated && r.NextCursor == "" {
			t.Fatalf("truncated with no cursor: %s", r.Reason)
		}
		for _, c := range r.Calls {
			seen = append(seen, c.At)
		}
		if args.Cursor = r.NextCursor; args.Cursor == "" {
			break
		}
	}
	if !cut {
		t.Fatal("the test needs an answer the size ceiling cuts")
	}
	if len(seen) != 480 || len(slices.Compact(slices.Clone(seen))) != 480 {
		t.Errorf("want 480 rows once each, got %d", len(seen))
	}
}

// The newest slice ends at the present, so legs keep arriving in it between
// pages. A cursor that counted rows moved with them: the second page repeated
// the first page's rows. It names the last row handed back instead.
func TestCallHistory_ACursorIgnoresLegsArrivingBetweenPages(t *testing.T) {
	at, _ := time.Parse(time.RFC3339, "2026-11-30T23:30:00Z")
	var starts []time.Time
	for i := range 29 {
		starts = append(starts, at.Add(time.Duration(i)*time.Minute))
	}
	f := &fakeCallLog{starts: starts}
	p := f.plugin(t, "2026-12-01T00:00:00Z")
	first := searchCalls(t, p, callHistoryArgs{Limit: 5})
	if first.NextCursor == "" || first.Returned != 5 {
		t.Fatalf("want five rows and a cursor, got %d", first.Returned)
	}
	for _, s := range []string{"23:59:20", "23:59:30", "23:59:40"} {
		late, _ := time.Parse(time.RFC3339, "2026-11-30T"+s+"Z")
		f.starts = append(f.starts, late)
	}
	second := searchCalls(t, p, callHistoryArgs{Limit: 5, Cursor: first.NextCursor})
	seen := map[string]bool{}
	for _, c := range first.Calls {
		seen[c.At] = true
	}
	for _, c := range second.Calls {
		if seen[c.At] {
			t.Errorf("the second page repeated %s", c.At)
		}
	}
	if len(second.Calls) == 0 || second.Calls[0].At != "2026-11-30T23:53:00Z" {
		t.Errorf("the second page should begin with the sixth newest row, got %+v", second.Calls)
	}
}

// A call into a ring group of three that one of them answered has two
// unanswered legs, and missed_only listed it as missed -- twice. A missed call
// is one no person picked up; a queue answering does not count as one.
func TestCallHistory_MissedOnlyMeansNobodyAnswered(t *testing.T) {
	var checks []string
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == loginPath {
			fmt.Fprintf(w, `{"Status":"AuthSuccess","Token":{"access_token":%q,"expires_in":3600}}`, testToken)
			return
		}
		// Every leg starts at 23:40; a window that does not hold it has none.
		m := windowOf.FindStringSubmatch(r.URL.Path)
		lo, _ := time.Parse(time.RFC3339, m[1])
		hi, _ := time.Parse(time.RFC3339, m[2])
		inside := !lo.After(time.Date(2026, 11, 30, 23, 40, 0, 0, time.UTC)) && hi.After(time.Date(2026, 11, 30, 23, 40, 0, 0, time.UTC))
		legs := func(rows ...string) {
			if !inside {
				rows = nil
			}
			fmt.Fprintf(w, `{"value":[%s]}`, strings.Join(rows, ","))
		}
		leg := func(call, dn, kind string, answered bool) string {
			return fmt.Sprintf(`{"CdrId":"%s-%s","MainCallHistoryId":%q,"StartTime":"2026-11-30T23:40:00Z","Direction":"Inbound","CallType":%q,"Answered":%v,"DestinationDn":%q}`,
				call, dn, call, kind, answered, dn)
		}
		filter := r.URL.Query().Get("$filter")
		if strings.Contains(filter, "MainCallHistoryId") {
			checks = append(checks, filter)
			legs(leg("c1", "101", "Extension", true), leg("c3", "800", "Queue", true))
			return
		}
		if filter != "Answered eq false" {
			t.Errorf("missed_only should ask for unanswered legs, got %q", filter)
		}
		legs(leg("c1", "100", "Extension", false), leg("c1", "102", "Extension", false),
			leg("c2", "101", "Extension", false), leg("c3", "102", "Extension", false))
	})
	p := pluginFor(t, srv.Client(), System{Name: "Acme", Host: srv.URL, Extension: "100", Password: "right-password"})
	at, _ := time.Parse(time.RFC3339, "2026-12-01T00:00:00Z")
	firstClient(p).now = func() time.Time { return at }
	firstClient(p).limiter.SetLimit(1e6)

	r := searchCalls(t, p, callHistoryArgs{MissedOnly: true, Since: "2026-11-30T23:00:00Z", Until: "2026-12-01T00:00:00Z"})
	var calls []string
	for _, c := range r.Calls {
		calls = append(calls, c.CallID)
	}
	if !slices.Equal(calls, []string{"c2", "c3"}) {
		t.Errorf("only the calls nobody answered should be missed, got %v", calls)
	}
	if len(checks) != 1 || !strings.Contains(checks[0], "'c1'") || !strings.Contains(checks[0], "'c3'") {
		t.Errorf("one check should ask about every candidate call, got %q", checks)
	}
}
