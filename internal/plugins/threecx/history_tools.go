package threecx

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spoked/mcpd/internal/plugins"
)

// The tool for "what actually happened to that call".
//
// Most phone tickets are a disagreement about reality: the customer says they
// rang and nobody picked up, the client says no call ever arrived, somebody
// says the number goes to the wrong person. A call record settles it --
// whether the call reached the system at all, which extension it was offered
// to, whether it was answered, and for how long.

func (p *Plugin) registerHistoryTools(r *plugins.Registry) {
	plugins.Tool(r, plugins.ToolSpec{
		Name:  "search_call_history",
		Title: "Search call records",
		Description: "Call records, newest first, one row per leg: who rang, who " +
			"answered, how long. Covers the last 7 days unless given a window. " +
			"One call can be several rows sharing a call_id. About 100 rows fit in an " +
			"answer; pass next_cursor for more. For counts, use aggregate_call_history.",
		Idempotent: true,
	}, p.searchCallHistory)
}

type callHistoryArgs struct {
	Customer      string `json:"customer,omitempty" jsonschema:"which customer's phone system, by business name or alias; needed when this instance serves more than one"`
	System        string `json:"system,omitempty" jsonschema:"which of that customer's phone systems; the id list_customers gives, when it has more than one"`
	Extension     string `json:"extension,omitempty" jsonschema:"only calls involving this extension, either end"`
	FromExtension string `json:"from_extension,omitempty" jsonschema:"only calls this extension made"`
	ToExtension   string `json:"to_extension,omitempty" jsonschema:"only calls sent to this extension, queue or ring group number"`
	Number        string `json:"number,omitempty" jsonschema:"only calls involving a phone number containing these digits, either end"`
	Direction     string `json:"direction,omitempty" jsonschema:"inbound, outbound or internal"`
	Since         string `json:"since,omitempty" jsonschema:"only calls at or after this time, as 2026-09-01T14:00:00Z or 2026-09-01"`
	Until         string `json:"until,omitempty" jsonschema:"only calls at or before this time; a date alone includes that whole day"`
	Timezone      string `json:"timezone,omitempty" jsonschema:"zone for times without an offset, as America/New_York; defaults to UTC"`
	MissedOnly    bool   `json:"missed_only,omitempty" jsonschema:"only calls that rang and that no person answered; a call one member of a queue or ring group answered is not missed, however many others it rang"`
	Sort          string `json:"sort,omitempty" jsonschema:"newest (default) or oldest first"`
	Limit         int    `json:"limit,omitempty" jsonschema:"most records to return; defaults to 50, and about 100 fit in one answer"`
	Cursor        string `json:"cursor,omitempty" jsonschema:"next_cursor from the last answer, with the same other arguments, for the rows after it"`
}

// CallRow is one leg of one call.
type CallRow struct {
	At       string `json:"at"`
	Ended    string `json:"ended,omitempty"`
	CallID   string `json:"call_id,omitempty"`
	TalkTime string `json:"talk_time"`
	RingTime string `json:"ring_time,omitempty"`
	Answered bool   `json:"answered"`
	// From and To are "who rang" and "who it reached", rather than src and
	// dst, because the direction is what a person is actually reading for.
	From        string `json:"from"`
	FromName    string `json:"from_name,omitempty"`
	FromOutside bool   `json:"from_outside"`
	To          string `json:"to"`
	ToName      string `json:"to_name,omitempty"`
	ToOutside   bool   `json:"to_outside"`
	Direction   string `json:"direction"`
	Status      string `json:"status,omitempty"`
}

// CallHistoryResult is a page of call records.
type CallHistoryResult struct {
	// Source names the business and the phone system this answer is about, so an
	// answer can never be read as another customer's, or as another of the same
	// customer's.
	Source
	Calls    []CallRow `json:"calls"`
	Returned int       `json:"returned"`
	// Legs, not calls, and named so: a call into a ring group of three that
	// one person answered is one answered leg and two unanswered ones, and a
	// count called "missed" read as two missed calls.
	Answered   int `json:"answered_legs"`
	Unanswered int `json:"unanswered_legs"`
	// The window actually asked about, so nothing found is nothing found *there*.
	From string `json:"window_from"`
	To   string `json:"window_to"`
	// ReadFrom is which of 3CX's two call records answered.
	ReadFrom   string `json:"read_from"`
	NextCursor string `json:"next_cursor,omitempty"`
	Note       string `json:"note,omitempty"`
	truncation
}

