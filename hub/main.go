package main

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

type Server struct {
	mu      sync.RWMutex
	set     Settings
	setPath string
	store   *JobStore
	engine  *Engine
	dav     *WebDAV // nil until configured/tested
	started time.Time
}

func main() {
	dataDir := flag.String("data", "", "data directory (default ~/.local/state/ffmpeg-hub)")
	flag.Parse()

	if *dataDir == "" {
		home, _ := os.UserHomeDir()
		*dataDir = filepath.Join(home, ".local", "state", "ffmpeg-hub")
	}
	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Fatalf("mkdir data dir: %v", err)
	}
	setPath := filepath.Join(*dataDir, "settings.json")
	jobsPath := filepath.Join(*dataDir, "jobs.json")

	set, err := loadSettings(setPath)
	if err != nil {
		log.Fatalf("load settings: %v", err)
	}
	// first start: generate an auth token
	if set.AuthToken == "" {
		b := make([]byte, 16)
		rand.Read(b)
		set.AuthToken = hex.EncodeToString(b)
		if err := saveSettings(setPath, set); err != nil {
			log.Fatalf("save settings: %v", err)
		}
		log.Printf("generated auth token (also in %s): %s", setPath, set.AuthToken)
	} else {
		log.Printf("auth token loaded from %s", setPath)
	}

	store, err := NewJobStore(jobsPath)
	if err != nil {
		log.Fatalf("load jobs: %v", err)
	}
	srv := &Server{set: set, setPath: setPath, store: store, started: time.Now()}
	srv.engine = NewEngine(store, srv.settings, srv.davClient)
	srv.engine.Start()

	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/api/state", srv.auth(srv.handleState))
	mux.HandleFunc("/api/settings", srv.auth(srv.handleSettings))
	mux.HandleFunc("/api/presets", srv.auth(srv.handlePresets))
	mux.HandleFunc("/api/scan", srv.auth(srv.handleScan))
	mux.HandleFunc("/api/jobs", srv.auth(srv.handleJobs))
	mux.HandleFunc("/api/jobs/retry", srv.auth(srv.handleRetry))
	mux.HandleFunc("/api/jobs/clear", srv.auth(srv.handleClear))
	mux.HandleFunc("/api/queue", srv.auth(srv.handleQueue))
	mux.HandleFunc("/api/webdav/test", srv.auth(srv.handleWebDAVTest))
	mux.HandleFunc("/api/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})

	log.Printf("ffmpeg-hub listening on %s (data: %s)", set.Listen, *dataDir)
	s := &http.Server{
		Addr:              set.Listen,
		Handler:           mux,
		ReadTimeout:       0, // large base64 bodies
		WriteTimeout:      0,
		IdleTimeout:       120 * time.Second,
		ReadHeaderTimeout: 30 * time.Second,
	}
	if err := s.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func (s *Server) settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.set
}

func (s *Server) davClient() *WebDAV {
	s.mu.RLock()
	cfg := s.set.WebDAV
	s.mu.RUnlock()
	if cfg.URL == "" {
		return nil
	}
	return NewWebDAV(cfg)
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if tok != s.settings().AuthToken {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func maskSecret(v string) string {
	if v == "" {
		return ""
	}
	if len(v) <= 4 {
		return "****"
	}
	return "****" + v[len(v)-4:]
}

// masked returns settings with secrets masked for the UI.
func (s Settings) masked() map[string]any {
	return map[string]any{
		"listen":             s.Listen,
		"auth_token":         maskSecret(s.AuthToken),
		"oneapi_base":        s.OneAPIBase,
		"oneapi_token":       maskSecret(s.OneAPIToken),
		"concurrency":        s.Concurrency,
		"default_preset":     s.DefaultPreset,
		"default_output_dir": s.DefaultOut,
		"webdav": map[string]any{
			"url":  s.WebDAV.URL,
			"user": s.WebDAV.User,
			"pass": maskSecret(s.WebDAV.Pass),
		},
		"oneapi_configured": s.OneAPIBase != "" && s.OneAPIToken != "",
		"webdav_configured": s.WebDAV.URL != "",
	}
}

// unmask merges an incoming (possibly masked) settings payload over current.
func mergeSettings(cur Settings, in map[string]any) Settings {
	next := cur
	getStr := func(m map[string]any, key string) (string, bool) {
		v, ok := m[key].(string)
		return v, ok
	}
	if v, ok := getStr(in, "oneapi_base"); ok && !strings.HasPrefix(v, "****") {
		next.OneAPIBase = strings.TrimRight(v, "/")
	}
	if v, ok := getStr(in, "oneapi_token"); ok && !strings.HasPrefix(v, "****") && v != "" {
		next.OneAPIToken = v
	}
	if v, ok := getStr(in, "default_preset"); ok && v != "" {
		next.DefaultPreset = v
	}
	if v, ok := getStr(in, "default_output_dir"); ok && !strings.HasPrefix(v, "****") {
		next.DefaultOut = v
	}
	if v, ok := in["concurrency"].(float64); ok {
		n := int(v)
		if n < 1 {
			n = 1
		}
		if n > 8 {
			n = 8
		}
		next.Concurrency = n
	}
	if wd, ok := in["webdav"].(map[string]any); ok {
		if v, ok := getStr(wd, "url"); ok && !strings.HasPrefix(v, "****") {
			next.WebDAV.URL = strings.TrimRight(v, "/")
		}
		if v, ok := getStr(wd, "user"); ok && !strings.HasPrefix(v, "****") {
			next.WebDAV.User = v
		}
		if v, ok := getStr(wd, "pass"); ok && !strings.HasPrefix(v, "****") && v != "" {
			next.WebDAV.Pass = v
		}
	}
	return next
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "GET only"})
		return
	}
	jobs := s.store.All()
	sortJobs(jobs)
	st := computeStats(jobs, s.engine.RecentDone())
	writeJSON(w, 200, map[string]any{
		"settings": s.settings().masked(),
		"presets":  builtinPresets,
		"jobs":     jobs,
		"stats":    st,
		"queue": map[string]any{
			"paused":      s.engine.IsPaused(),
			"concurrency": s.settings().Concurrency,
			"running":     s.engine.runningCount.Load(),
		},
		"uptime_sec": int64(time.Since(s.started).Seconds()),
	})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, 405, map[string]string{"error": "PUT only"})
		return
	}
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.mu.Lock()
	next := mergeSettings(s.set, in)
	err := saveSettings(s.setPath, next)
	s.set = next
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	s.engine.NotifyConfig()
	writeJSON(w, 200, map[string]any{"success": true, "settings": next.masked()})
}

