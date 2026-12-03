package threecx

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A call report: a long read of the call log, run in the background, that
// writes every leg to a compressed CSV and counts the calls as it goes.
//
// One job does both because the read is the cost. A quarter of a busy system is
// a million rows, and reading it twice to answer two questions about it is
// twice the load on somebody's live PBX.
//
// Progress is written to disk after every slice: the file's length, the
// position, and the totals, in that order of trust. The CSV is a series of gzip
// members, which is still one valid gzip file, so a report that was cut off is
// resumed by truncating to the last recorded length and going on. Nothing is
// resumed without being asked: starting mcpd must not sign in to a phone system.

const (
	reportRetries   = 3
	maxReportGaps   = 5
	maxReportWindow = 400 * 24 * time.Hour
	// maxDirectory bounds the lookups that name departments. Past a PBX's size.
	maxDirectory = 20000
)

// reportBackoff is the first wait between retries and reportPause the rest
// between slices. Variables for the tests.
var (
	reportBackoff = 2 * time.Second
	reportPause   = 250 * time.Millisecond
)

const (
	jobRunning     = "running"
	jobDone        = "done"
	jobPartial     = "partial"
	jobFailed      = "failed"
	jobCancelled   = "cancelled"
	jobInterrupted = "interrupted"
)

// gap is a stretch of the window that could not be read.
type gap struct {
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	Error string    `json:"error"`
}

// callJob is a report's record, as it is on disk.
type callJob struct {
	ID, SystemID, State, Error string
	Direction, Timezone        string
	From, To, At               time.Time
	Started, Finished          time.Time
	Read, Written, Repeats     int
	Slices, Retries            int
	Width                      time.Duration
	// Ceil is the widest slice worth asking for, once one has proved too wide:
	// growing back into it would spend a minute of the phone system's time on
	// every other slice.
	Ceil  time.Duration
	Gaps  []gap
	Bytes int64
	// Last are the ids in the slice before this one, so a row on the edge of
	// two is written once.
	Last  []string
	Stats *callStats
}

// jobs holds an instance's reports and the directory they live in.
type jobs struct {
	mu      sync.Mutex
	dir     string
	keep    time.Duration
	byID    map[string]*callJob
	cancels map[string]context.CancelFunc
	slots   chan struct{}
	wg      sync.WaitGroup
	closed  bool
}

var jobID = regexp.MustCompile(`^calls_[0-9a-f]{32}$`)

func newJobs(scratch, instance string, keep time.Duration, at int) *jobs {
	if scratch == "" {
		scratch = os.TempDir()
	}
	return &jobs{dir: filepath.Join(scratch, "call-reports", identifier(instance)), keep: keep,
		byID: map[string]*callJob{}, cancels: map[string]context.CancelFunc{}, slots: make(chan struct{}, at)}
}

func (j *jobs) csv(id string) string   { return filepath.Join(j.dir, id+".csv.gz") }
func (j *jobs) state(id string) string { return filepath.Join(j.dir, id+".json") }

// load reads back what an earlier process left. One that was running then is
// interrupted now.
func (j *jobs) load() {
	files, _ := filepath.Glob(filepath.Join(j.dir, "calls_*.json"))
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, f := range files {
		raw, err := os.ReadFile(f)
		var job callJob
		if err != nil || json.Unmarshal(raw, &job) != nil || !jobID.MatchString(job.ID) || job.Stats == nil {
			continue
		}
		if j.byID[job.ID] != nil {
			continue
		}
		if job.State == jobRunning {
			job.State = jobInterrupted
		}
		j.byID[job.ID] = &job
	}
}

// sweep removes reports past their keeping time, with their files.
func (j *jobs) sweep(now time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for id, job := range j.byID {
		last := job.Finished
		if last.IsZero() {
			last = job.Started
			// An interrupted one is kept from its last progress.
			if fi, err := os.Stat(j.state(id)); err == nil {
				last = fi.ModTime()
			}
		}
		if job.State != jobRunning && now.Sub(last) > j.keep {
			_ = os.Remove(j.csv(id))
			_ = os.Remove(j.state(id))
			delete(j.byID, id)
		}
	}
	// Anything with no record: nothing can reach it, so nothing should keep it.
	files, _ := filepath.Glob(filepath.Join(j.dir, "calls_*"))
	for _, f := range files {
		id, _, _ := strings.Cut(filepath.Base(f), ".")
		if j.byID[id] == nil {
			if fi, err := os.Stat(f); err == nil && now.Sub(fi.ModTime()) > j.keep {
				_ = os.Remove(f)
			}
		}
	}
}

