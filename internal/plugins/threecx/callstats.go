package threecx

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Counting calls rather than rows.
//
// A call log row is one leg: a call into a queue that rings three people is
// five of them. On a large system an hour of 2,896 rows was 1,282 calls. Rows
// are grouped by MainCallHistoryId -- CallId is 1 on every row and CallHistoryId
// differs on a transfer -- and a call is counted once, when nothing has been
// added to it for callQuiet.
//
// What each word means:
//
//   - inbound: any leg is Inbound or Inbound Queue. An inbound call forwarded
//     to an outside number also has an Outbound leg and is still one inbound
//     call, counted again only under forwarded.
//   - outbound: an Outbound leg and no inbound one, so somebody here dialled.
//   - internal: neither.
//   - answered: a person picked up -- an answered leg to an extension or an
//     outside number. A greeting or a queue answering is not.
//   - transferred: more than one different extension or outside number answered.

// callQuiet is how long after a call's last leg it is taken to be over.
const callQuiet = 4 * time.Hour

// openCall is a call whose legs may still be arriving.
type openCall struct {
	First, Last time.Time
	Legs        int
	In, Out     bool
	Answered    map[string]bool `json:",omitempty"`
	Talk, Ring  float64
	RingLegs    int
	From, Trunk string
	Queues      map[string]bool `json:",omitempty"`
	AnsweredBy  string
}

// tally is one group's totals.
type tally struct {
	Calls, Outbound, Inbound, Internal     int
	Answered, Transferred, Forwarded, Legs int
	OutAnswered                            int
	Talk, Ring                             float64
	RingLegs                               int
}

// add counts a call n times: 1 to count it, -1 to take it back out.
func (t *tally) add(o *openCall, n int) {
	t.Calls += n
	t.Legs += n * o.Legs
	switch {
	case o.In:
		t.Inbound += n
	case o.Out:
		t.Outbound += n
	default:
		t.Internal += n
	}
	if len(o.Answered) > 0 {
		t.Answered += n
		if !o.In && o.Out {
			t.OutAnswered += n
		}
	}
	if len(o.Answered) > 1 {
		t.Transferred += n
	}
	if o.In && o.Out {
		t.Forwarded += n
	}
	t.Talk += float64(n) * o.Talk
	t.Ring += float64(n) * o.Ring
	t.RingLegs += n * o.RingLegs
}

// directory is what turns a number on a leg into a department or a trunk.
type directory struct {
	Departments map[string]string
	Names       map[string]string
	Trunks      map[string]string
}

// callStats is a whole report's totals, and everything needed to go on adding
// to it after a restart.
type callStats struct {
	Open   map[string]*openCall
	Groups map[string]map[string]*tally
	Total  tally
	Dir    directory
	// Edge are counted calls close enough to a stretch that could not be read
	// that some of their legs may be in it. Kept so that reading the stretch
	// later can take such a call back out and count it once, whole, rather
	// than counting its two halves as two calls.
	Edge map[string]*openCall `json:",omitempty"`
}

func newCallStats() *callStats {
	return &callStats{Open: map[string]*openCall{}, Groups: map[string]map[string]*tally{}}
}

// reportGroups are the ways totals can be broken down, and what each means.
var reportGroups = []string{"month", "week", "day", "hour", "weekday", "direction", "department", "extension", "queue", "trunk"}

// notInCallLog are breakdowns the call log carries nothing to make. Refused by
// name, because a guess from an outbound rule or a department's name would read
// as a fact.
var notInCallLog = map[string]string{"outbound_rule": "outbound rule"}

// derivedGroups are made from the department breakdown when a report is read,
// so a region list written after a report finished still applies to it.
var derivedGroups = []string{"location", "region"}

func (t *tally) merge(o *tally) {
	t.Calls += o.Calls
	t.Outbound += o.Outbound
	t.Inbound += o.Inbound
	t.Internal += o.Internal
	t.Answered += o.Answered
	t.Transferred += o.Transferred
	t.Forwarded += o.Forwarded
	t.Legs += o.Legs
	t.OutAnswered += o.OutAnswered
	t.Talk += o.Talk
	t.Ring += o.Ring
	t.RingLegs += o.RingLegs
}

// byRegion adds up the department breakdown by region. A department the list
// does not name is "unmapped", never guessed from its name.
func (s *callStats) byRegion(prefix string, regions map[string]string) []CallTotals {
	sum := map[string]*tally{}
	for dept, t := range s.Groups[prefix+"department"] {
		region := regions[identifier(dept)]
		if region == "" {
			region = "unmapped"
		}
		if sum[region] == nil {
			sum[region] = &tally{}
		}
		sum[region].merge(t)
	}
	out := make([]CallTotals, 0, len(sum))
	for k, t := range sum {
		out = append(out, t.totals(k, ""))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Calls == out[j].Calls {
			return out[i].Key < out[j].Key
		}
		return out[i].Calls > out[j].Calls
	})
	return out
}

