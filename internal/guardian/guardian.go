// Package guardian supervises a worker through authenticated loopback IPC.
package guardian

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Ownership struct {
	PID, GroupID int
	JobHandle    uintptr
	Identity     string
	gate         *os.File
}
type Policy struct {
	Interval, Timeout, StartupGrace, CleanupTimeout, Backoff, Window time.Duration
	Failures, MaxRestarts                                            int
}

func DefaultPolicy() Policy {
	return Policy{time.Second * 2, time.Second * 3, time.Second * 30, time.Second * 15, time.Second, time.Minute * 5, 3, 5}
}

type State struct {
	Generation  uint64                 `json:"generation"`
	OperationID string                 `json:"operationId,omitempty"`
	Dirty       bool                   `json:"dirty"`
	Owners      []Ownership            `json:"owners,omitempty"`
	Restarts    []time.Time            `json:"restarts,omitempty"`
	ActiveDirty bool                   `json:"activeDirty,omitempty"`
	Unverified  []UnverifiedGeneration `json:"unverifiedGenerations,omitempty"`
	RecoveryID  string                 `json:"recoveryId,omitempty"`
}

// UnverifiedGeneration records historical ownership only. Its process IDs and
// handles must never be used to clean up the current generation.
type UnverifiedGeneration struct {
	Generation  uint64      `json:"generation"`
	OperationID string      `json:"operationId,omitempty"`
	Owners      []Ownership `json:"owners,omitempty"`
	RecordedAt  *time.Time  `json:"recordedAt,omitempty"`
}
type request struct {
	Generation  uint64
	Owner       Ownership
	Probe       string
	OperationID string
}
type server struct {
	mu              sync.Mutex
	frozen          bool
	serving         bool
	owners          map[int]Ownership
	probe           string
	worker          int
	state           State
	path            string
	events          chan string
	ledgerErr       error // An unreadable ledger that could not be preserved elsewhere.
	startupWriteErr error
}

func (s *server) save() error {
	if s.ledgerErr != nil {
		return s.ledgerErr
	}
	s.state.Owners = nil
	for _, o := range s.owners {
		s.state.Owners = append(s.state.Owners, o)
	}
	b, e := json.Marshal(s.state)
	if e != nil {
		return e
	}
	f, e := os.OpenFile(s.path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Rename(s.path+".tmp", s.path)
}
func authorized(token string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", 401)
			return
		}
		h.ServeHTTP(w, r)
	})
}
func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "POST required", 405)
		return
	}
	var q request
	if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&q); e != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if q.Generation != s.state.Generation {
		http.Error(w, "stale generation", 409)
		return
	}
	switch r.URL.Path {
	case "/start":
		if s.frozen {
			http.Error(w, "generation frozen", 409)
			return
		}
	case "/register":
		if s.frozen {
			http.Error(w, "generation frozen", 409)
			return
		}
		if q.Owner.PID <= 0 {
			http.Error(w, "invalid owner", 400)
			return
		}
		if _, ok := s.owners[q.Owner.PID]; ok {
			http.Error(w, "owner already registered", 409)
			return
		}
		own, e := adopt(q.Owner, s.worker)
		if e != nil {
			http.Error(w, e.Error(), 500)
			return
		}
		s.owners[own.PID] = own
		if e = s.save(); e != nil {
			delete(s.owners, own.PID)
			closeOwner(own)
			http.Error(w, "could not persist child ownership", 500)
			return
		}
	case "/release":
		if own, ok := s.owners[q.Owner.PID]; ok {
			empty, e := emptyOwner(own)
			if e != nil || !empty {
				http.Error(w, "container still occupied", 409)
				return
			}
			closeOwner(own)
			delete(s.owners, q.Owner.PID)
		}
	case "/serving", "/ready":
		if r.URL.Path == "/ready" {
			u, e := net.ResolveTCPAddr("tcp", q.Probe)
			if e != nil || u.IP == nil || !u.IP.IsLoopback() || u.Port == 0 {
				http.Error(w, "loopback probe required", 400)
				return
			}
			s.probe = "http://" + q.Probe
		}
		s.serving = true
		if s.startupWriteErr != nil {
			log.Print("guardian: could not persist startup ledger; process launches still require recorded ownership")
			s.startupWriteErr = nil
		}
	case "/prepare-restart", "/restart", "/shutdown":
		if s.frozen {
			http.Error(w, "generation frozen", 409)
			return
		}
		if r.URL.Path == "/prepare-restart" {
			if e := s.save(); e != nil {
				http.Error(w, "guardian ledger is unavailable for restart", 500)
			}
			return
		}
		if r.URL.Path == "/restart" {
			previous := s.state.OperationID
			if q.OperationID != "" {
				s.state.OperationID = q.OperationID
			}
			if e := s.save(); e != nil {
				s.state.OperationID = previous
				http.Error(w, "could not persist guardian restart", 500)
				return
			}
		}
		s.frozen = true
		select {
		case s.events <- r.URL.Path:
		default:
		}
	default:
		http.NotFound(w, r)
	}
}
func token() (string, error) {
	b := make([]byte, 32)
	_, e := rand.Read(b)
	return hex.EncodeToString(b), e
}
func workerEnv(addr, t string, g uint64, op string, recovery bool, recoveryID string) []string {
	env := []string{}
	for _, v := range os.Environ() {
		if strings.HasPrefix(v, "GOPM_WORKER=") || strings.HasPrefix(v, "GOPM_GUARDIAN_") || strings.HasPrefix(v, "GOPM_GENERATION=") || strings.HasPrefix(v, "GOPM_OPERATION_ID=") || strings.HasPrefix(v, "GOPM_RECOVERY=") {
			continue
		}
		env = append(env, v)
	}
	recoveryFlag := "0"
	if recovery {
		recoveryFlag = "1"
	}
	return append(env, "GOPM_RECOVERY="+recoveryFlag, "GOPM_WORKER=1", "GOPM_GUARDIAN_ADDR="+addr, "GOPM_GUARDIAN_TOKEN="+t, "GOPM_GENERATION="+strconv.FormatUint(g, 10), "GOPM_OPERATION_ID="+op, "GOPM_GUARDIAN_RECOVERY_ID="+recoveryID)
}