const (
	defaultCalls = 50
	// defaultCallWindow is what a search with no dates covers. An unbounded one
	// has the phone system read its whole history, which a busy one cuts off.
	defaultCallWindow = 7 * 24 * time.Hour
	// Slices: where a walk starts, how far one is narrowed when the phone system
	// cannot answer it in time, and how wide quiet stretches let it grow.
	// A slice is read whole, so it starts small and grows only while reads stay
	// quick.
	firstSlice = time.Hour
	minSlice   = 5 * time.Minute
	maxSlice   = 24 * time.Hour
	quickRead  = 5 * time.Second
	// callSearchBudget is when a search stops starting new slices and hands
	// back a cursor: a model's client gives up on a call long before a quarter
	// of calls has been walked.
	callSearchBudget = 45 * time.Second
	// maxViewPages bounds how far the old view is read past rows outside the
	// window, which it cannot filter to more finely than a day.
	maxViewPages = 20
)

// callLogPath is the console's call log report over one closed window.
//
// Every parameter is required and has to be in this order; leaving the function
// name or one of them off is a 404 that names nothing, which is what an earlier
// version of this integration took for the report not existing. The time-of-day
// filter is off (type 0) and given the whole day anyway, because empty strings
// there return no rows at all, as a clean 200.
func callLogPath(from, to time.Time) string {
	const layout = "2006-01-02T15:04:05.000Z"
	return fmt.Sprintf("ReportCallLogData/Pbx.GetCallLogData(periodFrom=%s,periodTo=%s,"+
		"sourceType=0,sourceFilter='',destinationType=0,destinationFilter='',callsType=0,"+
		"callTimeFilterType=0,callTimeFilterFrom='00:00:00',callTimeFilterTo='23:59:59',"+
		"hidePcalls=false)", from.UTC().Format(layout), to.UTC().Format(layout))
}

// callWindow is the half-open stretch of time a search covers.
type callWindow struct{ from, to time.Time }

// callWindowOf reads the caller's times. A date is a day in the caller's zone,
// so the day a clock changes is 23 or 25 hours long, as it was.
func callWindowOf(args callHistoryArgs, now time.Time) (callWindow, error) {
	loc := time.UTC
	if tz := strings.TrimSpace(args.Timezone); tz != "" {
		var err error
		if loc, err = time.LoadLocation(tz); err != nil || tz == "Local" {
			return callWindow{}, fmt.Errorf("timezone %q is not one this host knows; write it as America/New_York", tz)
		}
	}
	read := func(field, value string) (at time.Time, day bool, err error) {
		value = strings.TrimSpace(value)
		for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
			if at, err := time.ParseInLocation(layout, value, loc); err == nil {
				return at, layout == "2006-01-02", nil
			}
		}
		return time.Time{}, false, fmt.Errorf("%s %q is not a timestamp; write it as 2026-09-01T14:00:00Z or 2026-09-01", field, value)
	}
	w := callWindow{to: now.Truncate(time.Millisecond).Add(time.Millisecond)}
	if strings.TrimSpace(args.Until) != "" {
		at, day, err := read("until", args.Until)
		switch {
		case err != nil:
			return callWindow{}, err
		case day:
			w.to = at.AddDate(0, 0, 1)
		default:
			w.to = at.Truncate(time.Millisecond).Add(time.Millisecond)
		}
	}
	w.from = w.to.Add(-defaultCallWindow)
	if strings.TrimSpace(args.Since) != "" {
		at, _, err := read("since", args.Since)
		if err != nil {
			return callWindow{}, err
		}
		w.from = at
	}
	if !w.from.Before(w.to) {
		return callWindow{}, fmt.Errorf("since is not before until, so the window is empty")
	}
	// Nothing has happened yet after now, and a walk newest-first would spend
	// its time asking about it.
	if soon := now.Add(time.Minute).Truncate(time.Millisecond); w.to.After(soon) && w.from.Before(soon) {
		w.to = soon
	}
	return w, nil
}

