package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/navyran/gopm/internal/managedcmd"
)

const (
	maxRunningAppJobs = 4
	maxPendingAppJobs = 16
	maxAppJobOutput   = 64 << 10
	maxAppJobTimeout  = 300
	maxAppJobArgument = 1024
)

// JobSpec registers a trusted executable with fixed arguments followed by one
// positional argument for each parameter in declaration order.
type JobSpec struct {
	ID             string             `json:"id" yaml:"id"`
	Enabled        bool               `json:"enabled" yaml:"enabled"`
	Executable     string             `json:"executable" yaml:"executable"`
	Args           []string           `json:"args,omitempty" yaml:"args,omitempty"`
	Parameters     []JobParameterSpec `json:"parameters,omitempty" yaml:"parameters,omitempty"`
	Directory      string             `json:"directory,omitempty" yaml:"directory,omitempty"`
	TimeoutSeconds int                `json:"timeoutSeconds,omitempty" yaml:"timeout_seconds,omitempty"`
}

type JobParameterSpec struct {
	Name string `json:"name" yaml:"name"`
	Type string `json:"type" yaml:"type"`
}

type appPreset struct {
	ID             string             `json:"id"`
	Parameters     []JobParameterSpec `json:"parameters"`
	TimeoutSeconds int                `json:"timeoutSeconds"`
}

var appJobIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func checkJobSpecs(jobs []JobSpec) error {
	if len(jobs) > 32 {
		return errors.New("too many job presets")
	}
	seen := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		if seen[job.ID] {
			return errors.New("duplicate job preset ID")
		}
		seen[job.ID] = true
		if err := job.Check(); err != nil {
			return err
		}
	}
	return nil
}

func (j JobSpec) Check() error {
	if !appJobIdentifier.MatchString(j.ID) {
		return errors.New("invalid job preset ID")
	}
	if !filepath.IsAbs(j.Executable) || len(j.Executable) > 4096 || strings.ContainsRune(j.Executable, 0) {
		return errors.New("job executable must be an absolute file path")
	}
	if runtime.GOOS == "windows" {
		ext := filepath.Ext(j.Executable)
		if strings.EqualFold(ext, ".bat") || strings.EqualFold(ext, ".cmd") {
			return errors.New("job executable must support direct execution")
		}
	}
	if j.Directory != "" && (!filepath.IsAbs(j.Directory) || len(j.Directory) > 4096 || strings.ContainsRune(j.Directory, 0)) {
		return errors.New("job directory must be an absolute directory path")
	}
	if j.TimeoutSeconds < 0 || j.TimeoutSeconds > maxAppJobTimeout {
		return errors.New("job timeout must be between 0 and 300 seconds")
	}
	if len(j.Args) > 32 || len(j.Parameters) > 16 {
		return errors.New("too many job arguments or parameters")
	}
	for _, arg := range j.Args {
		if len(arg) > maxAppJobArgument || strings.ContainsRune(arg, 0) {
			return errors.New("invalid fixed job argument")
		}
	}
	seen := make(map[string]bool, len(j.Parameters))
	for _, p := range j.Parameters {
		if !appJobIdentifier.MatchString(p.Name) || seen[p.Name] {
			return errors.New("invalid or duplicate job parameter name")
		}
		seen[p.Name] = true
		if p.Type != "string" && p.Type != "integer" && p.Type != "boolean" {
			return errors.New("job parameter type must be string, integer, or boolean")
		}
	}
	return nil
}

func (j JobSpec) timeout() int {
	if j.TimeoutSeconds == 0 {
		return 30
	}
	return j.TimeoutSeconds
}