func (s *callStats) leg(r callRecord, at time.Time, loc *time.Location) {
	id := firstNonBlank(r.Main, r.Cdr)
	if o := s.Edge[id]; o != nil {
		s.apply(o, loc, -1)
		delete(s.Edge, id)
		s.Open[id] = o
	}
	o := s.Open[id]
	if o == nil {
		o = &openCall{First: at, Last: at}
		s.Open[id] = o
	}
	if at.Before(o.First) {
		o.First = at
	}
	if at.After(o.Last) {
		o.Last = at
	}
	o.Legs++
	in := strings.HasPrefix(r.Direction, "Inbound")
	out := strings.HasPrefix(r.Direction, "Outbound")
	o.In = o.In || in
	o.Out = o.Out || out
	if ring := isoSeconds(r.Ringing); ring > 0 {
		o.Ring += ring
		o.RingLegs++
	}
	switch r.CallType {
	case "Extension", "External":
		if r.Answered {
			if o.Answered == nil {
				o.Answered = map[string]bool{}
			}
			o.Answered[r.DstDn+"|"+external(r)] = true
			o.Talk += isoSeconds(r.Talking)
		}
	case "Queue":
		if o.Queues == nil {
			o.Queues = map[string]bool{}
		}
		o.Queues[r.DstDn] = true
	}
	if !in && o.From == "" {
		o.From = r.SrcDn
	}
	for _, dn := range []string{r.SrcDn, r.DstDn} {
		if _, ok := s.Dir.Trunks[dn]; ok && o.Trunk == "" {
			o.Trunk = dn
		}
	}
	// A call a person answered is the answering extension's as well; kept so an
	// inbound call has somebody to belong to.
	if in && r.Answered && r.CallType == "Extension" {
		o.AnsweredBy = r.DstDn
	}
}

// tally adds a slice's legs and counts the calls that have gone quiet.
// Called with the report's lock held.
func (s *callStats) tally(rows []callRecord, quiet time.Time, loc *time.Location, gaps []gap) {
	for _, r := range rows {
		if at, err := time.Parse(time.RFC3339, r.Start); err == nil {
			s.leg(r, at, loc)
		}
	}
	s.settle(quiet, loc, gaps)
}

// external tells two outside numbers on one trunk apart.
func external(r callRecord) string {
	if r.CallType == "External" {
		return r.DstNumber
	}
	return ""
}

// settle counts every call whose last leg is before the mark, and keeps the
// ones beside a stretch still to be read where a leg arriving later can find
// them.
func (s *callStats) settle(before time.Time, loc *time.Location, gaps []gap) {
	for id, o := range s.Open {
		if o.Last.Before(before) {
			s.apply(o, loc, 1)
			delete(s.Open, id)
			if nearGap(o, gaps) {
				if s.Edge == nil {
					s.Edge = map[string]*openCall{}
				}
				s.Edge[id] = o
			}
		}
	}
	for id, o := range s.Edge {
		if !nearGap(o, gaps) {
			delete(s.Edge, id)
		}
	}
}

// nearGap reports whether a call could have legs in one of the stretches: it
// comes within callQuiet of one, which is as far apart as two legs of one call
// are taken to be.
func nearGap(o *openCall, gaps []gap) bool {
	for _, g := range gaps {
		if o.Last.Add(callQuiet).After(g.From) && o.First.Add(-callQuiet).Before(g.To) {
			return true
		}
	}
	return false
}

// apply counts a call into every total and breakdown, or with n of -1 takes
// it back out. A breakdown row left with no calls goes, so that it is not
// listed as a row of zeros.
func (s *callStats) apply(o *openCall, loc *time.Location, n int) {
	s.Total.add(o, n)
	at := o.First.In(loc)
	year, week := at.ISOWeek()
	dir := "internal"
	ext := o.From
	if o.In {
		dir, ext = "inbound", o.AnsweredBy
	} else if o.Out {
		dir = "outbound"
	}
	dept := s.Dir.Departments[ext]
	if dept == "" {
		dept = "unmapped"
	}
	if ext == "" {
		ext = "none"
	}
	trunk := o.Trunk
	if trunk == "" {
		trunk = "unmapped"
	}
	keys := map[string]string{
		"month": at.Format("2006-01"), "week": fmt.Sprintf("%d-W%02d", year, week),
		"day": at.Format("2006-01-02"), "hour": at.Format("15:00"), "weekday": at.Weekday().String(),
		"direction": dir, "department": dept, "extension": ext, "trunk": trunk,
	}
	// Every breakdown is kept twice: over all calls, and over this call's
	// direction alone, so an outbound report's months and extensions are not
	// swamped by the inbound calls the same people answered.
	for _, prefix := range []string{"", dir + "/"} {
		for group, key := range keys {
			s.tallyIn(prefix+group, key, o, n)
		}
		for q := range o.Queues {
			s.tallyIn(prefix+"queue", q, o, n)
		}
	}
}

func (s *callStats) tallyIn(group, key string, o *openCall, n int) {
	t := s.in(group, key)
	t.add(o, n)
	if t.Calls <= 0 {
		delete(s.Groups[group], key)
	}
}

