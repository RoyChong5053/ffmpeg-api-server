package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Engine runs the job queue against one-api's /v1/ffmpeg passthrough.
type Engine struct {
	store  *JobStore
	set    func() Settings // live settings snapshot
	davFn  func() *WebDAV  // live webdav client (nil if unconfigured)
	client *http.Client

	paused   atomic.Bool
	gen      atomic.Int64 // generation bumped on settings change (concurrency)
	wake     chan struct{}
	recent   []int64 // finish timestamps for rolling rate
	recentMu sync.Mutex

	runningCount atomic.Int64

	wg sync.WaitGroup
}

func NewEngine(store *JobStore, set func() Settings, davFn func() *WebDAV) *Engine {
	e := &Engine{
		store: store,
		set:   set,
		davFn: davFn,
		client: &http.Client{
			// worker self-kills at 500s; allow margin for network + one-api
			Timeout: 560 * time.Second,
		},
		wake: make(chan struct{}, 64),
	}
	return e
}

// Start spawns 8 worker goroutines; the settings concurrency limit is
// enforced dynamically via runningCount (NotifyConfig needs no respawns).
func (e *Engine) Start() {
	for i := 0; i < 8; i++ {
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			e.loop()
		}()
	}
}

func (e *Engine) NotifyConfig() {
	e.gen.Add(1)
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) Pause()         { e.paused.Store(true) }
func (e *Engine) Resume()        { e.paused.Store(false); e.kick() }
func (e *Engine) IsPaused() bool { return e.paused.Load() }

// RecentDone returns finish timestamps for the rolling rate stat.
func (e *Engine) RecentDone() []int64 {
	e.recentMu.Lock()
	defer e.recentMu.Unlock()
	out := make([]int64, len(e.recent))
	copy(out, e.recent)
	return out
}
func (e *Engine) kick() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// CancelPending marks all pending jobs canceled.
func (e *Engine) CancelPending() int {
	n := 0
	for _, id := range e.store.Pending() {
		e.store.Update(id, func(j *Job) {
			if j.State == StatePending {
				j.State = StateCanceled
				j.Note = appendNote(j.Note, "canceled by user")
				j.FinishedAt = time.Now().Unix()
				n++
			}
		})
	}
	return n
}

func (e *Engine) loop() {
	for range e.wake {
		for {
			if e.paused.Load() {
				break
			}
			if int(e.runningCount.Load()) >= e.set().Concurrency {
				break
			}
			ids := e.store.Pending()
			if len(ids) == 0 {
				break
			}
			// claim the first pending job; a concurrent goroutine may win it
			var id string
			claimed := false
			e.store.mu.Lock()
			for _, cand := range ids {
				if j, ok := e.store.byID[cand]; ok && j.State == StatePending {
					j.State = StateRunning
					j.StartedAt = time.Now().Unix()
					id = cand
					claimed = true
					break
				}
			}
			if claimed {
				e.store.saveLocked()
			}
			e.store.mu.Unlock()
			if !claimed {
				break
			}
			e.runningCount.Add(1)
			e.run(id)
			e.runningCount.Add(-1)
		}
	}
}

var retryBackoff = []time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second}

func (e *Engine) run(id string) {
	j, ok := e.store.Get(id)
	if !ok {
		return
	}
	defer func() {
		e.recentMu.Lock()
		e.recent = append(e.recent, time.Now().Unix())
		if len(e.recent) > 4096 {
			e.recent = e.recent[len(e.recent)-2048:]
		}
		e.recentMu.Unlock()
		e.kick()
	}()

	params := j.Params
	// 1. fetch source
	var raw []byte
	if j.WebDAV {
		dav := e.davFn()
		if dav == nil {
			e.fail(id, "webdav not configured")
			return
		}
		data, err := dav.Get(j.Source)
		if err != nil {
			e.retryOrFail(id, fmt.Errorf("download %s: %w", j.Source, err))
			return
		}
		raw = data
	} else {
		data, err := os.ReadFile(j.Source)
		if err != nil {
			e.fail(id, fmt.Sprintf("read source: %v", err))
			return
		}
		raw = data
	}
	if int64(len(raw)) > maxInputRaw {
		e.fail(id, fmt.Sprintf("source too large (%d bytes > %d)", len(raw), maxInputRaw))
		return
	}

	// 2. dry run: record the equivalent command, don't dispatch
	if j.DryRun {
		e.store.Update(id, func(j *Job) {
			j.State = StateDone
			j.InBytes = int64(len(raw))
			j.Note = "dry-run: " + DryRunCommand(j.Name, params, j.OutPath)
			j.FinishedAt = time.Now().Unix()
		})
		return
	}

	// 3. dispatch through one-api (3 attempts with backoff)
	var respBody []byte
	var lastErr error
	for attempt := 0; attempt <= len(retryBackoff); attempt++ {
		e.store.Update(id, func(j *Job) { j.Attempts = attempt + 1 })
		respBody, lastErr = e.dispatch(j, raw, params)
		if lastErr == nil {
			break
		}
		if attempt < len(retryBackoff) {
			time.Sleep(retryBackoff[attempt])
		}
	}
	if lastErr != nil {
		e.retryOrFail(id, lastErr)
		return
	}

	// 4. parse worker response
	var wr WorkerResponse
	if err := json.Unmarshal(respBody, &wr); err != nil {
		e.retryOrFail(id, fmt.Errorf("parse response: %w", err))
		return
	}
	if wr.Status != "ok" {
		e.retryOrFail(id, fmt.Errorf("worker %s: %s", wr.Status, wr.Error))
		return
	}
	out, err := base64.StdEncoding.DecodeString(wr.Output.DataB64)
	if err != nil {
		e.retryOrFail(id, fmt.Errorf("decode output: %w", err))
		return
	}

	// 5. write output
	if j.WebDAV {
		dav := e.davFn()
		if dav == nil {
			e.retryOrFail(id, fmt.Errorf("webdav not configured"))
			return
		}
		if err := dav.Put(j.OutPath, out); err != nil {
			e.retryOrFail(id, fmt.Errorf("upload output: %w", err))
			return
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(j.OutPath), 0o755); err != nil {
			e.retryOrFail(id, fmt.Errorf("mkdir output: %w", err))
			return
		}
		tmp := j.OutPath + ".tmp"
		if err := os.WriteFile(tmp, out, 0o644); err != nil {
			e.retryOrFail(id, fmt.Errorf("write output: %w", err))
			return
		}
		if err := os.Rename(tmp, j.OutPath); err != nil {
			e.retryOrFail(id, fmt.Errorf("rename output: %w", err))
			return
		}
	}

	// 6. post action on the source
	if err := e.postAction(j); err != nil {
		e.store.Update(id, func(j *Job) {
			j.Note = appendNote(j.Note, "post-action failed: "+err.Error())
		})
	}

	e.store.Update(id, func(j *Job) {
		j.State = StateDone
		j.Host = wr.Host
		j.Encoder = wr.Encoder
		j.InBytes = wr.InBytes
		j.OutBytes = wr.OutBytes
		j.ElapsedMs = wr.ElapsedMs
		j.FinishedAt = time.Now().Unix()
	})
}