func (j JobSpec) arguments(parameters map[string]any) ([]string, error) {
	if len(parameters) != len(j.Parameters) {
		return nil, errors.New("parameters must match the registered preset")
	}
	args := append([]string(nil), j.Args...)
	for _, param := range j.Parameters {
		value, ok := parameters[param.Name]
		if !ok {
			return nil, errors.New("missing job parameter " + param.Name)
		}
		var argument string
		switch param.Type {
		case "string":
			argument, ok = value.(string)
			ok = ok && len(argument) <= maxAppJobArgument && !strings.HasPrefix(argument, "-") && !strings.ContainsRune(argument, 0)
		case "integer":
			var number json.Number
			number, ok = value.(json.Number)
			if ok {
				integer, err := number.Int64()
				ok = err == nil
				argument = strconv.FormatInt(integer, 10)
			}
		case "boolean":
			var boolean bool
			boolean, ok = value.(bool)
			argument = strconv.FormatBool(boolean)
		}
		if !ok {
			return nil, errors.New("invalid job parameter " + param.Name)
		}
		args = append(args, argument)
	}
	return args, nil
}

func appPlatformCapabilities() appCapabilities {
	return appCapabilities{
		Actions: []string{}, Jobs: []appPreset{}, Platform: runtime.GOOS,
		UserSwitching: runtime.GOOS != "windows" && appCanSwitchUser(),
	}
}

func appCanSwitchUser() bool { return os.Geteuid() == 0 }

func appJobIdentityAvailable(pg Program) bool {
	if pg.User == "" {
		return true
	}
	if runtime.GOOS == "windows" {
		// SetUser checks whether the requested SID matches GoPM's current token.
		return managedcmd.CommandString(pg.Command).SetUser(pg.User) == nil
	}
	return appCanSwitchUser()
}

func appEnabledPresets(pg Program) []appPreset {
	presets := make([]appPreset, 0)
	if len(pg.Jobs) == 0 || checkJobSpecs(pg.Jobs) != nil || !appJobIdentityAvailable(pg) {
		return presets
	}
	for _, spec := range pg.Jobs {
		if spec.Enabled {
			presets = append(presets, appPreset{spec.ID, append([]JobParameterSpec{}, spec.Parameters...), spec.timeout()})
		}
	}
	return presets
}

type appJobRequest struct {
	PresetID   string         `json:"presetId"`
	Parameters map[string]any `json:"parameters"`
}