// callCursor is where a search left off: the rest of the window, and how far
// into its first slice.
type callCursor struct {
	// For ties it to the phone system and the question, because an offset into
	// one filter's rows means nothing under another's.
	For  string    `json:"f"`
	From time.Time `json:"a"`
	To   time.Time `json:"b"`
	// The slice being read when the search stopped, when part way through one,
	// and the last row handed back from it. A row rather than a count: the
	// newest slice ends at the present, and a leg arriving between two pages
	// moved a count's place, so the next page repeated rows or skipped them.
	SliceFrom time.Time `json:"c"`
	SliceTo   time.Time `json:"d"`
	Key       string    `json:"k,omitempty"`
	KeyAt     time.Time `json:"t,omitzero"`
}

// part reports whether the cursor is part way through a slice.
func (c callCursor) part() bool { return c.Key != "" || !c.KeyAt.IsZero() }

func cursorFor(systemID, filter string, oldest bool, args callHistoryArgs) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q %q %v %q %q %q", systemID, filter, oldest,
		args.Since, args.Until, args.Timezone)))
	return hex.EncodeToString(sum[:8])
}

func (c callCursor) encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func readCursor(s, want string) (callCursor, error) {
	var c callCursor
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(s))
	if err == nil {
		err = json.Unmarshal(raw, &c)
	}
	if err != nil {
		return c, fmt.Errorf("cursor is not one this tool gave out; pass next_cursor exactly as it was returned")
	}
	if c.For != want {
		return c, fmt.Errorf("cursor belongs to a different search; repeat the arguments it came from, or leave it out to start again")
	}
	return c, nil
}

// callFilter is the caller's narrowing as OData, so the PBX does it.
func callFilter(args callHistoryArgs) (string, error) {
	var out []string
	either := func(format, v string) {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, strings.ReplaceAll(format, "?", odataString(v)))
		}
	}
	either("(SourceDn eq ? or DestinationDn eq ?)", args.Extension)
	either("SourceDn eq ?", args.FromExtension)
	either("DestinationDn eq ?", args.ToExtension)
	either("(contains(SourceCallerId,?) or contains(DestinationCallerId,?))", args.Number)
	switch d := strings.ToLower(strings.TrimSpace(args.Direction)); d {
	case "", "all":
	case "inbound", "outbound", "internal":
		// Contains, because a queue's inbound calls are "Inbound Queue".
		out = append(out, fmt.Sprintf("contains(Direction,'%s')", strings.ToUpper(d[:1])+d[1:]))
	default:
		return "", fmt.Errorf("direction %q is not one of inbound, outbound or internal", args.Direction)
	}
	// Legs that rang without an answer are where a missed call can be. Whether
	// somebody else on the same call answered is a second question, which
	// readCallPage asks, because the log has a row per leg and no filter can
	// see past its own row.
	if args.MissedOnly {
		out = append(out, "Answered eq false")
	}
	return strings.Join(out, " and "), nil
}

type callRecord struct {
	Cdr       string `json:"CdrId"`
	Main      string `json:"MainCallHistoryId"`
	Start     string `json:"StartTime"`
	Direction string `json:"Direction"`
	Status    string `json:"Status"`
	CallType  string `json:"CallType"`
	Answered  bool   `json:"Answered"`
	Ringing   string `json:"RingingDuration"`
	Talking   string `json:"TalkingDuration"`
	SrcDn     string `json:"SourceDn"`
	SrcName   string `json:"SourceDisplayName"`
	SrcNumber string `json:"SourceCallerId"`
	DstDn     string `json:"DestinationDn"`
	DstName   string `json:"DestinationDisplayName"`
	DstNumber string `json:"DestinationCallerId"`
}

