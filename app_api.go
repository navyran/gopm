package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/axgle/mahonia"
	"github.com/axgle/pinyin"
	"github.com/gorilla/mux"
	"github.com/kennygrant/sanitize"
	"github.com/navyran/gopm/internal/log"
	"github.com/navyran/gopm/internal/managedcmd"
)

const (
	maxAppActions  = 32
	maxAppRecords  = 1024
	appRecordTTL   = 24 * time.Hour
	appStartupWait = 5 * time.Second
	maxAppLogBytes = 128 << 10
)

type appAPI struct {
	s           *Supervisor
	dir         string
	mu          sync.Mutex
	records     map[string]appExecutionRecord
	actions     map[string][]queuedAppAction
	actionCount int
	jobSlots    chan struct{}
	jobCancel   map[string]context.CancelFunc
	logStreams  chan struct{}
}

type appExecution struct {
	ID               string     `json:"id"`
	AppID            string     `json:"appId"`
	Action           string     `json:"action"`
	PresetID         string     `json:"presetId,omitempty"`
	Status           string     `json:"status"`
	Error            string     `json:"error,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	StartedAt        *time.Time `json:"startedAt,omitempty"`
	FinishedAt       *time.Time `json:"finishedAt,omitempty"`
	DurationMS       *int64     `json:"durationMs,omitempty"`
	ExitCode         *int       `json:"exitCode,omitempty"`
	CancelRequested  bool       `json:"cancelRequested,omitempty"`
	OutputURL        string     `json:"outputUrl,omitempty"`
	OutputTruncated  bool       `json:"outputTruncated,omitempty"`
	PersistenceError string     `json:"persistenceError,omitempty"`
}

type appExecutionRecord struct {
	appExecution
	Owner       string `json:"owner"`
	Idempotency string `json:"idempotency,omitempty"`
	RequestHash string `json:"requestHash,omitempty"`
	Output      []byte `json:"output,omitempty"`
}

func (r appExecutionRecord) terminal() bool { return r.FinishedAt != nil }

func (r appExecutionRecord) expired(now time.Time) bool {
	return r.terminal() && now.Sub(*r.FinishedAt) >= appRecordTTL
}

func (r *appExecutionRecord) finish(status, detail string) {
	now := time.Now().UTC()
	r.Status, r.Error, r.FinishedAt = status, detail, &now
	if r.StartedAt != nil {
		ms := now.Sub(*r.StartedAt).Milliseconds()
		r.DurationMS = &ms
	}
}

func registerAppAPI(r *mux.Router, s *Supervisor) error {
	a := &appAPI{
		s: s, dir: filepath.Join(s.ConfigDir, "app-executions"),
		records:    make(map[string]appExecutionRecord),
		actions:    make(map[string][]queuedAppAction),
		jobSlots:   make(chan struct{}, maxRunningAppJobs),
		jobCancel:  make(map[string]context.CancelFunc),
		logStreams: make(chan struct{}, 16),
	}
	if err := a.loadRecords(); err != nil {
		return fmt.Errorf("load application execution records: %w", err)
	}
	r.HandleFunc("/api/v1/apps", a.listApps).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/apps/{id}", a.getApp).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/apps/{id}/actions/{action}", a.submitAction).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/operations/{id}", a.getOperation).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/apps/{id}/logs", a.getLogs).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/apps/{id}/jobs", a.submitJob).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/jobs/{id}", a.getJob).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/jobs/{id}/cancel", a.cancelJob).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/jobs/{id}/output", a.getJobOutput).Methods(http.MethodGet)
	return nil
}

func appAPIJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func appAPIFail(w http.ResponseWriter, status int, message string) {
	appAPIJSON(w, status, map[string]string{"error": message})
}

func appRequestJSON(w http.ResponseWriter, r *http.Request, target any, optional bool) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(target); err != nil {
		if optional && errors.Is(err, io.EOF) {
			return nil
		}
		return errors.New("invalid JSON request")
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected a single JSON object")
	}
	return nil
}

func appWriteAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if expires := controlIdentity(r).Expires; !expires.IsZero() && !time.Now().Before(expires) {
		appAPIFail(w, http.StatusUnauthorized, "authentication expired")
		return false
	}
	if r.Context().Err() != nil {
		appAPIFail(w, http.StatusRequestTimeout, "request canceled")
		return false
	}
	return true
}

func appEmptyRequest(w http.ResponseWriter, r *http.Request) error {
	body := &struct{}{}
	if err := appRequestJSON(w, r, &body, true); err != nil {
		return err
	}
	if body == nil {
		return errors.New("expected an empty JSON object")
	}
	return nil
}

func (a *appAPI) loadRecords() error {
	entries, err := os.ReadDir(a.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !appRecordID(id) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 128<<10 || len(a.records) >= maxAppRecords {
			return errors.New("invalid application execution store")
		}
		data, err := os.ReadFile(a.recordPath(id))
		if err != nil {
			return err
		}
		var record appExecutionRecord
		if err := json.Unmarshal(data, &record); err != nil || record.ID != id || record.AppID == "" || record.CreatedAt.IsZero() {
			return fmt.Errorf("invalid application execution record %s", id)
		}
		if !record.terminal() {
			record.finish("interrupted", "server restarted before execution completed")
			if err := a.saveRecord(record); err != nil {
				return err
			}
		}
		a.records[id] = record
	}
	return a.pruneRecordsLocked()
}

func appRecordID(id string) bool {
	if len(id) != 32 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (a *appAPI) recordPath(id string) string { return filepath.Join(a.dir, id+".json") }

func (a *appAPI) saveRecord(record appExecutionRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := atomicSave(a.recordPath(record.ID), data); err != nil {
		return err
	}
	a.records[record.ID] = record
	return nil
}

func (a *appAPI) pruneRecordsLocked() error {
	now := time.Now()
	for id, record := range a.records {
		if record.expired(now) {
			if err := os.Remove(a.recordPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			delete(a.records, id)
		}
	}
	return nil
}

func (a *appAPI) newRecordLocked(owner, appID, action, preset, key, requestHash string) (appExecutionRecord, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return appExecutionRecord{}, err
	}
	record := appExecutionRecord{
		appExecution: appExecution{ID: hex.EncodeToString(id[:]), AppID: appID, Action: action, PresetID: preset,
			Status: "queued", CreatedAt: time.Now().UTC()},
		Owner: owner, Idempotency: key, RequestHash: requestHash,
	}
	return record, a.saveRecord(record)
}

func appIdempotencyKey(r *http.Request) (string, error) {
	values := r.Header.Values("Idempotency-Key")
	if len(values) == 0 {
		return "", nil
	}
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 128 || strings.ContainsFunc(values[0], func(r rune) bool { return r < 33 || r > 126 }) {
		return "", errors.New("invalid Idempotency-Key")
	}
	return appHash([]byte(values[0])), nil
}

func appHash(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func (a *appAPI) replayLocked(w http.ResponseWriter, owner, app, action, key, requestHash string) bool {
	if key == "" {
		return false
	}
	for _, record := range a.records {
		if record.Owner == owner && record.AppID == app && record.Action == action && record.Idempotency == key {
			if record.RequestHash != requestHash {
				appAPIFail(w, http.StatusConflict, "idempotency key was used with different parameters")
			} else {
				appAccepted(w, record)
			}
			return true
		}
	}
	return false
}

func appAccepted(w http.ResponseWriter, record appExecutionRecord) {
	resource := "operations"
	if record.PresetID != "" {
		resource = "jobs"
	}
	w.Header().Set("Location", "/api/v1/"+resource+"/"+record.ID)
	appAPIJSON(w, http.StatusAccepted, record.appExecution)
}

func (a *appAPI) failRecordLocked(record appExecutionRecord, err error) {
	log.Errorf("could not persist execution record %s: %v", record.ID, err)
	record.PersistenceError = "execution result could not be saved"
	a.records[record.ID] = record
}

func (a *appAPI) beginRecordLocked(id string) bool {
	record := a.records[id]
	now := time.Now().UTC()
	record.Status, record.StartedAt = "running", &now
	if err := a.saveRecord(record); err != nil {
		record.finish("failed", "could not save running status")
		a.failRecordLocked(record, err)
		return false
	}
	return true
}

func (a *appAPI) finishRecordLocked(record appExecutionRecord, state, detail string) {
	record.finish(state, detail)
	if err := a.saveRecord(record); err != nil {
		a.failRecordLocked(record, err)
	}
}

type appStatus struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Status         string          `json:"status"`
	DesiredState   string          `json:"desiredState"`
	SavedVersion   uint64          `json:"savedVersion"`
	AppliedVersion uint64          `json:"appliedVersion"`
	Capabilities   appCapabilities `json:"capabilities"`
}

type appCapabilities struct {
	Actions        []string    `json:"actions"`
	HistoricalLogs bool        `json:"historicalLogs"`
	LogStream      bool        `json:"logStream"`
	Desktop        bool        `json:"desktop"`
	ServiceControl bool        `json:"serviceControl"`
	UserSwitching  bool        `json:"userSwitching"`
	Platform       string      `json:"platform"`
	Jobs           []appPreset `json:"jobs"`
}

func (a *appAPI) status(r *http.Request, p *Process) appStatus {
	identity := controlIdentity(r)
	p.mu.Lock()
	status, desired := p.Status, p.desired
	p.mu.Unlock()
	pg := p.configuredProgram()
	a.s.mu.RLock()
	if hookDesired, busy := a.s.hookDesired[pg.Name]; busy {
		desired = hookDesired
	}
	a.s.mu.RUnlock()
	name := pg.DisplayName
	if name == "" {
		name = pg.Name
	}
	result := appStatus{ID: pg.Name, Name: name, Status: status, DesiredState: "stopped", Capabilities: appPlatformCapabilities()}
	if desired {
		result.DesiredState = "running"
	}
	result.SavedVersion, result.AppliedVersion = a.s.appConfigVersions(pg.Name)
	if identity.allows("apps:operate", pg.Name) {
		result.Capabilities.Actions = []string{"stop"}
		if pg.User == "" || managedcmd.CommandString(pg.Command).SetUser(pg.User) == nil {
			result.Capabilities.Actions = []string{"start", "stop", "restart"}
		}
	}
	if identity.allows("logs:read", pg.Name) {
		_, result.Capabilities.HistoricalLogs = a.logDirectory(pg.Name)
		_, err := a.s.logSecrets(p)
		result.Capabilities.HistoricalLogs = result.Capabilities.HistoricalLogs && err == nil
		result.Capabilities.LogStream = result.Capabilities.HistoricalLogs
	}
	if identity.allows("jobs:run", pg.Name) {
		result.Capabilities.Jobs = appEnabledPresets(pg)
	}
	return result
}

func (a *appAPI) listApps(w http.ResponseWriter, r *http.Request) {
	identity := controlIdentity(r)
	if !identity.allows("apps:read", "") {
		appAPIFail(w, http.StatusForbidden, "application access denied")
		return
	}
	apps := make([]appStatus, 0)
	for _, p := range a.s.procs() {
		if p != nil && identity.allows("apps:read", p.Name) {
			apps = append(apps, a.status(r, p))
		}
	}
	appAPIJSON(w, http.StatusOK, apps)
}

func (a *appAPI) getApp(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if !controlIdentity(r).allows("apps:read", id) {
		appAPIFail(w, http.StatusForbidden, "application access denied")
		return
	}
	p, ok := a.s.getProcess(id)
	if !ok {
		appAPIFail(w, http.StatusNotFound, "application not found")
		return
	}
	appAPIJSON(w, http.StatusOK, a.status(r, p))
}

type queuedAppAction struct {
	id      string
	process *Process
}

func (a *appAPI) submitAction(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	appID, action := vars["id"], vars["action"]
	identity := controlIdentity(r)
	if !identity.allows("apps:operate", appID) {
		appAPIFail(w, http.StatusForbidden, "application access denied")
		return
	}
	if action != "start" && action != "stop" && action != "restart" {
		appAPIFail(w, http.StatusNotFound, "action not found")
		return
	}
	if err := appEmptyRequest(w, r); err != nil {
		appAPIFail(w, http.StatusBadRequest, err.Error())
		return
	}
	key, err := appIdempotencyKey(r)
	if err != nil {
		appAPIFail(w, http.StatusBadRequest, err.Error())
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !appWriteAuthorized(w, r) {
		return
	}
	if err := a.pruneRecordsLocked(); err != nil {
		appAPIFail(w, http.StatusServiceUnavailable, "could not maintain execution records")
		return
	}
	if a.replayLocked(w, identity.ID, appID, action, key, "") {
		return
	}
	p, ok := a.s.getProcess(appID)
	if !ok {
		appAPIFail(w, http.StatusNotFound, "application not found")
		return
	}
	if a.s.isDraining() {
		appAPIFail(w, http.StatusServiceUnavailable, "server is draining")
		return
	}
	if a.actionCount >= maxAppActions || len(a.records) >= maxAppRecords {
		appAPIFail(w, http.StatusTooManyRequests, "application operation capacity reached")
		return
	}
	record, err := a.newRecordLocked(identity.ID, appID, action, "", key, "")
	if err != nil {
		appAPIFail(w, http.StatusServiceUnavailable, "could not save operation")
		return
	}
	_, exists := a.actions[appID]
	a.actions[appID] = append(a.actions[appID], queuedAppAction{id: record.ID, process: p})
	a.actionCount++
	if !exists {
		go a.runActions(appID)
	}
	appAccepted(w, record)
}

func (a *appAPI) runActions(appID string) {
	for {
		a.mu.Lock()
		queue := a.actions[appID]
		if len(queue) == 0 {
			delete(a.actions, appID)
			a.mu.Unlock()
			return
		}
		item := queue[0]
		a.actions[appID] = queue[1:]
		a.mu.Unlock()

		a.s.opMu.Lock()
		a.mu.Lock()
		started := a.beginRecordLocked(item.id)
		record := a.records[item.id]
		a.mu.Unlock()
		if started {
			state, detail := a.executeActionLocked(record, item.process)
			a.mu.Lock()
			a.finishRecordLocked(record, state, detail)
			a.mu.Unlock()
		}
		a.s.opMu.Unlock()

		a.mu.Lock()
		a.actionCount--
		a.mu.Unlock()
	}
}

func (a *appAPI) executeActionLocked(record appExecutionRecord, p *Process) (string, string) {
	s := a.s
	if s.isDraining() {
		return "interrupted", "server is draining"
	}
	if current, ok := s.getProcess(record.AppID); !ok || current != p {
		return "failed", "application registration changed before execution"
	}
	if record.Action != "stop" && s.programHookBusy(record.AppID) {
		return "failed", "application webhook is running"
	}
	running := record.Action != "stop"
	if err := s.saveIntentOverrides(map[string]bool{record.AppID: running}); err != nil {
		if running {
			return "failed", "could not save running intent"
		}
		return "failed", "could not save stopped intent"
	}
	if !running {
		s.mu.Lock()
		if _, busy := s.hookDesired[record.AppID]; busy {
			s.hookDesired[record.AppID] = false
		}
		s.mu.Unlock()
	}
	if record.Action != "start" {
		if err := s.stopAndWait(record.AppID); err != nil {
			return "failed", "application did not stop before the cleanup deadline"
		}
		if record.Action == "stop" {
			return "succeeded", ""
		}
	}
	p.Operate(StartEvent)
	deadline := time.Now().Add(appStartupWait)
	finish := s.boundedControl(deadline)
	defer finish()
	for {
		if p.State() == Running && p.PID() > 0 && p.Desired() {
			return "succeeded", ""
		}
		if !p.Desired() || p.State() == Fatal {
			return "failed", "application exited or could not start"
		}
		if !time.Now().Before(deadline) {
			return "failed", "application startup was not confirmed before the deadline"
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (a *appAPI) getOperation(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	a.mu.Lock()
	record, ok := a.records[id]
	a.mu.Unlock()
	if !ok || record.PresetID != "" || record.expired(time.Now()) {
		appAPIFail(w, http.StatusNotFound, "operation not found")
		return
	}
	if !controlIdentity(r).allows("apps:operate", record.AppID) {
		appAPIFail(w, http.StatusForbidden, "operation access denied")
		return
	}
	appAPIJSON(w, http.StatusOK, record.appExecution)
}

var appArchiveName = regexp.MustCompile(`^output-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.\d{3}\.log$`)
var errAppLogCursor = errors.New("log cursor expired or file rotated, restart pagination")
var appLogCursorKey = func() [32]byte {
	var key [32]byte
	_, _ = rand.Read(key[:])
	return key
}()

type appLogCursor struct {
	File   string `json:"f"`
	Offset int64  `json:"o"`
	Anchor string `json:"a,omitempty"`
}

type appLogPage struct {
	Data       string `json:"data"`
	DataBase64 string `json:"dataBase64,omitempty"`
	BytesRead  int    `json:"bytesRead"`
	NextCursor string `json:"nextCursor,omitempty"`
	HasMore    bool   `json:"hasMore"`
	cursor     appLogCursor
}

func (a *appAPI) logDirectory(id string) (string, bool) {
	dir := sanitize.Name(pinyin.Convert(id))
	if dir == "" || dir == "." || dir == ".." || !filepath.IsLocal(dir) || filepath.Base(dir) != dir {
		return "", false
	}
	for _, pg := range a.s.programs() {
		if pg.Name != id && strings.EqualFold(sanitize.Name(pinyin.Convert(pg.Name)), dir) {
			return "", false
		}
	}
	return dir, true
}

func (a *appAPI) getLogs(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if !controlIdentity(r).allows("logs:read", id) {
		appAPIFail(w, http.StatusForbidden, "application access denied")
		return
	}
	p, ok := a.s.getProcess(id)
	if !ok {
		appAPIFail(w, http.StatusNotFound, "application not found")
		return
	}
	dir, ok := a.logDirectory(id)
	if !ok {
		appAPIFail(w, http.StatusConflict, "application log directory is ambiguous")
		return
	}
	limit := 16 << 10
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		if limit, err = strconv.Atoi(raw); err != nil || limit < 1 || limit > maxAppLogBytes {
			appAPIFail(w, http.StatusBadRequest, "invalid log byte limit")
			return
		}
	}
	var cursor appLogCursor
	stream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	raw := r.URL.Query().Get("cursor")
	if raw == "" && stream {
		raw = r.Header.Get("Last-Event-ID")
	}
	if raw != "" {
		if len(raw) > 512 {
			appAPIFail(w, http.StatusBadRequest, "invalid log cursor")
			return
		}
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.Offset < 0 || (cursor.File != "output.log" && !appArchiveName.MatchString(cursor.File)) {
			appAPIFail(w, http.StatusBadRequest, "invalid log cursor")
			return
		}
	}
	secrets, err := a.s.logSecrets(p)
	if err != nil {
		appAPIFail(w, http.StatusServiceUnavailable, "could not redact application logs")
		return
	}
	page, err := readAppLogPage(dir, cursor, limit, secrets)
	if errors.Is(err, errAppLogCursor) {
		appAPIFail(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		appAPIFail(w, http.StatusServiceUnavailable, "could not read application logs")
		return
	}
	if stream {
		a.streamLogs(w, r, p, dir, cursor, limit, page)
		return
	}
	appAPIJSON(w, http.StatusOK, page)
}

func (a *appAPI) streamLogs(w http.ResponseWriter, r *http.Request, p *Process, dir string, cursor appLogCursor, limit int, page appLogPage) {
	select {
	case a.logStreams <- struct{}{}:
		defer func() { <-a.logStreams }()
	default:
		appAPIFail(w, http.StatusTooManyRequests, "application log stream capacity reached")
		return
	}
	response := http.NewResponseController(w)
	send := func(event string) bool {
		if r.Context().Err() != nil {
			return false
		}
		_ = response.SetWriteDeadline(time.Now().Add(3 * time.Second))
		_, err := io.WriteString(w, event)
		return err == nil && response.Flush() == nil
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	if !send(": connected\n\n") {
		return
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if page.NextCursor != "" {
			cursor = page.cursor
		}
		if page.BytesRead != 0 {
			data, _ := json.Marshal(page)
			if !send("id: " + page.NextCursor + "\ndata: " + string(data) + "\n\n") {
				return
			}
		} else if !send(": keepalive\n\n") {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
		if current, exists := a.s.getProcess(p.Name); !exists || current != p {
			return
		}
		if _, ok := a.logDirectory(p.Name); !ok {
			return
		}
		secrets, err := a.s.logSecrets(p)
		if err == nil {
			page, err = readAppLogPage(dir, cursor, limit, secrets)
		}
		if err != nil {
			send("event: reset\ndata: {\"error\":\"log data changed, restart pagination\"}\n\n")
			return
		}
	}
}

const (
	maxLogSecretBytes        = 4 << 10
	maxEncodedLogSecretBytes = 2 * maxLogSecretBytes // GB18030 can use four bytes for a two-byte UTF-8 rune.
)

func (s *Supervisor) logSecrets(p *Process) ([][]byte, error) {
	s.opMu.Lock()
	secrets, err := s.logSecretsLocked(p)
	s.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	return withEncodedLogSecrets(secrets), nil
}

func withEncodedLogSecrets(secrets [][]byte) [][]byte {
	seen := make(map[string]bool, len(secrets))
	for _, secret := range secrets {
		seen[string(secret)] = true
	}
	for _, secret := range secrets {
		if bytes.IndexFunc(secret, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 || !utf8.Valid(secret) {
			continue
		}
		for _, charset := range []string{"GBK", "GB18030"} {
			encoder := mahonia.NewEncoder(charset)
			encoded := make([]byte, 0, len(secret))
			var runeBytes [4]byte
			for _, r := range string(secret) {
				if charset == "GBK" && r == '€' {
					encoded = append(encoded, 0x80) // Windows CP936 euro sign.
					continue
				}
				n, status := encoder(runeBytes[:], r)
				if status != mahonia.SUCCESS {
					encoded = nil
					break
				}
				encoded = append(encoded, runeBytes[:n]...)
			}
			if key := string(encoded); key != "" && !seen[key] {
				seen[key] = true
				secrets = append(secrets, encoded)
			}
		}
	}
	return secrets
}

func (s *Supervisor) logSecretsLocked(p *Process) ([][]byte, error) {
	programs := []Program{p.configuredProgram()}
	if s.configAPI != nil {
		for _, revision := range s.configAPI.records[p.Name].History {
			if revision.Program != nil {
				programs = append(programs, *revision.Program)
			}
		}
	}
	config := runtimeConfigSnapshot()
	values := []string{config.Server.HttpAuth.Password}
	addNotifications := func(n Notifications) {
		values = append(values, n.Pushover.ApiKey)
		for _, group := range n.Dingtalk.Groups {
			values = append(values, group.Secret)
		}
	}
	addNotifications(config.Notifications)
	for _, pg := range programs {
		values = append(values, pg.WebHook.Github.Secret, pg.WebHook.Key)
		addNotifications(pg.Notifications)
		for _, entry := range pg.Environ {
			if _, value, ok := strings.Cut(entry, "="); ok {
				values = append(values, value)
			}
		}
	}
	var secrets [][]byte
	seen := make(map[string]bool)
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		if len(value) > maxLogSecretBytes || len(secrets) == 128 {
			return nil, errors.New("application log redaction limit exceeded")
		}
		seen[value] = true
		secrets = append(secrets, []byte(value))
	}
	return secrets, nil
}

func readAppLogPage(dir string, cursor appLogCursor, limit int, secrets [][]byte) (appLogPage, error) {
	var page appLogPage
	logRoot, err := os.OpenRoot(filepath.Join(defaultGopmDir, "log"))
	if errors.Is(err, os.ErrNotExist) && cursor.File == "" {
		return page, nil
	}
	if err != nil {
		return page, err
	}
	defer logRoot.Close()
	info, err := logRoot.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if cursor.File != "" {
			return page, errAppLogCursor
		}
		return page, nil
	}
	if err != nil || !info.IsDir() {
		return page, errors.New("invalid application log directory")
	}
	root, err := logRoot.OpenRoot(dir)
	if err != nil {
		return page, err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return page, errors.New("application log directory changed")
	}
	directory, err := root.Open(".")
	if err != nil {
		return page, err
	}
	defer directory.Close()
	const maxEntries = 10256 // accommodates the configured 10,000 archive limit
	entries, err := directory.ReadDir(maxEntries)
	if err != nil && !errors.Is(err, io.EOF) {
		return page, err
	}
	if len(entries) == maxEntries {
		return page, errors.New("application log directory exceeds entry limit")
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Type().IsRegular() && (entry.Name() == "output.log" || appArchiveName.MatchString(entry.Name())) {
			files = append(files, entry.Name())
		}
	}
	// Archive names sort chronologically and before output.log.
	slices.Sort(files)
	start := 0
	if cursor.File != "" {
		start = slices.Index(files, cursor.File)
		if start < 0 {
			return page, errAppLogCursor
		}
	}
	var data bytes.Buffer
	for index := start; index < len(files); index++ {
		name := files[index]
		if name != cursor.File {
			cursor = appLogCursor{File: name}
		}
		chunk, size, next, err := readAppLogFile(root, cursor, limit-data.Len(), secrets)
		if err != nil {
			return page, err
		}
		data.Write(chunk)
		cursor = next
		page.HasMore = cursor.Offset < size || index+1 < len(files)
		if data.Len() == limit || index-start == 31 {
			break
		}
	}
	if cursor.File != "" {
		encoded, _ := json.Marshal(cursor)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(encoded)
	}
	page.Data, page.BytesRead, page.cursor = data.String(), data.Len(), cursor
	if !utf8.Valid(data.Bytes()) {
		page.DataBase64 = base64.StdEncoding.EncodeToString(data.Bytes())
	}
	return page, nil
}

func readAppLogFile(root *os.Root, cursor appLogCursor, limit int, secrets [][]byte) ([]byte, int64, appLogCursor, error) {
	before, err := root.Lstat(cursor.File)
	if err != nil || !before.Mode().IsRegular() {
		return nil, 0, cursor, errAppLogCursor
	}
	file, err := root.Open(cursor.File)
	if err != nil {
		return nil, 0, cursor, errAppLogCursor
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(before, info) || cursor.Offset > info.Size() {
		return nil, 0, cursor, errAppLogCursor
	}
	anchor := func(offset int64) (string, error) {
		if offset == 0 {
			return "", nil
		}
		// Anchor the preceding bytes so truncation and replacement invalidate a cursor.
		start := max(0, offset-64)
		prefix := make([]byte, offset-start)
		_, err := file.ReadAt(prefix, start)
		mac := hmac.New(sha256.New, appLogCursorKey[:])
		fmt.Fprintf(mac, "%s:%s:%d:", root.Name(), cursor.File, offset)
		mac.Write(prefix)
		return hex.EncodeToString(mac.Sum(nil)), err
	}
	previous, err := anchor(cursor.Offset)
	if err != nil || previous != cursor.Anchor {
		return nil, 0, cursor, errAppLogCursor
	}
	length := min(int64(limit), info.Size()-cursor.Offset)
	chunk, err := appReadRedactedLog(file, cursor.Offset, length, info.Size(), secrets)
	if err != nil {
		return nil, 0, cursor, errAppLogCursor
	}
	cursor.Offset += int64(len(chunk))
	cursor.Anchor, err = anchor(cursor.Offset)
	return chunk, info.Size(), cursor, err
}

func appReadRedactedLog(file *os.File, offset, length, size int64, secrets [][]byte) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	var overlap int64
	for _, secret := range secrets {
		overlap = max(overlap, int64(len(secret)-1))
	}
	start := max(0, offset-overlap)
	end := min(size, offset+length+overlap)
	data := make([]byte, end-start)
	if _, err := file.ReadAt(data, start); err != nil {
		return nil, err
	}
	low, high := int(offset-start), int(offset-start+length)
	return appRedactLog(data, low, high, start == 0, end == size, secrets), nil
}

// Preserve byte offsets so pagination and split log messages keep their positions.
func appRedactLog(data []byte, low, high int, headTruncated, tailIncomplete bool, secrets [][]byte) []byte {
	result := bytes.Clone(data[low:high])
	mask := func(from, to int) {
		for i := max(from, low); i < min(to, high); i++ {
			result[i-low] = '*'
		}
	}
	for _, secret := range secrets {
		for position := 0; position < high; {
			index := bytes.Index(data[position:], secret)
			if index < 0 {
				break
			}
			match := position + index
			position = match + 1
			mask(match, match+len(secret))
		}
		if headTruncated {
			for n := min(len(secret)-1, len(data)); n > low; n-- {
				if bytes.HasPrefix(data, secret[len(secret)-n:]) {
					mask(0, n)
					break
				}
			}
		}
		if tailIncomplete {
			// An append can finish a secret that currently ends at EOF.
			for n := min(len(secret)-1, len(data)); n > 0; n-- {
				if bytes.HasSuffix(data, secret[:n]) {
					mask(len(data)-n, len(data))
					break
				}
			}
		}
	}
	return result
}