// save writes the record beside the file it describes, replacing the old one
// whole so a crash leaves one or the other. Called with the lock held.
func (j *jobs) save(job *callJob) error {
	raw, err := json.Marshal(job)
	if err != nil {
		return err
	}
	tmp := j.state(job.ID) + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, j.state(job.ID))
}

// get finds a report by its id, only for the phone system it is of.
func (j *jobs) get(id, systemID string) (*callJob, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job := j.byID[strings.TrimSpace(id)]
	if job == nil || job.SystemID != systemID {
		return nil, fmt.Errorf("this phone system has no call report %q; it may have been removed after its keeping time", id)
	}
	return job, nil
}

// newest is the last report started for a phone system.
func (j *jobs) newest(systemID string) *callJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out *callJob
	for _, job := range j.byID {
		if job.SystemID == systemID && (out == nil || job.Started.After(out.Started)) {
			out = job
		}
	}
	return out
}

func newJobID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "calls_" + hex.EncodeToString(b[:]), nil
}

// begin claims a slot and runs a report. One at a time for a phone system, and
// only so many at once for the instance.
func (p *Plugin) beginReport(acct *account, job *callJob) error {
	j := p.reports
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return fmt.Errorf("mcpd is shutting down; ask again once it is back")
	}
	for id := range j.cancels {
		if other := j.byID[id]; other != nil && other.SystemID == job.SystemID {
			return fmt.Errorf("a call report is already running for this phone system: %s", id)
		}
	}
	select {
	case j.slots <- struct{}{}:
	default:
		return fmt.Errorf("%d call reports are already running, which is as many as this instance allows; wait for one to finish", cap(j.slots))
	}
	was := job.State
	job.State, job.Error, job.Finished = jobRunning, "", time.Time{}
	err := os.MkdirAll(j.dir, 0o700)
	if err == nil {
		err = j.save(job)
	}
	if err != nil {
		job.State = was
		<-j.slots
		return fmt.Errorf("the call report could not be written on this host: %w", err)
	}
	j.byID[job.ID] = job
	ctx, cancel := context.WithCancel(context.Background())
	j.cancels[job.ID] = cancel
	j.wg.Add(1)
	go func() {
		defer j.wg.Done()
		defer func() { <-j.slots }()
		defer cancel()
		p.runReport(ctx, acct, job)
	}()
	return nil
}

func (p *Plugin) runReport(ctx context.Context, acct *account, job *callJob) {
	started := time.Now()
	err := p.readReport(ctx, acct, job)
	j := p.reports
	j.mu.Lock()
	delete(j.cancels, job.ID)
	switch {
	case ctx.Err() != nil && job.State == jobCancelled:
	case ctx.Err() != nil:
		job.State = jobInterrupted
	case err != nil:
		job.State, job.Error, job.Finished = jobFailed, err.Error(), time.Now()
	case len(job.Gaps) > 0:
		job.State, job.Finished = jobPartial, time.Now()
	default:
		job.State, job.Finished = jobDone, time.Now()
	}
	if job.State == jobCancelled {
		job.Finished = time.Now()
	}
	if serr := j.save(job); serr != nil {
		p.deps.Log.Error("3cx call report record could not be saved", "job", job.ID, "error", serr)
	}
	state, rows, gaps := job.State, job.Written, len(job.Gaps)
	j.mu.Unlock()
	if ctx.Err() == nil {
		acct.note(err)
	}
	p.deps.Log.Info("3cx call report ended", "customer", acct.owner.name, "system", acct.name,
		"job", job.ID, "state", state, "rows", rows, "gaps", gaps, "took", time.Since(started), "error", err)
}

// cancelReport stops a running report. What it has read is kept.
func (p *Plugin) cancelReport(job *callJob) {
	j := p.reports
	j.mu.Lock()
	defer j.mu.Unlock()
	if stop := j.cancels[job.ID]; stop != nil {
		job.State = jobCancelled
		stop()
	} else if job.State == jobInterrupted {
		job.State, job.Finished = jobCancelled, time.Now()
		_ = j.save(job)
	}
}