func (c callRecord) row() CallRow {
	row := CallRow{
		At: c.Start, CallID: c.Main, TalkTime: isoDuration(c.Talking), Answered: c.Answered,
		From: firstNonBlank(c.SrcNumber, c.SrcDn), FromName: c.SrcName,
		To: firstNonBlank(c.DstNumber, c.DstDn), ToName: c.DstName,
		Direction: strings.ToLower(c.Direction), Status: c.Status,
	}
	if c.Ringing != "" {
		row.RingTime = isoDuration(c.Ringing)
	}
	row.FromOutside = strings.HasPrefix(row.Direction, "inbound")
	row.ToOutside = strings.HasPrefix(row.Direction, "outbound")
	return row
}

func (p *Plugin) searchCallHistory(ctx context.Context, args callHistoryArgs) (CallHistoryResult, error) {
	acct, err := p.resolve(args.Customer, args.System)
	if err != nil {
		return CallHistoryResult{}, err
	}
	limit := args.Limit
	if limit <= 0 {
		limit = defaultCalls
	}
	limit = p.limitOf(limit)
	filter, err := callFilter(args)
	if err != nil {
		return CallHistoryResult{}, err
	}
	var oldest bool
	switch strings.ToLower(strings.TrimSpace(args.Sort)) {
	case "", "newest":
	case "oldest":
		oldest = true
	default:
		return CallHistoryResult{}, fmt.Errorf("sort %q is not newest or oldest", args.Sort)
	}
	now := acct.client.now()
	w, err := callWindowOf(args, now)
	if err != nil {
		return CallHistoryResult{}, err
	}
	out := CallHistoryResult{Source: acct.source(), Calls: []CallRow{}, ReadFrom: "ReportCallLogData"}
	id := cursorFor(acct.id, filter, oldest, args)
	cur := callCursor{For: id, From: w.from, To: w.to}
	if args.Cursor != "" {
		if cur, err = readCursor(args.Cursor, id); err != nil {
			return CallHistoryResult{}, err
		}
	}
	out.From, out.To = cur.From.UTC().Format(time.RFC3339), cur.To.UTC().Format(time.RFC3339)

	rows, after, next, why, err := walkCalls(ctx, acct.client, filter, oldest, args.MissedOnly, cur, limit)
	if missing(err) && args.Cursor == "" {
		return p.searchCallView(ctx, acct, args, w, oldest, limit, out)
	}
	if err != nil {
		return CallHistoryResult{}, acct.call(err)
	}
	for _, r := range rows {
		out.add(r.row())
	}
	if next != nil {
		out.NextCursor = next.encode()
	}
	kept := len(out.Calls)
	out.Calls, out.truncation = bound(out.Calls, why)
	if n := len(out.Calls); n < kept {
		// The size ceiling cut rows the walk is already past, so the cursor goes
		// back to just after the last row that fitted. Dropping it instead left
		// a month's search holding one evening and no way on.
		if n == 0 {
			return CallHistoryResult{}, fmt.Errorf("not even one call record fits in an answer; this is a fault in the plugin, not the phone system")
		}
		out.NextCursor = after[n-1].encode()
		out.Reason = fmt.Sprintf("%d of the %d rows read fitted in one answer; pass next_cursor for the rest", n, kept)
		out.recount()
	}
	out.Returned = len(out.Calls)
	acct.note(nil)
	return out, nil
}

func (r *CallHistoryResult) add(row CallRow) {
	if row.Answered {
		r.Answered++
	} else {
		r.Unanswered++
	}
	r.Calls = append(r.Calls, row)
}

func (r *CallHistoryResult) recount() {
	calls := r.Calls
	r.Calls, r.Answered, r.Unanswered = nil, 0, 0
	for _, c := range calls {
		r.add(c)
	}
}