type WorkerResponse struct {
	Status    string `json:"status"`
	Error     string `json:"error"`
	Host      string `json:"host"`
	Encoder   string `json:"encoder"`
	InBytes   int64  `json:"in_bytes"`
	OutBytes  int64  `json:"out_bytes"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Output    struct {
		Name    string `json:"name"`
		DataB64 string `json:"data_b64"`
	} `json:"output"`
}

func (e *Engine) dispatch(j *Job, raw []byte, params Params) ([]byte, error) {
	s := e.set()
	if s.OneAPIBase == "" || s.OneAPIToken == "" {
		return nil, fmt.Errorf("one-api not configured")
	}
	model := "ffmpeg-" + params.Format
	reqBody, _ := json.Marshal(map[string]any{
		"model": model, "v": 1, "op": "convert",
		"job_id": j.ID,
		"input": map[string]string{
			"name":     j.Name,
			"data_b64": base64.StdEncoding.EncodeToString(raw),
		},
		"params":      params.workerParams(),
		"timeout_sec": 480,
	})
	req, err := http.NewRequest("POST", strings.TrimRight(s.OneAPIBase, "/")+"/v1/ffmpeg", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.OneAPIToken)
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("one-api request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 40<<20))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		snip := string(body)
		if len(snip) > 300 {
			snip = snip[:300]
		}
		return nil, fmt.Errorf("one-api HTTP %d: %s", resp.StatusCode, strings.TrimSpace(snip))
	}
	return body, nil
}

// retryOrFail treats transient errors as retryable within the job (the
// attempt loop already exhausted); records the terminal error.
func (e *Engine) retryOrFail(id string, err error) {
	e.fail(id, err.Error())
}

func (e *Engine) fail(id, msg string) {
	e.store.Update(id, func(j *Job) {
		j.State = StateError
		j.LastError = msg
		j.FinishedAt = time.Now().Unix()
	})
}

func (e *Engine) postAction(j *Job) error {
	switch j.PostAction {
	case "move", "delete":
	default:
		return nil // keep
	}
	if j.WebDAV {
		dav := e.davFn()
		if dav == nil {
			return fmt.Errorf("webdav not configured")
		}
		if j.PostAction == "delete" {
			return dav.Delete(j.Source)
		}
		dir := path.Dir(j.Source)
		base := path.Base(j.Source)
		dst := strings.TrimSuffix(dir, "/") + "/.ffmpeg-processed/" + base
		return dav.Move(j.Source, dst)
	}
	// local
	if j.PostAction == "delete" {
		return os.Remove(j.Source)
	}
	processed := filepath.Join(filepath.Dir(j.Source), ".ffmpeg-processed")
	if err := os.MkdirAll(processed, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(processed, filepath.Base(j.Source))
	data, err := os.ReadFile(j.Source)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return err
	}
	return os.Remove(j.Source)
}

// DryRunCommand renders the ffmpeg command the worker would run (audit view).
func DryRunCommand(name string, p Params, outPath string) string {
	args := []string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-i", name}
	if p.MaxW > 0 && p.MaxH > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale=w=%d:h=%d:force_original_aspect_ratio=decrease", p.MaxW, p.MaxH))
	}
	switch p.Format {
	case "avif":
		args = append(args, "-c:v", "libaom-av1", "-crf", fmt.Sprint(p.Quality),
			"-b:v", "0", "-cpu-used", fmt.Sprint(p.Speed), "-row-mt", "1")
	case "webp":
		args = append(args, "-c:v", "libwebp", "-quality", fmt.Sprint(p.Quality),
			"-compression_level", fmt.Sprint(p.Speed))
	case "jpg":
		qv := 31 - int(float64(p.Quality-1)*29/99)
		if qv < 2 {
			qv = 2
		}
		if qv > 31 {
			qv = 31
		}
		args = append(args, "-c:v", "mjpeg", "-q:v", fmt.Sprint(qv))
	case "png":
		args = append(args, "-c:v", "png", "-compression_level", fmt.Sprint(p.Quality))
	}
	if p.StripMeta {
		args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	}
	args = append(args, outPath)
	return strings.Join(args, " ")
}
