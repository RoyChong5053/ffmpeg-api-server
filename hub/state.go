package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

type WebDAVConfig struct {
	URL  string `json:"url"`
	User string `json:"user"`
	Pass string `json:"pass"`
}

type Settings struct {
	Listen        string       `json:"listen"`
	AuthToken     string       `json:"auth_token"`
	OneAPIBase    string       `json:"oneapi_base"`
	OneAPIToken   string       `json:"oneapi_token"`
	Concurrency   int          `json:"concurrency"`
	WebDAV        WebDAVConfig `json:"webdav"`
	DefaultOut    string       `json:"default_output_dir"`
	DefaultPreset string       `json:"default_preset"`
}

func defaultSettings() Settings {
	return Settings{
		Listen:        "0.0.0.0:8300",
		OneAPIBase:    "http://192.168.10.2:3000",
		Concurrency:   4,
		DefaultPreset: "standard",
	}
}

func loadSettings(path string) (Settings, error) {
	s := defaultSettings()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("parse %s: %w", path, err)
	}
	if s.Concurrency < 1 || s.Concurrency > 8 {
		s.Concurrency = 4
	}
	return s, nil
}

func saveSettings(path string, s Settings) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, data, 0o600)
}

// ---------------------------------------------------------------------------
// Presets
// ---------------------------------------------------------------------------

type Params struct {
	Format    string `json:"format"`
	Quality   int    `json:"quality"`
	Speed     int    `json:"speed"`
	MaxW      int    `json:"max_w,omitempty"`
	MaxH      int    `json:"max_h,omitempty"`
	StripMeta bool   `json:"strip_meta"`
}

type Preset struct {
	Name   string `json:"name"`
	Desc   string `json:"desc"`
	Params Params `json:"params"`
}

var builtinPresets = []Preset{
	{"fast", "webp q75 — quick, visually lossless", Params{Format: "webp", Quality: 75, Speed: 6, StripMeta: true}},
	{"normal", "webp q85 — matches media_compress normal", Params{Format: "webp", Quality: 85, Speed: 6, StripMeta: true}},
	{"standard", "avif crf28 speed4 — matches media_compress normal", Params{Format: "avif", Quality: 28, Speed: 4, StripMeta: true}},
	{"archive", "avif crf32 speed4 — smallest, archival", Params{Format: "avif", Quality: 32, Speed: 4, StripMeta: true}},
	{"quality", "avif crf20 speed2 — high fidelity", Params{Format: "avif", Quality: 20, Speed: 2, StripMeta: true}},
	{"extreme", "avif crf14 speed0 — max compression (slow)", Params{Format: "avif", Quality: 14, Speed: 0, StripMeta: true}},
}

func resolvePreset(name string, custom *Params) (Params, error) {
	if custom != nil && custom.Format != "" {
		p := *custom
		if p.Quality == 0 {
			return Params{}, fmt.Errorf("custom quality required")
		}
		return p, nil
	}
	for _, pr := range builtinPresets {
		if pr.Name == name {
			return pr.Params, nil
		}
	}
	return Params{}, fmt.Errorf("unknown preset %q", name)
}

// workerParams converts hub params into the worker's /v1/ffmpeg params object.
func (p Params) workerParams() map[string]any {
	out := map[string]any{
		"format":     p.Format,
		"quality":    p.Quality,
		"strip_meta": p.StripMeta,
	}
	if p.Format == "avif" || p.Format == "webp" {
		out["speed"] = p.Speed
	}
	if p.MaxW > 0 && p.MaxH > 0 {
		out["resize"] = map[string]int{"max_w": p.MaxW, "max_h": p.MaxH}
	}
	return out
}

// extFor returns the output file extension for the preset format.
func (p Params) extFor() string {
	if p.Format == "jpg" {
		return ".jpg"
	}
	return "." + p.Format
}

// ---------------------------------------------------------------------------
// Jobs
// ---------------------------------------------------------------------------

const (
	StatePending  = "pending"
	StateRunning  = "running"
	StateDone     = "done"
	StateError    = "error"
	StateSkipped  = "skipped"
	StateCanceled = "canceled"
)

var extWhitelist = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".avif": true,
	".bmp": true, ".tif": true, ".tiff": true, ".heic": true, ".heif": true,
}

type Job struct {
	ID         string `json:"id"`
	Source     string `json:"source"` // local path or webdav path
	WebDAV     bool   `json:"webdav"` // source lives on the configured webdav
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	PresetName string `json:"preset"`
	Params     Params `json:"params"`
	OutPath    string `json:"out_path"`    // resolved local output path or webdav path
	PostAction string `json:"post_action"` // keep | move | delete
	DryRun     bool   `json:"dry_run"`

	State     string `json:"state"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error,omitempty"`
	Note      string `json:"note,omitempty"` // dry-run command etc.

	Host      string `json:"host,omitempty"`
	Encoder   string `json:"encoder,omitempty"`
	InBytes   int64  `json:"in_bytes,omitempty"`
	OutBytes  int64  `json:"out_bytes,omitempty"`
	ElapsedMs int64  `json:"elapsed_ms,omitempty"`

	EnqueuedAt int64 `json:"enqueued_at"`
	StartedAt  int64 `json:"started_at,omitempty"`
	FinishedAt int64 `json:"finished_at,omitempty"`
}