// walkCalls reads up to limit rows of the window, a slice of it at a time from
// the end the caller wants first.
//
// Slices because the phone system's own front end cuts a request off at sixty
// seconds and no setting here can change that. Ten rows of a quarter then costs
// a day's read rather than the quarter's; a slice that is still too much is
// halved, and a quiet stretch widens the next one. Slices do not overlap --
// each ends a millisecond before the next begins -- so no row is read twice.
//
// after holds, for each row, the cursor that resumes just past it, so an answer
// cut short for size can still hand back a way on.
func walkCalls(ctx context.Context, c *Client, filter string, oldest, missed bool, cur callCursor, limit int) (rows []callRecord, after []callCursor, next *callCursor, why string, err error) {
	started := c.now()
	width := firstSlice
	for cur.From.Before(cur.To) {
		lo, hi, part := cur.From, cur.To, cur.part()
		switch {
		case !cur.SliceTo.IsZero():
			lo, hi = cur.SliceFrom, cur.SliceTo
			width = hi.Sub(lo)
		case oldest && hi.Sub(lo) > width:
			hi = lo.Add(width)
		case hi.Sub(lo) > width:
			lo = hi.Add(-width)
		}
		if c.now().Sub(started) > callSearchBudget {
			return rows, after, &cur, "the search ran out of time part way through the window; pass next_cursor to go on", nil
		}
		want := limit - len(rows)
		asked := c.now()
		got, err := readCallPage(ctx, c, filter, oldest, missed, lo, hi, cur, want)
		if isTooSlow(err) && ctx.Err() == nil && !part && hi.Sub(lo) > minSlice {
			width = max(hi.Sub(lo)/4, minSlice)
			cur.SliceFrom, cur.SliceTo = time.Time{}, time.Time{}
			c.log.DebugContext(ctx, "3cx call log slice too slow; narrowing", "from", lo, "to", hi, "next", width)
			if c.now().Sub(started) > callSearchBudget && len(rows) == 0 {
				return nil, nil, nil, "", err
			}
			continue
		}
		if err != nil {
			if len(rows) > 0 && ctx.Err() == nil {
				return rows, after, &cur, "a later read failed, so these are not all of the window: " + plugins.Explain(err).Error(), nil
			}
			return nil, nil, nil, "", err
		}
		rows = append(rows, got...)
		for _, r := range got {
			at := cur
			at.SliceFrom, at.SliceTo = lo, hi
			at.Key, at.KeyAt = r.key()
			after = append(after, at)
		}
		if len(got) == want {
			cur = after[len(after)-1]
			if len(rows) >= limit {
				return rows, after, &cur, "the listing filled up; pass next_cursor for the rows after these", nil
			}
			continue
		}
		// The slice is spent.
		if oldest {
			cur.From = hi
		} else {
			cur.To = lo
		}
		cur.SliceFrom, cur.SliceTo, cur.Key, cur.KeyAt = time.Time{}, time.Time{}, "", time.Time{}
		if c.now().Sub(asked) < quickRead {
			width = min(width*2, maxSlice)
		}
	}
	return rows, after, nil, "", nil
}

func readCallPage(ctx context.Context, c *Client, filter string, oldest, missed bool, lo, hi time.Time, from callCursor, top int) ([]callRecord, error) {
	order := "StartTime desc,CdrId desc"
	if oldest {
		order = "StartTime asc,CdrId asc"
	}
	// No $select: this report answers one with a 500. callRecord is what limits
	// what is kept, and it has no recording, transcription or summary.
	//
	// And no $top or $skip. The report takes its page first, then filters and
	// sorts only what is left: a hundred rows of an hour holding 480 outbound
	// ones answered 18 and looked complete, and oldest-first began near the end.
	q := url.Values{"$orderby": {order}}
	if filter != "" {
		q.Set("$filter", filter)
	}
	// A pointer, so a 200 without the list is a failure rather than no calls.
	var body struct {
		Value *[]callRecord `json:"value"`
	}
	if err := c.get(ctx, callLogPath(lo, hi.Add(-time.Millisecond)), q, &body); err != nil {
		return nil, err
	}
	if body.Value == nil {
		return nil, fmt.Errorf("3cx: the call log answered without a list of calls, " +
			"so this is a failed read rather than an empty one")
	}
	rows := *body.Value
	if missed {
		var err error
		if rows, err = withoutAnswered(ctx, c, rows, lo, hi); err != nil {
			return nil, err
		}
	}
	if from.part() {
		rows = pastKey(rows, from.Key, from.KeyAt, oldest)
	}
	return rows[:min(top, len(rows))], nil
}