func (s *Server) handlePresets(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"presets": builtinPresets})
}

type scanRequest struct {
	Source    string  `json:"source"`
	Recursive bool    `json:"recursive"`
	Preset    string  `json:"preset"`
	Custom    *Params `json:"custom"`
	OutputDir string  `json:"output_dir"` // local mirror root
	WebDAVOut string  `json:"webdav_out"` // dav mirror root
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	var req scanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	params, err := resolvePreset(req.Preset, req.Custom)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	var items []ScanItem
	if strings.HasPrefix(req.Source, "dav:") {
		dav := s.davClient()
		if dav == nil {
			writeJSON(w, 400, map[string]string{"error": "webdav not configured"})
			return
		}
		items, err = scanWebDAV(dav, strings.TrimPrefix(req.Source, "dav:"), req.Recursive, req.WebDAVOut, params)
	} else {
		items, err = scanLocal(req.Source, req.Recursive, req.OutputDir, params)
	}
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "count": len(items)})
}

type enqueueRequest struct {
	Items      []ScanItem `json:"items"`
	Preset     string     `json:"preset"`
	Custom     *Params    `json:"custom"`
	PostAction string     `json:"post_action"`
	DryRun     bool       `json:"dry_run"`
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	var req enqueueRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	params, err := resolvePreset(req.Preset, req.Custom)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if req.PostAction == "" {
		req.PostAction = "keep"
	}
	// dedupe against existing pending/running jobs by source
	existing := map[string]bool{}
	for _, j := range s.store.All() {
		if j.State == StatePending || j.State == StateRunning {
			existing[j.Source] = true
		}
	}
	var added []*Job
	now := time.Now().Unix()
	for _, it := range req.Items {
		if it.Skipped || existing[it.Source] {
			continue
		}
		existing[it.Source] = true
		added = append(added, &Job{
			ID:         newJobID(),
			Source:     it.Source,
			WebDAV:     it.IsWebDAV,
			Name:       it.Name,
			Size:       it.Size,
			PresetName: req.Preset,
			Params:     params,
			OutPath:    it.OutPath,
			PostAction: req.PostAction,
			DryRun:     req.DryRun,
			State:      StatePending,
			EnqueuedAt: now,
		})
	}
	if len(added) == 0 {
		writeJSON(w, 200, map[string]any{"added": 0})
		return
	}
	s.store.Add(added...)
	s.engine.kick()
	writeJSON(w, 200, map[string]any{"added": len(added)})
}

func (s *Server) handleRetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		IDs []string `json:"ids"`
		All bool     `json:"all_errors"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	n := 0
	for _, j := range s.store.All() {
		if j.State != StateError {
			continue
		}
		if len(req.IDs) > 0 {
			found := false
			for _, id := range req.IDs {
				if id == j.ID {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		s.store.Update(j.ID, func(j *Job) {
			j.State = StatePending
			j.LastError = ""
			j.Attempts = 0
			j.StartedAt = 0
			j.FinishedAt = 0
		})
		n++
	}
	s.engine.kick()
	writeJSON(w, 200, map[string]any{"retried": n})
}

func (s *Server) handleClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		State string `json:"state"` // done | error | skipped | canceled | all
	}
	json.NewDecoder(r.Body).Decode(&req)
	s.store.mu.Lock()
	kept := s.store.jobs[:0]
	cleared := 0
	for _, j := range s.store.jobs {
		if req.State == "all" || j.State == req.State {
			cleared++
			continue
		}
		kept = append(kept, j)
	}
	s.store.jobs = kept
	s.store.byID = map[string]*Job{}
	for _, j := range s.store.jobs {
		s.store.byID[j.ID] = j
	}
	s.store.saveLocked()
	s.store.mu.Unlock()
	writeJSON(w, 200, map[string]any{"cleared": cleared})
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		Action string `json:"action"` // pause | resume | cancel_pending
	}
	json.NewDecoder(r.Body).Decode(&req)
	switch req.Action {
	case "pause":
		s.engine.Pause()
	case "resume":
		s.engine.Resume()
	case "cancel_pending":
		n := s.engine.CancelPending()
		writeJSON(w, 200, map[string]any{"canceled": n})
		return
	default:
		writeJSON(w, 400, map[string]string{"error": "unknown action"})
		return
	}
	writeJSON(w, 200, map[string]any{"paused": s.engine.IsPaused()})
}

func (s *Server) handleWebDAVTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	dav := s.davClient()
	if dav == nil {
		writeJSON(w, 400, map[string]string{"error": "webdav not configured"})
		return
	}
	if err := dav.Test(); err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