func (a *appAPI) submitJob(w http.ResponseWriter, r *http.Request) {
	appID := mux.Vars(r)["id"]
	identity := controlIdentity(r)
	if !identity.allows("jobs:run", appID) {
		appAPIFail(w, http.StatusForbidden, "application access denied")
		return
	}
	var request *appJobRequest
	if err := appRequestJSON(w, r, &request, false); err != nil || request == nil || !appJobIdentifier.MatchString(request.PresetID) {
		appAPIFail(w, http.StatusBadRequest, "expected a registered presetId and parameters")
		return
	}
	if request.Parameters == nil {
		request.Parameters = map[string]any{}
	}
	key, err := appIdempotencyKey(r)
	if err != nil {
		appAPIFail(w, http.StatusBadRequest, err.Error())
		return
	}
	var requestHash string
	if key != "" {
		canonical, _ := json.Marshal(request)
		requestHash = appHash(canonical)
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
	if a.replayLocked(w, identity.ID, appID, "job", key, requestHash) {
		return
	}
	p, exists := a.s.getProcess(appID)
	if !exists {
		appAPIFail(w, http.StatusNotFound, "application not found")
		return
	}
	pg := p.configuredProgram()
	spec := appJobPreset(pg, request.PresetID)
	if spec.ID == "" {
		appAPIFail(w, http.StatusNotFound, "job preset not found")
		return
	}
	if !appJobIdentityAvailable(pg) {
		appAPIFail(w, http.StatusConflict, "configured execution identity is unavailable")
		return
	}
	args, err := spec.arguments(request.Parameters)
	if err != nil {
		appAPIFail(w, http.StatusBadRequest, err.Error())
		return
	}
	if a.s.isDraining() {
		appAPIFail(w, http.StatusServiceUnavailable, "server is draining")
		return
	}
	if len(a.jobCancel) >= maxPendingAppJobs || len(a.records) >= maxAppRecords {
		appAPIFail(w, http.StatusTooManyRequests, "job capacity reached")
		return
	}
	record, err := a.newRecordLocked(identity.ID, appID, "job", request.PresetID, key, requestHash)
	if err != nil {
		appAPIFail(w, http.StatusServiceUnavailable, "could not save job")
		return
	}
	parent := a.s.hookCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	a.jobCancel[record.ID] = cancel
	go a.runJob(ctx, record.ID, p, spec, args, pg.User)
	appAccepted(w, record)
}

func appJobPreset(pg Program, id string) JobSpec {
	if checkJobSpecs(pg.Jobs) == nil {
		for _, candidate := range pg.Jobs {
			if candidate.Enabled && candidate.ID == id {
				return candidate
			}
		}
	}
	return JobSpec{}
}

func (a *appAPI) runJob(ctx context.Context, id string, p *Process, spec JobSpec, args []string, username string) {
	defer func() {
		a.mu.Lock()
		a.jobCancel[id]()
		delete(a.jobCancel, id)
		a.mu.Unlock()
	}()
	select {
	case a.jobSlots <- struct{}{}:
		defer func() { <-a.jobSlots }()
	case <-ctx.Done():
		a.finishJob(ctx, id, appJobResult{})
		return
	}
	// Register all active jobs under the same barrier used by drain before it
	// cancels hookCtx and waits for owned containers.
	a.s.opMu.Lock()
	appID := p.Name
	current, exists := a.s.getProcess(appID)
	if a.s.isDraining() || ctx.Err() != nil || !exists || current != p {
		a.s.opMu.Unlock()
		a.finishJob(ctx, id, appJobResult{status: "interrupted", detail: "application registration is unavailable"})
		return
	}
	pg := p.configuredProgram()
	if pg.User != username || !reflect.DeepEqual(spec, appJobPreset(pg, spec.ID)) {
		a.s.opMu.Unlock()
		a.finishJob(ctx, id, appJobResult{status: "interrupted", detail: "job preset changed before execution"})
		return
	}
	secrets, err := a.s.logSecretsLocked(p)
	if err != nil {
		a.s.opMu.Unlock()
		a.finishJob(ctx, id, appJobResult{status: "failed", detail: "could not redact job output"})
		return
	}
	a.s.hooks.Add(1)
	a.s.opMu.Unlock()
	defer a.s.hooks.Done()
	a.mu.Lock()
	started := a.beginRecordLocked(id)
	a.mu.Unlock()
	if !started {
		return
	}
	deadline, stop := context.WithTimeout(ctx, time.Duration(spec.timeout())*time.Second)
	defer stop()
	result := a.executeJob(deadline, spec, args, username)
	result.output = appRedactLog(result.output, 0, len(result.output), false, result.truncated, secrets)
	a.finishJob(ctx, id, result)
}

type appJobResult struct {
	status    string
	detail    string
	exitCode  *int
	output    []byte
	truncated bool
}

func (a *appAPI) finishJob(ctx context.Context, id string, result appJobResult) {
	a.mu.Lock()
	defer a.mu.Unlock()
	record := a.records[id]
	if errors.Is(ctx.Err(), context.Canceled) && (result.status == "" || result.status == "interrupted" || result.status == "canceled") {
		result.status, result.detail = "interrupted", "server drained before job completed"
		if record.CancelRequested {
			result.status, result.detail = "canceled", "job canceled"
		}
	}
	record.ExitCode = result.exitCode
	record.Output, record.OutputTruncated = result.output, result.truncated
	if record.StartedAt != nil {
		record.OutputURL = "/api/v1/jobs/" + id + "/output"
	}
	a.finishRecordLocked(record, result.status, result.detail)
}

func (a *appAPI) executeJob(ctx context.Context, spec JobSpec, args []string, username string) appJobResult {
	cmd := managedcmd.CommandArgv(spec.Executable, args...)
	cmd.Dir = spec.Directory
	if cmd.Dir == "" {
		cmd.Dir = a.s.ConfigDir
	}
	if username != "" {
		if err := cmd.SetUser(username); err != nil {
			return appJobResult{status: "failed", detail: "could not set job execution identity"}
		}
	}
	output := &boundedAppOutput{}
	cmd.Stdout, cmd.Stderr = output, output
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return appJobResult{status: "timed_out", detail: "job execution deadline exceeded"}
	}
	if ctx.Err() != nil {
		return appJobResult{status: "canceled"}
	}
	if err := cmd.Start(); err != nil {
		return appJobResult{status: "failed", detail: "could not start job executable"}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	var ctxErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		ctxErr = ctx.Err()
	}
	result := appJobResult{status: "succeeded"}
	if err := cmd.Stop(0); err != nil {
		a.s.failCleanup(err)
		result.status, result.detail = "failed", "could not clean up the owned job process"
	} else {
		if ctxErr != nil {
			waitErr = <-done
		}
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			result.status, result.detail = "timed_out", "job execution deadline exceeded"
		} else if ctxErr != nil {
			result.status = "canceled"
		} else if waitErr != nil {
			result.status, result.detail = "failed", "job exited unsuccessfully"
		}
		var exit *exec.ExitError
		if waitErr == nil || errors.As(waitErr, &exit) {
			code := cmd.ProcessState.ExitCode()
			result.exitCode = &code
		}
	}
	output.mu.Lock()
	result.output, result.truncated = bytes.Clone(output.data), output.truncated
	output.mu.Unlock()
	return result
}