func newJobID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return fmt.Sprintf("j%s%04x", time.Now().Format("150401"), uint16(b[0])<<8|uint16(b[1]))
}

type JobStore struct {
	mu   sync.Mutex
	path string
	jobs []*Job
	byID map[string]*Job
}

func NewJobStore(path string) (*JobStore, error) {
	st := &JobStore{path: path, byID: map[string]*Job{}}
	data, err := os.ReadFile(path)
	if err == nil {
		var jobs []*Job
		if err := json.Unmarshal(data, &jobs); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		for _, j := range jobs {
			// Resume: a job that was running when we died never completed.
			if j.State == StateRunning {
				j.State = StatePending
				j.Note = appendNote(j.Note, "reset to pending after hub restart")
			}
			st.jobs = append(st.jobs, j)
			st.byID[j.ID] = j
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return st, nil
}

func appendNote(note, extra string) string {
	if note == "" {
		return extra
	}
	return note + "; " + extra
}

func (st *JobStore) Add(jobs ...*Job) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, j := range jobs {
		if _, dup := st.byID[j.ID]; dup {
			continue
		}
		st.jobs = append(st.jobs, j)
		st.byID[j.ID] = j
	}
	st.saveLocked()
}

func (st *JobStore) All() []*Job {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]*Job, len(st.jobs))
	copy(out, st.jobs)
	return out
}

func (st *JobStore) Get(id string) (*Job, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	j, ok := st.byID[id]
	return j, ok
}

// Update mutates the job under lock and persists.
func (st *JobStore) Update(id string, fn func(j *Job)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if j, ok := st.byID[id]; ok {
		fn(j)
		st.saveLocked()
	}
}

// Pending returns IDs of pending jobs (ordered), skipping canceled ones.
func (st *JobStore) Pending() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []string
	for _, j := range st.jobs {
		if j.State == StatePending {
			out = append(out, j.ID)
		}
	}
	return out
}

func (st *JobStore) saveLocked() {
	var jobs []*Job
	for _, j := range st.jobs {
		// Keep state file bounded: drop done/skipped/canceled older than 7 days
		// once we exceed 4000 jobs.
		jobs = append(jobs, j)
	}
	if len(jobs) > 4000 {
		cutoff := time.Now().Add(-7 * 24 * time.Hour).Unix()
		kept := jobs[:0]
		for _, j := range jobs {
			drop := (j.State == StateDone || j.State == StateSkipped || j.State == StateCanceled) &&
				j.FinishedAt > 0 && j.FinishedAt < cutoff
			if !drop {
				kept = append(kept, j)
			}
		}
		jobs = kept
		st.jobs = kept
		st.byID = map[string]*Job{}
		for _, j := range st.jobs {
			st.byID[j.ID] = j
		}
	}
	data, err := json.MarshalIndent(jobs, "", "  ")
	if err != nil {
		return
	}
	_ = atomicWrite(st.path, data, 0o644)
}

func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ---------------------------------------------------------------------------
// Stats
// ---------------------------------------------------------------------------

type Stats struct {
	Total     int            `json:"total"`
	Counts    map[string]int `json:"counts"`
	InBytes   int64          `json:"in_bytes"`
	OutBytes  int64          `json:"out_bytes"`
	Ratio     float64        `json:"ratio"`
	FilesPerS float64        `json:"files_per_s"`
	ETA_SEC   float64        `json:"eta_sec"`
	Hosts     map[string]int `json:"hosts"`
}

func computeStats(jobs []*Job, recentDone []int64) Stats {
	s := Stats{Counts: map[string]int{}, Hosts: map[string]int{}}
	now := time.Now().Unix()
	for _, j := range jobs {
		s.Total++
		s.Counts[j.State]++
		if j.State == StateDone && !j.DryRun {
			s.InBytes += j.InBytes
			s.OutBytes += j.OutBytes
			if j.Host != "" {
				s.Hosts[j.Host]++
			}
		}
	}
	if s.InBytes > 0 {
		s.Ratio = float64(s.OutBytes) / float64(s.InBytes)
	}
	// rolling rate over last 5 minutes
	var recent int
	for _, t := range recentDone {
		if now-t <= 300 {
			recent++
		}
	}
	if recent > 0 {
		s.FilesPerS = float64(recent) / 300
	}
	pending := s.Counts[StatePending] + s.Counts[StateRunning]
	if s.FilesPerS > 0 && pending > 0 {
		s.ETA_SEC = float64(pending) / s.FilesPerS
	}
	return s
}

func sortJobs(jobs []*Job) {
	sort.SliceStable(jobs, func(i, k int) bool {
		return jobs[i].EnqueuedAt < jobs[k].EnqueuedAt
	})
}
