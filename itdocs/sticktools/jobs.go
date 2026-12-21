package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Job is one tool run: started at the stick or (later) from the app.
type Job struct {
	ID         string     `json:"job_id"`
	Tool       string     `json:"tool"`
	Title      string     `json:"title"`
	Origin     string     `json:"origin"` // stick | app
	By         string     `json:"started_by"`
	State      string     `json:"state"` // queued | running | done | failed | cancelled
	StartedAt  string     `json:"started_at"`
	FinishedAt string     `json:"finished_at,omitempty"`
	Percent    *int       `json:"percent"`
	Text       string     `json:"text"`
	ETASeconds int        `json:"eta_seconds,omitempty"`
	Log        []logEntry `json:"log"`
	Result     any        `json:"result"`
	Error      string     `json:"error,omitempty"`

	mu     sync.Mutex
	cancel context.CancelFunc
	// safeCancel: the tool may stop at once; otherwise it stops at the next
	// safe point, which it checks with Job.stopRequested.
	safeCancel bool
	stop       bool
}

type logEntry struct {
	At   string `json:"at"`
	Text string `json:"text"`
}

type jobManager struct {
	mu   sync.Mutex
	jobs map[string]*Job
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// start runs fn in the background. safeCancel tells whether cancelling may
// interrupt the tool at any point (read-only or copy work).
func (m *jobManager) start(tool, title, origin string, safeCancel bool, fn func(ctx context.Context, j *Job) (any, error)) *Job {
	return m.startAs("", tool, title, origin, "", safeCancel, fn)
}

// startAs starts a job with a given id (from the app) and who started it.
func (m *jobManager) startAs(id, tool, title, origin, by string, safeCancel bool, fn func(ctx context.Context, j *Job) (any, error)) *Job {
	if id == "" || len(id) > 64 {
		id = newID()
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &Job{ID: id, Tool: tool, Title: title, Origin: origin, By: by, State: "running",
		StartedAt: time.Now().UTC().Format(time.RFC3339), Log: []logEntry{}, cancel: cancel, safeCancel: safeCancel}
	m.mu.Lock()
	m.jobs[j.ID] = j
	m.mu.Unlock()
	go func() {
		defer cancel()
		res, err := func() (res any, err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("interner Fehler: %v", r)
				}
			}()
			return fn(ctx, j)
		}()
		j.mu.Lock()
		defer j.mu.Unlock()
		j.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		if res != nil {
			j.Result = res
		}
		switch {
		case err != nil && (ctx.Err() != nil || j.stop):
			j.State, j.Error = "cancelled", ""
		case err != nil:
			j.State, j.Error = "failed", err.Error()
		default:
			j.State = "done"
			j.Percent = ip(100)
		}
	}()
	return j
}

func (m *jobManager) get(id string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id]
}

func (m *jobManager) list() []map[string]any {
	m.mu.Lock()
	all := make([]*Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		all = append(all, j)
	}
	m.mu.Unlock()
	sort.Slice(all, func(i, k int) bool { return all[i].StartedAt > all[k].StartedAt })
	out := []map[string]any{}
	for _, j := range all {
		out = append(out, j.view())
	}
	return out
}

func (m *jobManager) running() *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		j.mu.Lock()
		r := j.State == "running"
		j.mu.Unlock()
		if r {
			return j
		}
	}
	return nil
}

func (j *Job) view() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	return map[string]any{"job_id": j.ID, "tool": j.Tool, "title": j.Title, "origin": j.Origin, "started_by": j.By, "state": j.State,
		"started_at": j.StartedAt, "finished_at": j.FinishedAt, "progress": map[string]any{"percent": j.Percent,
			"text": j.Text, "eta_seconds": j.ETASeconds}, "log": j.Log, "result": j.Result, "error": nullable(j.Error),
		"safe_cancel": j.safeCancel, "stop_requested": j.stop}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (j *Job) progress(pct int, text string, eta int) {
	j.mu.Lock()
	if pct >= 0 {
		j.Percent = ip(pct)
	} else {
		j.Percent = nil
	}
	j.Text, j.ETASeconds = text, eta
	j.mu.Unlock()
}

func (j *Job) logf(format string, a ...any) {
	j.mu.Lock()
	j.Log = append(j.Log, logEntry{At: time.Now().UTC().Format(time.RFC3339), Text: fmt.Sprintf(format, a...)})
	if len(j.Log) > 50 {
		j.Log = j.Log[len(j.Log)-50:]
	}
	j.mu.Unlock()
}

func (j *Job) setResult(r any) {
	j.mu.Lock()
	j.Result = r
	j.mu.Unlock()
}

// requestCancel stops the job: at once if that is safe, else at the next
// safe point.
func (j *Job) requestCancel() {
	j.mu.Lock()
	j.stop = true
	safe := j.safeCancel
	j.mu.Unlock()
	if safe {
		j.cancel()
	}
}

func (j *Job) stopRequested() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stop
}