// key is where a row sits in the order the log is read in.
func (r callRecord) key() (string, time.Time) {
	at, _ := time.Parse(time.RFC3339Nano, r.Start)
	return r.Cdr, at
}

// pastKey is the rows after the one a cursor names. By the row itself when it
// is still there, which it always should be; by time when it is not, strictly
// past it, so nothing already handed back comes back again.
func pastKey(rows []callRecord, key string, at time.Time, oldest bool) []callRecord {
	if key != "" {
		for i, r := range rows {
			if r.Cdr == key {
				return rows[i+1:]
			}
		}
	}
	for i, r := range rows {
		_, t := r.key()
		if oldest && t.After(at) || !oldest && t.Before(at) {
			return rows[i:]
		}
	}
	return nil
}

// missedMargin is how far either side of a slice an answer to one of its
// calls is looked for. A call's legs lie within its own length, and a queue
// or ring group gives up long before half an hour.
const missedMargin = 30 * time.Minute

// missedBatch is how many calls one check asks about, which keeps the
// filter, and so the address, a sensible length.
const missedBatch = 40

// withoutAnswered drops the unanswered legs of calls a person answered.
//
// The log has one row per leg, so a call into a ring group of three that one
// of them picked up has two unanswered legs, and asking for unanswered legs
// alone listed it twice as a missed call. A person answering is an answered
// leg to an extension or an outside number, as the call report counts it: a
// queue or a greeting answering is not somebody picking up.
func withoutAnswered(ctx context.Context, c *Client, rows []callRecord, lo, hi time.Time) ([]callRecord, error) {
	var calls []string
	seen := map[string]bool{}
	for _, r := range rows {
		if r.Main != "" && !seen[r.Main] {
			seen[r.Main] = true
			calls = append(calls, r.Main)
		}
	}
	answered := map[string]bool{}
	for len(calls) > 0 {
		batch := calls[:min(missedBatch, len(calls))]
		calls = calls[len(batch):]
		ids := make([]string, len(batch))
		for i, id := range batch {
			ids[i] = "MainCallHistoryId eq " + odataString(id)
		}
		q := url.Values{"$filter": {"Answered eq true and (" + strings.Join(ids, " or ") + ")"}}
		var body struct {
			Value *[]callRecord `json:"value"`
		}
		if err := c.get(ctx, callLogPath(lo.Add(-missedMargin), hi.Add(missedMargin-time.Millisecond)), q, &body); err != nil {
			return nil, err
		}
		if body.Value == nil {
			return nil, fmt.Errorf("3cx: the call log answered without a list of calls, " +
				"so whether these calls were answered could not be checked")
		}
		for _, r := range *body.Value {
			if r.CallType == "Extension" || r.CallType == "External" {
				answered[r.Main] = true
			}
		}
	}
	return slices.DeleteFunc(rows, func(r callRecord) bool { return answered[r.Main] }), nil
}

// viewFields is what a record of the old view may contain. No SrcRecId or
// DstRecId: the recording identifiers lead somewhere a summary has no business
// going.
const viewFields = "SegmentId,SegmentStartTime,SegmentEndTime,CallTime,CallAnswered," +
	"SrcDn,SrcDisplayName,SrcCallerNumber,SrcExternal," +
	"DstDn,DstDisplayName,DstCallerNumber,DstExternal"

type viewRecord struct {
	Start     string `json:"SegmentStartTime"`
	End       string `json:"SegmentEndTime"`
	CallTime  string `json:"CallTime"`
	Answered  bool   `json:"CallAnswered"`
	SrcDn     string `json:"SrcDn"`
	SrcName   string `json:"SrcDisplayName"`
	SrcNumber string `json:"SrcCallerNumber"`
	SrcExt    bool   `json:"SrcExternal"`
	DstDn     string `json:"DstDn"`
	DstName   string `json:"DstDisplayName"`
	DstNumber string `json:"DstCallerNumber"`
	DstExt    bool   `json:"DstExternal"`
}