// readReport walks the window from where the job left off.
func (p *Plugin) readReport(ctx context.Context, acct *account, job *callJob) error {
	loc, err := time.LoadLocation(job.Timezone)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p.reports.csv(job.ID), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("the report's file could not be opened: %w", err)
	}
	defer f.Close()
	// Back to the last slice that was recorded whole.
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() < job.Bytes {
		return fmt.Errorf("the report's file is shorter than its record, so it cannot be gone on with; start a new one")
	}
	if err := f.Truncate(job.Bytes); err != nil {
		return err
	}
	if _, err := f.Seek(job.Bytes, io.SeekStart); err != nil {
		return err
	}
	if job.Bytes == 0 {
		dir, err := p.readDirectory(ctx, acct)
		if err != nil {
			return err
		}
		p.reports.mu.Lock()
		job.Stats.Dir = dir
		p.reports.mu.Unlock()
		n, err := appendCSV(f, nil, loc, true)
		if err != nil {
			return err
		}
		p.reports.mu.Lock()
		job.Bytes = n
		p.reports.mu.Unlock()
	}
	badRun := 0
	for job.At.Before(job.To) {
		lo, hi := job.At, job.At.Add(job.Width)
		if hi.After(job.To) {
			hi = job.To
		}
		began := time.Now()
		rows, err := p.reportSlice(ctx, acct, job, lo, hi)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isTooSlow(err) && hi.Sub(lo) > minSlice {
			p.reports.mu.Lock()
			job.Width = max(hi.Sub(lo)/2, minSlice)
			job.Ceil = job.Width
			job.Retries++
			p.reports.mu.Unlock()
			continue
		}
		var bad *gap
		if err != nil {
			if permanent(err) {
				return err
			}
			if badRun++; badRun >= maxReportGaps {
				return fmt.Errorf("%d stretches in a row could not be read, so the report stopped: %w", badRun, err)
			}
			bad = &gap{From: lo, To: hi, Error: err.Error()}
			rows = nil
		} else {
			badRun = 0
		}
		if err := p.recordSlice(f, job, rows, hi, loc, bad, time.Since(began)); err != nil {
			return fmt.Errorf("the report could not be written: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(reportPause):
		}
	}
	p.reports.mu.Lock()
	job.Stats.settle(job.To.Add(callQuiet), loc)
	p.reports.mu.Unlock()
	return nil
}

// recordSlice adds one slice to the file and the totals, and saves both.
func (p *Plugin) recordSlice(f *os.File, job *callJob, rows []callRecord, hi time.Time, loc *time.Location, bad *gap, took time.Duration) error {
	last := make(map[string]bool, len(job.Last))
	for _, id := range job.Last {
		last[id] = true
	}
	// One id can repeat within a slice as well.
	seen := make(map[string]bool, len(rows))
	var keep, write []callRecord
	for _, r := range rows {
		if r.Cdr != "" {
			if last[r.Cdr] || seen[r.Cdr] {
				continue
			}
			seen[r.Cdr] = true
		}
		keep = append(keep, r)
		if job.Direction == "" || strings.HasPrefix(strings.ToLower(r.Direction), job.Direction) {
			write = append(write, r)
		}
	}
	n, err := appendCSV(f, write, loc, false)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	j := p.reports
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range keep {
		if at, err := time.Parse(time.RFC3339, r.Start); err == nil {
			job.Stats.leg(r, at)
		}
	}
	job.Stats.settle(hi.Add(-callQuiet), loc)
	job.Read += len(rows)
	job.Repeats += len(rows) - len(keep)
	job.Written += len(write)
	job.Slices++
	job.Bytes += n
	job.At = hi
	if bad != nil {
		job.Gaps = append(job.Gaps, *bad)
	} else {
		job.Last = ids
		if took < quickRead {
			job.Width = min(job.Width*2, maxSlice)
			if job.Ceil > 0 {
				job.Width = min(job.Width, job.Ceil)
			}
		} else if took > 4*quickRead {
			job.Width = max(job.Width/2, minSlice)
		}
	}
	return j.save(job)
}