type boundedAppOutput struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

func (o *boundedAppOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := min(len(p), maxAppJobOutput-len(o.data))
	o.data = append(o.data, p[:n]...)
	o.truncated = o.truncated || n < len(p)
	return len(p), nil
}

func (a *appAPI) authorizedJobLocked(w http.ResponseWriter, r *http.Request) (appExecutionRecord, bool) {
	record, ok := a.records[mux.Vars(r)["id"]]
	if !ok || record.PresetID == "" || record.expired(time.Now()) {
		appAPIFail(w, http.StatusNotFound, "job not found")
		return appExecutionRecord{}, false
	}
	identity := controlIdentity(r)
	if !identity.allows("jobs:run", record.AppID) || (!identity.Admin && identity.ID != record.Owner) {
		appAPIFail(w, http.StatusForbidden, "job access denied")
		return appExecutionRecord{}, false
	}
	return record, true
}

func (a *appAPI) getJob(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	record, ok := a.authorizedJobLocked(w, r)
	a.mu.Unlock()
	if ok {
		appAPIJSON(w, http.StatusOK, record.appExecution)
	}
}

func (a *appAPI) cancelJob(w http.ResponseWriter, r *http.Request) {
	if err := appEmptyRequest(w, r); err != nil {
		appAPIFail(w, http.StatusBadRequest, err.Error())
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !appWriteAuthorized(w, r) {
		return
	}
	record, ok := a.authorizedJobLocked(w, r)
	if !ok {
		return
	}
	if record.terminal() {
		appAPIJSON(w, http.StatusOK, record.appExecution)
		return
	}
	if !record.CancelRequested {
		record.CancelRequested = true
		if err := a.saveRecord(record); err != nil {
			appAPIFail(w, http.StatusServiceUnavailable, "could not save cancellation request")
			return
		}
		a.jobCancel[record.ID]()
	}
	appAccepted(w, record)
}

func (a *appAPI) getJobOutput(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	record, ok := a.authorizedJobLocked(w, r)
	a.mu.Unlock()
	if !ok {
		return
	}
	if record.OutputURL == "" {
		appAPIFail(w, http.StatusNotFound, "job output not available")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="job-%s.log"`, record.ID))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(record.Output)
}