func (c viewRecord) row() CallRow {
	row := CallRow{
		At: c.Start, Ended: c.End, TalkTime: isoDuration(c.CallTime), Answered: c.Answered,
		From: firstNonBlank(c.SrcNumber, c.SrcDn), FromName: c.SrcName, FromOutside: c.SrcExt,
		To: firstNonBlank(c.DstNumber, c.DstDn), ToName: c.DstName, ToOutside: c.DstExt,
	}
	switch {
	case c.SrcExt && !c.DstExt:
		row.Direction = "inbound"
	case !c.SrcExt && c.DstExt:
		row.Direction = "outbound"
	case !c.SrcExt && !c.DstExt:
		row.Direction = "internal"
	default:
		row.Direction = "external"
	}
	return row
}

// searchCallView answers from CallHistoryView, for a build with no call log
// report. Never because the report came back empty: newer builds leave the view
// behind, so its rows there are old and its silence says nothing.
//
// The view refuses a comparison with a timestamp but accepts date(), so the PBX
// narrows to days and the exact window is applied here -- to every page, until
// enough rows are *inside* it. Applying it to one page of the newest rows of
// the last day is how a window with calls in it came back as none.
func (p *Plugin) searchCallView(ctx context.Context, acct *account, args callHistoryArgs, w callWindow, oldest bool, limit int, out CallHistoryResult) (CallHistoryResult, error) {
	out.ReadFrom = "CallHistoryView"
	out.Note = "this phone system does not offer the call log report, so this is its older call view. " +
		"Newer versions stop filling that view, so nothing found here does not mean no calls happened"
	last := w.to.Add(-time.Millisecond)
	filters := []string{
		"date(SegmentStartTime) ge " + w.from.UTC().Format("2006-01-02"),
		"date(SegmentStartTime) le " + last.UTC().Format("2006-01-02"),
	}
	add := func(format, v string) {
		if v = strings.TrimSpace(v); v != "" {
			filters = append(filters, strings.ReplaceAll(format, "?", odataString(v)))
		}
	}
	add("(SrcDn eq ? or DstDn eq ?)", args.Extension)
	add("SrcDn eq ?", args.FromExtension)
	add("DstDn eq ?", args.ToExtension)
	add("(contains(SrcCallerNumber,?) or contains(DstCallerNumber,?))", args.Number)
	switch strings.ToLower(strings.TrimSpace(args.Direction)) {
	case "inbound":
		filters = append(filters, "SrcExternal eq true and DstExternal eq false")
	case "outbound":
		filters = append(filters, "SrcExternal eq false and DstExternal eq true")
	case "internal":
		filters = append(filters, "SrcExternal eq false and DstExternal eq false")
	}
	if args.MissedOnly {
		filters = append(filters, "CallAnswered eq false")
		// The view has no id joining the legs of one call, so whether somebody
		// else answered cannot be asked of it, and the answer says so.
		out.Note += ". Here missed_only can only keep unanswered legs: this view cannot tell " +
			"whether another member of a queue or ring group answered the same call"
	}
	order := "SegmentStartTime desc"
	if oldest {
		order = "SegmentStartTime asc"
	}
	q := url.Values{"$select": {viewFields}, "$filter": {strings.Join(filters, " and ")},
		"$orderby": {order}, "$top": {fmt.Sprint(pageSize)}}
	why := "the search stopped part way through the window; ask for a narrower one"
read:
	for n := range maxViewPages {
		q.Set("$skip", fmt.Sprint(n*pageSize))
		var got page[viewRecord]
		if err := acct.client.get(ctx, "CallHistoryView", q, &got); err != nil {
			return CallHistoryResult{}, acct.call(err)
		}
		for _, r := range got.Value {
			if at, err := time.Parse(time.RFC3339, r.Start); err == nil && (at.Before(w.from) || !at.Before(w.to)) {
				continue
			}
			if len(out.Calls) == limit {
				why = reasonMaybeCount
				break read
			}
			out.add(r.row())
		}
		if len(got.Value) < pageSize {
			why = ""
			break
		}
	}
	kept := len(out.Calls)
	out.Calls, out.truncation = bound(slices.Clip(out.Calls), why)
	if len(out.Calls) < kept {
		out.recount()
	}
	out.Returned = len(out.Calls)
	acct.note(nil)
	return out, nil
}
