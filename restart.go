package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v2"
)

type RestartOperation struct {
	ID         string `json:"operationId"`
	Generation uint64 `json:"generation"`
	Phase      string `json:"phase"`
	Error      string `json:"error,omitempty"`
}
type runtimeSnapshot struct {
	Version    int              `json:"version"`
	Operation  RestartOperation `json:"operation"`
	Desired    map[string]bool  `json:"desired"`
	ConfigHash string           `json:"configHash"`
}

func (s *Supervisor) configurationHash() string {
	// Hash the persisted representation: YAML normalizes nil/empty slices and
	// includes webhook/notification fields intentionally omitted from API JSON.
	data, _ := yaml.Marshal(s.programs())
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// boundedControl 由实际控制路径登记固定期限，探测请求不能延长期限。
func (s *Supervisor) boundedControl(deadline time.Time) func() {
	s.controlMu.Lock()
	s.controlDeadline = deadline
	s.controlMu.Unlock()
	return func() { s.controlMu.Lock(); s.controlDeadline = time.Time{}; s.controlMu.Unlock() }
}
func (s *Supervisor) controlWithinDeadline() bool {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	return time.Now().Before(s.controlDeadline)
}

// controlProbe 必须通过实际写操作互斥与各实例的生命周期控制路径。
func (s *Supervisor) controlProbe(ctx context.Context) error {
	if s.controlWithinDeadline() {
		return nil
	}
	if !s.opMu.TryLock() {
		if s.controlWithinDeadline() {
			return nil
		}
		return errors.New("control operation in progress")
	}
	defer s.opMu.Unlock()
	for _, p := range s.procs() {
		if err := p.Ping(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Supervisor) isDraining() bool { s.mu.RLock(); defer s.mu.RUnlock(); return s.draining }
func (s *Supervisor) rejectDraining(w http.ResponseWriter) bool {
	if !s.isDraining() {
		return false
	}
	http.Error(w, "server is draining", http.StatusServiceUnavailable)
	return true
}
func (s *Supervisor) failCleanup(err error) {
	s.mu.Lock()
	s.draining = true
	s.restart.Phase = "restart_failed"
	s.restart.Error = err.Error()
	s.mu.Unlock()
	_ = s.persistOperation()
}

func (s *Supervisor) runtimeSnapshotPath() string {
	if s.recoveryID != "" {
		// Each unclean exit starts a new snapshot so it cannot replay intents
		// belonging to processes whose cleanup was never confirmed.
		return filepath.Join(s.ConfigDir, "runtime-recovery-"+s.recoveryID+".json")
	}
	return filepath.Join(s.ConfigDir, "runtime.json")
}

// persistOperation 更新事务阶段并保留清理前保存的运行意图。
func (s *Supervisor) persistOperation() error {
	path := s.runtimeSnapshotPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var snapshot runtimeSnapshot
	if err = json.Unmarshal(data, &snapshot); err != nil {
		return err
	}
	s.mu.RLock()
	snapshot.Operation = s.restart
	s.mu.RUnlock()
	data, err = json.Marshal(snapshot)
	if err != nil {
		return err
	}
	return atomicSave(path, data)
}
func (s *Supervisor) snapshotIntent() error { return s.saveIntentOverrides(nil) }
func (s *Supervisor) saveIntentOverrides(overrides map[string]bool) error {
	desired := make(map[string]bool)
	for _, p := range s.procs() {
		desired[p.Name] = p.Desired() && p.State() != Fatal
	}
	s.mu.RLock()
	for name, value := range s.hookDesired {
		desired[name] = value
	}
	s.mu.RUnlock()
	for name, value := range overrides {
		desired[name] = value
	}
	s.mu.RLock()
	operation := s.restart
	s.mu.RUnlock()
	data, err := json.Marshal(runtimeSnapshot{Version: 1, Operation: operation, Desired: desired, ConfigHash: s.configurationHash()})
	if err != nil {
		return err
	}
	return atomicSave(s.runtimeSnapshotPath(), data)
}
func (s *Supervisor) restoreIntent() (bool, error) {
	if os.Getenv("GOPM_RECOVERY") != "1" {
		return false, nil
	}
	data, err := os.ReadFile(s.runtimeSnapshotPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, errors.New("runtime snapshot is missing")
	}
	if err != nil {
		return false, errors.New("could not read runtime snapshot")
	}
	var state runtimeSnapshot
	if err = json.Unmarshal(data, &state); err != nil {
		return false, errors.New("invalid runtime snapshot JSON")
	}
	if state.Version != 1 {
		return false, errors.New("unsupported runtime snapshot version")
	}
	if state.ConfigHash != s.configurationHash() {
		return false, errors.New("runtime intent does not match current program configuration; recovery refused")
	}
	if state.Operation.Phase == "restart_failed" {
		return false, errors.New("previous generation cleanup failed; inspect guardian state")
	}
	programs := s.procs()
	intent := make(map[string]bool, len(programs))
	for _, p := range programs {
		intent[p.Name] = state.Desired[p.Name]
	}
	s.mu.Lock()
	prior := s.restart
	s.restart = state.Operation
	s.restart.Generation++
	s.restart.Phase = "ready"
	s.mu.Unlock()
	if err := s.saveIntentOverrides(intent); err != nil {
		s.mu.Lock()
		s.restart = prior
		s.mu.Unlock()
		return false, errors.New("could not save restored runtime intent")
	}
	for _, p := range programs {
		if intent[p.Name] {
			p.Operate(StartEvent)
		}
	}
	return true, nil
}

// drain 先冻结写入口与重试，再并行等待每个实例的真实清理结果。
func (s *Supervisor) drain(parent context.Context) error {
	s.opMu.Lock()
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()
	if s.hookCancel != nil {
		s.hookCancel()
	}
	ps := s.procs()
	s.opMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	finish := s.boundedControl(deadline)
	defer finish()
	results := make(chan error, len(ps))
	for _, p := range ps {
		go func(p *Process) { results <- p.Stop(ctx) }(p)
	}
	var errs []error
	for range ps {
		select {
		case err := <-results:
			if err != nil {
				errs = append(errs, err)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	hooksDone := make(chan struct{})
	go func() { s.hooks.Wait(); close(hooksDone) }()
	select {
	case <-hooksDone:
	case <-ctx.Done():
		errs = append(errs, ctx.Err())
	}
	s.mu.RLock()
	failed := s.restart.Phase == "restart_failed"
	detail := s.restart.Error
	s.mu.RUnlock()
	if failed {
		errs = append(errs, errors.New(detail))
	}
	return errors.Join(errs...)
}
func restartAuthorized(r *http.Request) bool {
	if principal := controlIdentity(r); principal.Kind != "" {
		return principal.Admin
	}
	auth := cfg.Server.HttpAuth
	if auth.Enabled {
		user, password, ok := r.BasicAuth()
		return ok && user == auth.User && password == auth.Password
	}
	// 无鉴权配置时只允许回环管理；不能信任代理传来的转发地址。
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host).IsLoopback()
}
func (s *Supervisor) hRestart(w http.ResponseWriter, r *http.Request) {
	if !restartAuthorized(r) && !controlIdentity(r).allows("instance:operate", "") {
		http.Error(w, "instance operation access denied", http.StatusForbidden)
		return
	}
	if !guardianEnabled() {
		http.Error(w, "restart requires guardian mode", http.StatusServiceUnavailable)
		return
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if appWriteAuthorized(w, r) {
		s.restartLocked(w, nil)
	}
}

func (s *Supervisor) restartLocked(w http.ResponseWriter, listener *Configuration) {
	s.mu.Lock()
	if s.draining {
		op := s.restart
		s.mu.Unlock()
		if listener == nil && op.ID != "" && op.Phase != "restart_failed" {
			configJSON(w, http.StatusAccepted, op)
			return
		}
		configError(w, http.StatusServiceUnavailable, "server is draining")
		return
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		s.mu.Unlock()
		configError(w, http.StatusInternalServerError, "could not allocate restart operation")
		return
	}
	op := RestartOperation{ID: hex.EncodeToString(id), Generation: s.restart.Generation, Phase: "draining"}
	if listener != nil {
		plan := *listener.PendingListen
		plan.Armed = true
		plan.OperationID = op.ID
		listener.PendingListen = &plan
		if err := s.configAPI.persistSettings(*listener); err != nil {
			s.mu.Unlock()
			configError(w, http.StatusInternalServerError, "could not arm listener handoff")
			return
		}
	}
	s.restart = op
	s.draining = true
	s.mu.Unlock()
	if err := s.snapshotIntent(); err != nil {
		s.failRestartLocked(op.ID, err)
		configError(w, http.StatusInternalServerError, "could not save restart intent")
		return
	}
	configJSON(w, http.StatusAccepted, op)
	go s.finishRestart(op.ID)
}

func (s *Supervisor) finishRestart(id string) {
	fail := func(err error) {
		s.opMu.Lock()
		defer s.opMu.Unlock()
		s.failRestartLocked(id, err)
	}
	if err := s.drain(context.Background()); err != nil {
		fail(err)
		return
	}
	s.mu.Lock()
	s.restart.Phase = "handoff"
	s.mu.Unlock()
	if err := s.persistOperation(); err != nil {
		fail(err)
		return
	}
	// The intent snapshot already captures the state before draining.
	if err := workerRequestRestartOperation(id); err != nil {
		fail(err)
	}
}

func (s *Supervisor) failRestartLocked(id string, err error) {
	s.failCleanup(err)
	config := runtimeConfigSnapshot()
	if s.configAPI == nil || config.PendingListen == nil || config.PendingListen.OperationID != id {
		return
	}
	next := disarmConfigListener(config, "listener handoff failed; previous address retained")
	if err := s.configAPI.persistSettings(next); err != nil {
		next.Version = settingsVersion(config) + 1
		publishRuntimeConfig(next)
	}
}
func (s *Supervisor) hRestartStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	op := s.restart
	s.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(op)
}