// reportSlice reads one slice, trying again when the failure is the passing
// kind, and checks the phone system's own count of it.
func (p *Plugin) reportSlice(ctx context.Context, acct *account, job *callJob, lo, hi time.Time) ([]callRecord, error) {
	for try := 0; ; try++ {
		rows, err := readCounted(ctx, acct.client, lo, hi)
		if err == nil || ctx.Err() != nil || isTooSlow(err) || permanent(err) || try >= reportRetries {
			return rows, err
		}
		p.reports.mu.Lock()
		job.Retries++
		p.reports.mu.Unlock()
		wait := reportBackoff << try
		acct.client.log.DebugContext(ctx, "3cx call report slice failed; trying again",
			"job", job.ID, "from", lo, "to", hi, "try", try+1, "wait", wait, "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func readCounted(ctx context.Context, c *Client, lo, hi time.Time) ([]callRecord, error) {
	q := url.Values{"$orderby": {"StartTime asc,CdrId asc"}, "$count": {"true"}}
	var body struct {
		Count *int          `json:"@odata.count"`
		Value *[]callRecord `json:"value"`
	}
	if err := c.get(ctx, callLogPath(lo, hi.Add(-time.Millisecond)), q, &body); err != nil {
		return nil, err
	}
	if body.Value == nil {
		return nil, fmt.Errorf("3cx: the call log answered without a list of calls")
	}
	if body.Count != nil && *body.Count != len(*body.Value) {
		return nil, fmt.Errorf("3cx: the phone system counted %d rows and sent %d", *body.Count, len(*body.Value))
	}
	return *body.Value, nil
}

// readDirectory reads the names and departments a report is broken down by.
func (p *Plugin) readDirectory(ctx context.Context, acct *account) (directory, error) {
	d := directory{Departments: map[string]string{}, Names: map[string]string{}, Trunks: map[string]string{}}
	groups, err := p.readGroups(ctx, acct, departmentFields)
	if err != nil {
		return d, err
	}
	byID := map[int]string{}
	for _, g := range groups {
		byID[g.ID] = g.Name
	}
	users, err := list[userSummary](ctx, acct.client, "Users",
		url.Values{"$select": {"Number,DisplayName,PrimaryGroupId"}, "$orderby": {"Number"}}, maxDirectory)
	if err != nil {
		return d, err
	}
	for _, u := range users.Rows {
		d.Names[u.Number] = u.DisplayName
		if n := byID[u.PrimaryGroupID]; n != "" {
			d.Departments[u.Number] = n
		}
	}
	type named struct{ Number, Name string }
	queues, err := list[named](ctx, acct.client, "Queues", url.Values{"$select": {"Number,Name"}, "$orderby": {"Number"}}, maxDirectory)
	if err != nil {
		return d, err
	}
	for _, q := range queues.Rows {
		d.Names[q.Number] = q.Name
	}
	trunks, err := p.readTrunks(ctx, acct)
	if err != nil {
		return d, err
	}
	for _, t := range trunks {
		d.Trunks[t.Number] = t.Gateway.Name
	}
	return d, nil
}

var csvHeader = []string{"start", "call_id", "leg_id", "direction", "type", "status", "answered",
	"from", "from_name", "from_number", "to", "to_name", "to_number", "ring_seconds", "talk_seconds"}

// appendCSV writes rows as one more gzip member and reports its size.
func appendCSV(f *os.File, rows []callRecord, loc *time.Location, header bool) (int64, error) {
	if len(rows) == 0 && !header {
		return 0, nil
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	cw := csv.NewWriter(zw)
	if header {
		_ = cw.Write(csvHeader)
	}
	for _, r := range rows {
		start := r.Start
		if at, err := time.Parse(time.RFC3339, r.Start); err == nil {
			start = at.In(loc).Format(time.RFC3339)
		}
		_ = cw.Write([]string{start, safeCell(r.Main), safeCell(r.Cdr), safeCell(r.Direction), safeCell(r.CallType),
			safeCell(r.Status), fmt.Sprint(r.Answered), safeCell(r.SrcDn), safeCell(r.SrcName), safeCell(r.SrcNumber),
			safeCell(r.DstDn), safeCell(r.DstName), safeCell(r.DstNumber),
			fmt.Sprintf("%.0f", isoSeconds(r.Ringing)), fmt.Sprintf("%.0f", isoSeconds(r.Talking))})
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	n, err := f.Write(buf.Bytes())
	return int64(n), err
}

var plainNumber = regexp.MustCompile(`^\+?[0-9 ().-]+$`)

// safeCell keeps a caller's name from being run as a formula when the file is
// opened in a spreadsheet. A caller chooses their own caller ID.
func safeCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) && !plainNumber.MatchString(s) {
		return "'" + s
	}
	return s
}

// OpenFile implements plugins.FileSource: a finished report's CSV.
func (p *Plugin) OpenFile(_ context.Context, id string) (string, io.ReadCloser, error) {
	p.reports.sweep(time.Now())
	j := p.reports
	j.mu.Lock()
	defer j.mu.Unlock()
	job := j.byID[id]
	if job == nil {
		return "", nil, os.ErrNotExist
	}
	if job.State == jobRunning || j.cancels[id] != nil {
		return "", nil, fmt.Errorf("that report is still running")
	}
	f, err := os.Open(j.csv(id))
	if err != nil {
		return "", nil, os.ErrNotExist
	}
	name := fmt.Sprintf("calls-%s-%s-%s", job.SystemID, job.From.Format("20060102"), job.To.Add(-time.Second).Format("20060102"))
	if job.State != jobDone {
		name += "-partial"
	}
	// Only as far as the record: what is past it was never finished.
	return name + ".csv.gz", struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, job.Bytes), f}, nil
}