func (s *callStats) in(group, key string) *tally {
	g := s.Groups[group]
	if g == nil {
		g = map[string]*tally{}
		s.Groups[group] = g
	}
	if g[key] == nil {
		g[key] = &tally{}
	}
	return g[key]
}

// CallTotals are one group's numbers as a caller reads them.
type CallTotals struct {
	Key         string  `json:"key,omitempty"`
	Name        string  `json:"name,omitempty"`
	Calls       int     `json:"calls"`
	Outbound    int     `json:"outbound"`
	Inbound     int     `json:"inbound"`
	Internal    int     `json:"internal"`
	Answered    int     `json:"answered"`
	Unanswered  int     `json:"unanswered"`
	AnswerRate  float64 `json:"answer_rate_percent"`
	OutAnswered int     `json:"outbound_answered"`
	Forwarded   int     `json:"forwarded_outside"`
	Transferred int     `json:"transferred"`
	Legs        int     `json:"legs"`
	TalkMinutes float64 `json:"talk_minutes"`
	AvgTalk     float64 `json:"avg_talk_seconds"`
	AvgRing     float64 `json:"avg_ring_seconds"`
	// Change is against the month before. Absent when that month is not whole.
	Change *float64 `json:"change_percent,omitempty"`
}

func ratio(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return round1(a / b)
}

func (t *tally) totals(key, name string) CallTotals {
	return CallTotals{Key: key, Name: name, Calls: t.Calls, Outbound: t.Outbound, Inbound: t.Inbound,
		Internal: t.Internal, Answered: t.Answered, Unanswered: t.Calls - t.Answered,
		AnswerRate: ratio(100*float64(t.Answered), float64(t.Calls)), OutAnswered: t.OutAnswered,
		Forwarded: t.Forwarded, Transferred: t.Transferred, Legs: t.Legs,
		TalkMinutes: round1(t.Talk / 60), AvgTalk: ratio(t.Talk, float64(t.Answered)),
		AvgRing: ratio(t.Ring, float64(t.RingLegs))}
}

// rows renders one breakdown: in time order for the ones that are times, and
// busiest first for the rest.
//
// prefix is "" for every call, or "outbound/" and the like for one direction.
func (s *callStats) rows(prefix, group string, from, to time.Time, loc *time.Location) []CallTotals {
	var out []CallTotals
	for key, t := range s.Groups[prefix+group] {
		name := ""
		switch group {
		case "extension", "queue":
			name = s.Dir.Names[key]
		case "trunk":
			name = s.Dir.Trunks[key]
		}
		out = append(out, t.totals(key, name))
	}
	timed := group == "month" || group == "week" || group == "day" || group == "hour"
	sort.Slice(out, func(i, j int) bool {
		if timed || out[i].Calls == out[j].Calls {
			return out[i].Key < out[j].Key
		}
		return out[i].Calls > out[j].Calls
	})
	if group == "month" {
		for i := 1; i < len(out); i++ {
			prev, err := time.ParseInLocation("2006-01", out[i-1].Key, loc)
			next := prev.AddDate(0, 1, 0)
			if err != nil || prev.Before(from) || next.Format("2006-01") != out[i].Key ||
				next.AddDate(0, 1, 0).After(to) || out[i-1].Calls == 0 {
				continue
			}
			c := round1(100 * float64(out[i].Calls-out[i-1].Calls) / float64(out[i-1].Calls))
			out[i].Change = &c
		}
	}
	return out
}

// averages are calls per day and per weekday over the window: every day of it,
// including ones with no calls.
func (s *callStats) averages(prefix string, from, to time.Time, loc *time.Location) (daily, weekday float64) {
	var days, weekdays, calls, inWeek float64
	start := from.In(loc)
	for d := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc); d.Before(to); d = d.AddDate(0, 0, 1) {
		n := 0.0
		if t := s.Groups[prefix+"day"][d.Format("2006-01-02")]; t != nil {
			n = float64(t.Calls)
		}
		days++
		calls += n
		if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
			weekdays++
			inWeek += n
		}
	}
	return ratio(calls, days), ratio(inWeek, weekdays)
}

// busiest names the group's key with the most calls.
func (s *callStats) busiest(prefix, group string) string {
	best, n := "", -1
	for k, t := range s.Groups[prefix+group] {
		if t.Calls > n || t.Calls == n && k < best {
			best, n = k, t.Calls
		}
	}
	return best
}

// isoSeconds reads 3CX's ISO 8601 duration as seconds.
func isoSeconds(iso string) float64 {
	rest, ok := strings.CutPrefix(strings.TrimSpace(iso), "P")
	if !ok {
		return 0
	}
	total, num := 0.0, ""
	for _, r := range rest {
		switch {
		case r >= '0' && r <= '9' || r == '.':
			num += string(r)
			continue
		case r == 'T':
			num = ""
			continue
		}
		n, _ := strconv.ParseFloat(num, 64)
		num = ""
		switch r {
		case 'D':
			total += n * 86400
		case 'H':
			total += n * 3600
		case 'M':
			total += n * 60
		case 'S':
			total += n
		}
	}
	return total
}