// WithOfflineInstance excludes all guardian worker generations while a local
// maintenance command updates this instance's persisted state.
func WithOfflineInstance(config string, maintenance func() error) error {
	config, err := filepath.Abs(config)
	if err != nil {
		return err
	}
	unlock, err := instanceLock(config + ".guardian.json.lock")
	if err != nil {
		return err
	}
	defer unlock()
	return maintenance()
}

// Run holds the instance lock for every generation. After an unclean exit it
// preserves historical ownership records and starts a freshly contained worker.
func Run(ctx context.Context, config string, p Policy) error {
	return run(ctx, config, p, false)
}

// Resume starts with the saved runtime intent when the previous generation was
// cleaned up. An unclean exit uses fresh intent and checks historical ownership.
func Resume(ctx context.Context, config string, p Policy) error {
	return run(ctx, config, p, true)
}

func run(ctx context.Context, config string, p Policy, initialRecovery bool) error {
	if p.Interval <= 0 || p.Timeout <= 0 || p.CleanupTimeout <= 0 || p.Failures <= 0 || p.MaxRestarts < 0 || p.Window <= 0 || p.Backoff <= 0 || p.StartupGrace < 0 {
		return errors.New("guardian: invalid policy")
	}
	config, e := filepath.Abs(config)
	if e != nil {
		return e
	}
	path := config + ".guardian.json"
	unlock, e := instanceLock(path + ".lock")
	if e != nil {
		return e
	}
	defer unlock()
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	exe, e = filepath.EvalSymlinks(exe)
	if e != nil {
		return e
	}
	unlockExecutable, e := lockExecutable(exe, nil, false)
	if e != nil {
		return e
	}
	defer unlockExecutable()
	if e := VerifyRunningExecutable(exe); e != nil {
		return e
	}
	s := &server{owners: make(map[int]Ownership), path: path, events: make(chan string, 1)}
	var startupWarnings []string
	var recordedAt *time.Time
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		stamp := info.ModTime()
		recordedAt = &stamp
		data, err := os.ReadFile(path)
		var state *State
		if err == nil {
			err = json.Unmarshal(data, &state)
		}
		if err == nil && state != nil {
			s.state = *state
		} else {
			recordedAt = nil
			s.state = State{Dirty: true}
			startupWarnings = append(startupWarnings, "could not read guardian ledger; starting with fresh ownership records")
			// Leave the original path in place until save atomically replaces
			// it. Another crash here must still encounter a damaged ledger.
			if err := os.Link(path, path+".unreadable-"+rand.Text()); err != nil {
				s.ledgerErr = err
			}
		}
	} else if !os.IsNotExist(err) {
		s.state = State{Dirty: true}
		s.ledgerErr = errors.New("guardian ledger is inaccessible or not a regular file")
		startupWarnings = append(startupWarnings, "could not read guardian ledger; original state retained")
	}
	// A legacy ledger uses Dirty for the active generation. A recovery ledger
	// keeps Dirty set for historical records even after a clean shutdown.
	if s.state.Dirty && (s.state.ActiveDirty || len(s.state.Unverified) == 0) {
		s.state.Unverified = append(s.state.Unverified, UnverifiedGeneration{
			Generation:  s.state.Generation,
			OperationID: s.state.OperationID,
			Owners:      s.state.Owners,
			RecordedAt:  recordedAt,
		})
		s.state.OperationID = ""
		s.state.RecoveryID = rand.Text()
		initialRecovery = false
	}
	if len(s.state.Unverified) > 0 && !validRecoveryID(s.state.RecoveryID) {
		s.state.RecoveryID = rand.Text()
		initialRecovery = false
	}
	deferAutostart := false
	for i := range s.state.Unverified {
		historical := &s.state.Unverified[i]
		// Older versions omitted the original timestamp. The ledger write
		// time is an upper bound for the age of any recorded owners.
		if historical.RecordedAt == nil && len(historical.Owners) > 0 {
			historical.RecordedAt = recordedAt
		}
		deferAutostart = deferAutostart || !historicalOwnersGone(*historical)
	}
	t, e := token()
	if e != nil {
		return e
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return e
	}
	hs := &http.Server{Handler: authorized(t, http.HandlerFunc(s.handle)), ReadHeaderTimeout: p.Timeout, ReadTimeout: p.Timeout, WriteTimeout: p.Timeout}
	defer hs.Close()
	go hs.Serve(l)
	ctx, cancel := signal.NotifyContext(ctx, shutdownSignals()...)
	defer cancel()
	restarts := recentRestarts(s.state.Restarts, p.Window, time.Now())
	if len(restarts) >= p.MaxRestarts {
		startupWarnings = append(startupWarnings, "guardian restart budget exhausted; starting the worker with automatic retries limited by the existing budget")
	}
	recovery := initialRecovery
	recoveryID := ""
	if len(s.state.Unverified) > 0 {
		recoveryID = s.state.RecoveryID
	}
	for {
		s.mu.Lock()
		s.state.Generation++
		s.state.Dirty = true
		s.state.ActiveDirty = recoveryID != ""
		s.frozen = true
		s.serving = false
		s.probe = ""
		_ = s.save() // The worker stays available if both startup writes fail.
		g, op := s.state.Generation, s.state.OperationID
		s.mu.Unlock()
		cmd := exec.Command(exe, "--conf", config, "start-server", "-f")
		cmd.Env = workerEnv(l.Addr().String(), t, g, op, recovery, recoveryID)
		cmd.Env = append(cmd.Env, "GOPM_GUARDIAN_STARTUP_WARNINGS="+strings.Join(startupWarnings, "\n"),
			"GOPM_GUARDIAN_DEFER_AUTOSTART="+strconv.FormatBool(deferAutostart))
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		// Worker itself is contained before its first instruction on Windows.
		own, e := startWorker(cmd)
		if e != nil {
			return e
		}
		s.mu.Lock()
		s.worker = cmd.Process.Pid
		s.owners[own.PID] = own
		s.startupWriteErr = s.save()
		s.frozen = false
		s.mu.Unlock()
		if e = resumeWorker(cmd, own); e != nil {
			s.mu.Lock()
			s.frozen = true
			s.mu.Unlock()
			killOwner(own)
			cmd.Wait()
			s.cleanup(p.CleanupTimeout)
			return e
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		started := time.Now()
		failures := 0
		budgetWarning := false
		reason := ""
		exited := false
		ticker := time.NewTicker(p.Interval)
	monitor:
		for {
			select {
			case <-ctx.Done():
				reason = "/shutdown"
				break monitor
			case reason = <-s.events:
				break monitor
			case <-done:
				exited = true
				reason = "/crash"
				break monitor
			case <-ticker.C:
				if time.Since(started) < p.StartupGrace {
					continue
				}
				s.mu.Lock()
				probe, serving := s.probe, s.serving
				s.mu.Unlock()
				// A worker that bound its management socket can retry probe
				// registration. A worker stalled before binding is still replaced.
				if probe == "" && serving {
					continue
				}
				if probe == "" || ping(ctx, probe, t, p.Timeout) != nil {
					failures++
				} else {
					failures = 0
				}
				if failures >= p.Failures {
					restarts = recentRestarts(restarts, p.Window, time.Now())
					if len(restarts) < p.MaxRestarts {
						reason = "/unhealthy"
						break monitor
					}
					if !budgetWarning {
						log.Print("guardian: restart budget exhausted; keeping the current worker available while waiting for capacity")
						budgetWarning = true
					}
				}
			}
		}
		ticker.Stop()
		s.mu.Lock()
		s.frozen = true
		s.mu.Unlock()
		// Stop worker first to make all future launches impossible. Then clean every
		// previously registered container, including owners whose worker is deadlocked.
		if !exited {
			if e = killOwner(own); e != nil {
				return e
			}
			select {
			case <-done:
			case <-time.After(p.CleanupTimeout):
				return errors.New("guardian: worker did not exit")
			}
		}
		if e = s.cleanup(p.CleanupTimeout); e != nil {
			return e
		}
		s.mu.Lock()
		s.state.ActiveDirty = false
		s.state.Dirty = recoveryID != ""
		e = s.save()
		s.mu.Unlock()
		if e != nil {
			log.Print("guardian: could not persist ledger after cleaning up the worker")
		}
		if reason == "/shutdown" {
			return nil
		}
		recovery = true
		// An authenticated manual handoff has already persisted its operation
		// and completed cleanup. Only automatic replacements consume budget.
		if reason == "/restart" {
			continue
		}
		now := time.Now()
		restarts = recentRestarts(restarts, p.Window, now)
		if len(restarts) >= p.MaxRestarts {
			return errors.New("guardian: restart budget exhausted")
		}
		restarts = append(restarts, now)
		s.mu.Lock()
		s.state.Restarts = restarts
		e = s.save()
		s.mu.Unlock()
		if e != nil {
			log.Print("guardian: could not persist restart budget; keeping the budget in memory")
		}
		delay := p.Backoff
		for i := 1; i < len(restarts) && delay < 30*time.Second; i++ {
			delay *= 2
		}
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}
func recentRestarts(restarts []time.Time, window time.Duration, now time.Time) []time.Time {
	kept := restarts[:0:0]
	for _, at := range restarts {
		if now.Sub(at) < window {
			kept = append(kept, at)
		}
	}
	return kept
}

func (s *server) cleanup(timeout time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.owners {
		// Worker was already terminated and reaped above. Do not re-identify its
		// possibly absent Unix leader; the empty check below still gates replacement.
		if o.PID == s.worker {
			continue
		}
		if e := killOwner(o); e != nil {
			return e
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		all := true
		for pid, o := range s.owners {
			empty, e := emptyOwner(o)
			if e != nil {
				return e
			}
			if empty {
				closeOwner(o)
				delete(s.owners, pid)
			} else {
				all = false
			}
		}
		if all {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("guardian: %d owned containers remain; replacement blocked", len(s.owners))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
func ping(ctx context.Context, addr, t string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, e := http.NewRequestWithContext(ctx, "POST", addr+"/probe", nil)
	if e != nil {
		return e
	}
	r.Header.Set("Authorization", "Bearer "+t)
	resp, e := (&http.Client{Timeout: timeout}).Do(r)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("control probe failed")
	}
	return nil
}
