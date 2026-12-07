package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/ioutil"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/navyran/gopm/gops"
	"github.com/navyran/gopm/internal/log"
	"github.com/navyran/gopm/internal/managedcmd"
	"gopkg.in/yaml.v2"
)

var defaultGopmDir string

func init() {
	defaultGopmDir = os.Getenv("GOPM_HOME_DIR")
	if defaultGopmDir == "" {
		defaultGopmDir = filepath.Join(UserHomeDir(), ".gopm")
	}
}

type Supervisor struct {
	ConfigDir              string
	configAPI              *configAPI
	recoveryID             string
	startupWarnings        []string
	programLoadErr         error // protected by opMu; prevents writes to a partially loaded file
	ownershipReviewPending bool

	names           []string // order of programs
	pgMap           map[string]Program
	procMap         map[string]*Process
	mu              sync.RWMutex
	opMu            sync.Mutex
	controlMu       sync.Mutex
	controlDeadline time.Time
	draining        bool
	hooks           sync.WaitGroup
	hookCancel      context.CancelFunc
	hookCtx         context.Context
	hookDesired     map[string]bool
	restart         RestartOperation
	eventB          *WriteBroadcaster
}

func (s *Supervisor) programs() []Program {
	s.mu.RLock()
	defer s.mu.RUnlock()
	pgs := make([]Program, 0, len(s.names))
	for _, name := range s.names {
		pgs = append(pgs, s.pgMap[name])
	}
	return pgs
}

func (s *Supervisor) procs() []*Process {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ps := make([]*Process, 0, len(s.names))
	for _, name := range s.names {
		ps = append(ps, s.procMap[name])
	}
	return ps
}

func (s *Supervisor) programPath() string {
	return filepath.Join(s.ConfigDir, "programs.yml")
}

func (s *Supervisor) newProcess(pg Program) *Process {
	p := NewProcess(pg)
	origFunc := p.StateChange
	p.StateChange = func(oldState, newState FSMState) {
		s.broadcastEvent(fmt.Sprintf("%s state: %s -> %s", p.Name, string(oldState), string(newState)))
		if origFunc != nil {
			origFunc(oldState, newState)
		}
		if newState == Fatal {
			go func() {
				s.opMu.Lock()
				defer s.opMu.Unlock()
				if !s.isDraining() {
					if current, ok := s.getProcess(p.Name); ok && current == p {
						if err := s.snapshotIntent(); err != nil {
							log.Warn("could not save runtime intent after a program failure")
						}
					}
				}
			}()
		}
	}
	return p
}

func (s *Supervisor) broadcastEvent(event string) {
	s.eventB.Write([]byte(event))
}

func (s *Supervisor) programHookBusy(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.hookDesired[name]
	return ok
}

func (s *Supervisor) getProcess(name string) (*Process, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.procMap[name]
	return p, ok
}

// stopAndWait 直接等待生命周期完成，不依赖状态广播或状态字符串。
func (s *Supervisor) stopAndWait(name string) error {
	p, ok := s.getProcess(name)
	if !ok {
		return errors.New("No such program")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(p.StopTimeout+10)*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	finish := s.boundedControl(deadline)
	defer finish()
	return p.Stop(ctx)
}

func (s *Supervisor) addOrUpdateProgram(pg Program) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.isDraining() {
		return errors.New("server is draining")
	}
	return s.saveLegacyProgramLocked(pg)
}

func (s *Supervisor) saveLegacyProgramLocked(pg Program) error {
	if err := pg.Check(); err != nil {
		return err
	}
	if err := s.replaceProgram(pg, true); err != nil {
		return err
	}
	return s.persistLegacyIntentLocked()
}

// persistLegacyIntentLocked runs after legacy writes publish the effective config.
func (s *Supervisor) persistLegacyIntentLocked() error {
	err := s.snapshotIntent()
	if err != nil {
		log.Printf("gopm: could not save runtime intent after configuration change: %v", err)
	}
	if s.configAPI != nil && s.configAPI.historyErr == nil {
		err = errors.Join(err, s.configAPI.reconcileEffective())
	}
	return err
}

// replaceProgram 在 opMu 下调用；落盘成功才对外发布新配置。
func (s *Supervisor) replaceProgram(pg Program, persist bool) error {
	if persist && s.programLoadErr != nil {
		return s.programLoadErr
	}
	if s.programHookBusy(pg.Name) {
		return errors.New("webhook already running")
	}
	s.mu.RLock()
	orig, exists := s.pgMap[pg.Name]
	old := s.procMap[pg.Name]
	s.mu.RUnlock()
	if exists && reflect.DeepEqual(orig, pg) {
		return nil
	}
	desired := false
	if old != nil {
		desired = old.Desired()
		if err := s.stopAndWait(pg.Name); err != nil {
			return err
		}
	}
	pgs := s.programs()
	found := false
	for i := range pgs {
		if pgs[i].Name == pg.Name {
			pgs[i] = pg
			found = true
		}
	}
	if !found {
		pgs = append(pgs, pg)
	}
	if persist {
		if err := s.savePrograms(pgs); err != nil {
			if desired {
				old.Operate(StartEvent)
			}
			return err
		}
	}
	p := s.newProcess(pg)
	s.mu.Lock()
	if !exists {
		s.names = append(s.names, pg.Name)
	}
	s.pgMap[pg.Name] = pg
	s.procMap[pg.Name] = p
	s.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if desired {
		p.Operate(StartEvent)
	}
	s.broadcastEvent(pg.Name + " updated")
	return nil
}

// Check
// - Yaml format
// - Duplicated program
func (s *Supervisor) readConfigFromDB() (pgs []Program, err error) {
	data, err := ioutil.ReadFile(s.programPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	pgs = make([]Program, 0)
	if err = yaml.Unmarshal(data, &pgs); err != nil {
		return nil, err
	}
	visited := map[string]bool{}
	for _, pg := range pgs {
		if visited[pg.Name] {
			return nil, fmt.Errorf("Duplicated program name: %s", pg.Name)
		}
		visited[pg.Name] = true
	}
	return
}

func (s *Supervisor) loadDB() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.loadDBLocked()
}

// reloadDB commits the new recovery identity while still holding the control lock.
// Initial loading uses loadDB so it cannot overwrite a pending recovery snapshot.
func (s *Supervisor) reloadDB() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if err := s.loadDBLocked(); err != nil {
		return err
	}
	if s.configAPI != nil && s.configAPI.historyErr != nil {
		if err := s.configAPI.loadHistory(false); err != nil {
			log.Print("gopm: application configuration history is still unavailable after reload")
		}
	}
	return s.persistLegacyIntentLocked()
}

func (s *Supervisor) loadDBLocked() error {
	if s.isDraining() {
		return errors.New("server is draining")
	}
	pgs, err := s.readConfigFromDB()
	if err != nil {
		return err
	}
	for _, pg := range pgs {
		if err := pg.Check(); err != nil {
			return err
		}
	}
	if err := s.applyProgramsLocked(pgs); err != nil {
		return err
	}
	s.programLoadErr = nil
	return nil
}

// Startup can use valid programs even if the file needs repair. Keep the
// original file intact until a successful reload validates all entries.
func (s *Supervisor) loadStartupPrograms() error {
	pgs, err := s.readConfigFromDB()
	if err != nil {
		s.programLoadErr = errors.New("could not load programs.yml; check the file and reload")
		return s.programLoadErr
	}
	valid := make([]Program, 0, len(pgs))
	for _, pg := range pgs {
		if err := pg.Check(); err != nil {
			s.programLoadErr = errors.New("invalid programs were skipped; check programs.yml and reload")
			continue
		}
		valid = append(valid, pg)
	}
	if err := s.applyProgramsLocked(valid); err != nil {
		s.programLoadErr = errors.New("could not initialize all programs; check programs.yml and reload")
	}
	return s.programLoadErr
}

func (s *Supervisor) applyProgramsLocked(pgs []Program) error {
	visited := map[string]bool{}
	names := make([]string, 0, len(pgs))
	for _, pg := range pgs {
		visited[pg.Name] = true
		names = append(names, pg.Name)
		if err := s.replaceProgram(pg, false); err != nil {
			return err
		}
	}
	for _, p := range s.procs() {
		if !visited[p.Name] {
			if err := s.deleteProgram(p.Name, false); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	s.names = names
	s.mu.Unlock()
	return nil
}
func (s *Supervisor) savePrograms(pgs []Program) error {
	if s.programLoadErr != nil {
		return s.programLoadErr
	}
	data, err := yaml.Marshal(pgs)
	if err != nil {
		return err
	}
	return atomicSave(s.programPath(), data)
}
func (s *Supervisor) saveDB() error { return s.savePrograms(s.programs()) }
func (s *Supervisor) removeProgram(name string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.isDraining() {
		return errors.New("server is draining")
	}
	if err := s.deleteProgram(name, true); err != nil {
		return err
	}
	return s.persistLegacyIntentLocked()
}
func (s *Supervisor) deleteProgram(name string, persist bool) error {
	if persist && s.programLoadErr != nil {
		return s.programLoadErr
	}
	if s.programHookBusy(name) {
		return errors.New("webhook already running")
	}
	p, ok := s.getProcess(name)
	if !ok {
		return errors.New("program not exists")
	}
	desired := p.Desired()
	if err := s.stopAndWait(name); err != nil {
		return err
	}
	pgs := make([]Program, 0)
	for _, pg := range s.programs() {
		if pg.Name != name {
			pgs = append(pgs, pg)
		}
	}
	if persist {
		if err := s.savePrograms(pgs); err != nil {
			if desired {
				p.Operate(StartEvent)
			}
			return err
		}
	}
	s.mu.Lock()
	names := make([]string, 0, len(s.names))
	for _, n := range s.names {
		if n != name {
			names = append(names, n)
		}
	}
	s.names = names
	delete(s.procMap, name)
	delete(s.pgMap, name)
	s.mu.Unlock()
	p.Close()
	s.broadcastEvent(name + " deleted")
	return nil
}

type WebConfig struct {
	User    string
	Version string
}

func (s *Supervisor) renderHTML(w http.ResponseWriter, name string, data interface{}) {
	file, err := Assets.Open(name + ".html")
	if err != nil {
		panic(err)
	}
	defer file.Close()
	body, _ := ioutil.ReadAll(file)

	if data == nil {
		wc := WebConfig{}
		wc.Version = version
		user, err := user.Current()
		if err == nil {
			wc.User = user.Username
		}
		data = wc
	}
	w.Header().Set("Content-Type", "text/html")
	template.Must(template.New("t").Delims("[[", "]]").Parse(string(body))).Execute(w, data)
}

type JSONResponse struct {
	Status int         `json:"status"`
	Value  interface{} `json:"value"`
}

func (s *Supervisor) renderJSON(w http.ResponseWriter, data JSONResponse) {
	w.Header().Set("Content-Type", "application/json")
	bytes, _ := json.Marshal(data)
	w.Write(bytes)
}

func (s *Supervisor) hIndex(w http.ResponseWriter, r *http.Request) {
	s.renderHTML(w, "index", nil)
}

func (s *Supervisor) hSetting(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]
	s.renderHTML(w, "setting", map[string]string{
		"Name": name,
	})
}

func (s *Supervisor) hStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	data, _ := json.Marshal(map[string]interface{}{
		"status": 0,
		"value":  "server is running",
	})
	w.Write(data)
}

func (s *Supervisor) hShutdown(w http.ResponseWriter, r *http.Request) {
	s.opMu.Lock()
	if !appWriteAuthorized(w, r) {
		s.opMu.Unlock()
		return
	}
	s.mu.Lock()
	restarting := s.draining && (s.restart.Phase == "draining" || s.restart.Phase == "handoff")
	if !restarting {
		s.draining = true
	}
	s.mu.Unlock()
	s.opMu.Unlock()
	if restarting {
		configError(w, http.StatusConflict, "server restart is in progress")
		return
	}
	if err := s.Close(); err != nil {
		s.renderJSON(w, JSONResponse{Status: 1, Value: err.Error()})
		return
	}
	s.renderJSON(w, JSONResponse{Status: 0, Value: "gopm server has been shutdown"})
	go func() {
		time.Sleep(200 * time.Millisecond)
		if guardianEnabled() {
			// Keep the worker alive until the guardian stops and reaps it.
			if err := workerRequestShutdown(); err != nil {
				log.Error(err)
			}
			return
		}
		os.Exit(0)
	}()
}

func (s *Supervisor) hReload(w http.ResponseWriter, r *http.Request) {
	err := s.reloadDB()
	log.Println("reload config file")
	if err == nil {
		s.renderJSON(w, JSONResponse{
			Status: 0,
			Value:  "load config success",
		})
	} else {
		s.renderJSON(w, JSONResponse{
			Status: 1,
			Value:  err.Error(),
		})
	}
}

func (s *Supervisor) hGetProgramList(w http.ResponseWriter, r *http.Request) {
	data, err := json.Marshal(s.procs())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Supervisor) hGetProgram(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]
	proc, ok := s.getProcess(name)
	if !ok {
		s.renderJSON(w, JSONResponse{
			Status: 1,
			Value:  "program not exists",
		})
		return
	} else {
		s.renderJSON(w, JSONResponse{
			Status: 0,
			Value:  proc,
		})
	}
}

func (s *Supervisor) hAddProgram(w http.ResponseWriter, r *http.Request) {
	retries, err := strconv.Atoi(r.FormValue("retries"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	pg := Program{
		Name:         r.FormValue("name"),
		Command:      r.FormValue("command"),
		Dir:          r.FormValue("dir"),
		User:         r.FormValue("user"),
		StartAuto:    r.FormValue("autostart") == "on",
		StartRetries: retries,
		// TODO: missing other values
	}
	if pg.Dir == "" {
		pg.Dir = "/"
	}
	if err := pg.Check(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	var data []byte
	if _, ok := s.getProcess(pg.Name); ok {
		data, _ = json.Marshal(map[string]interface{}{
			"status": 1,
			"error":  fmt.Sprintf("Program %s already exists", strconv.Quote(pg.Name)),
		})
	} else {
		if err := s.addOrUpdateProgram(pg); err != nil {
			data, _ = json.Marshal(map[string]interface{}{
				"status": 1,
				"error":  err.Error(),
			})
		} else {
			data, _ = json.Marshal(map[string]interface{}{
				"status": 0,
			})
		}
	}
	w.Write(data)
}

func (s *Supervisor) hUpdateProgram(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, configBodyLimit))
	if err != nil {
		http.Error(w, "invalid program configuration", http.StatusBadRequest)
		return
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.rejectDraining(w) {
		return
	}
	s.mu.RLock()
	current := s.pgMap[name]
	s.mu.RUnlock()
	pg := current
	pg.Name = name
	pg.Environ, pg.Jobs = nil, nil
	if err := json.Unmarshal(data, &pg); err != nil || pg.Name != name {
		controlJSON(w, http.StatusBadRequest, map[string]any{"status": 1, "error": "invalid program configuration or application ID"})
		return
	}
	// The redacted legacy response contains environ:null and omits Jobs.
	// Preserve those values when an old client sends that response back.
	if pg.Environ == nil {
		pg.Environ = current.Environ
	}
	if pg.Jobs == nil {
		pg.Jobs = current.Jobs
	}
	if err = s.saveLegacyProgramLocked(pg); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": 2,
			"error":  err.Error(),
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      0,
		"description": "program updated",
	})
}

func (s *Supervisor) hDelProgram(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]

	w.Header().Set("Content-Type", "application/json")
	var data []byte
	if _, ok := s.getProcess(name); !ok {
		data, _ = json.Marshal(map[string]interface{}{
			"status": 1,
			"error":  fmt.Sprintf("Program %s not exists", strconv.Quote(name)),
		})
	} else {
		if err := s.removeProgram(name); err != nil {
			data, _ = json.Marshal(map[string]interface{}{"status": 1, "error": err.Error()})
		} else {
			data, _ = json.Marshal(map[string]interface{}{"status": 0})
		}
	}
	w.Write(data)
}

func (s *Supervisor) hStartProgram(w http.ResponseWriter, r *http.Request) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.rejectDraining(w) {
		return
	}
	name := mux.Vars(r)["name"]
	if s.programHookBusy(name) {
		http.Error(w, "webhook already running", 409)
		return
	}
	proc, ok := s.getProcess(name)
	var data []byte
	if !ok {
		data, _ = json.Marshal(map[string]interface{}{
			"status": 1,
			"error":  fmt.Sprintf("Process %s not exists", strconv.Quote(name)),
		})
	} else {
		warning := s.saveActionIntent(name, true)
		proc.Operate(StartEvent)
		result := map[string]interface{}{"status": 0, "name": name}
		if warning != "" {
			result["warning"] = warning
		}
		data, _ = json.Marshal(result)
	}
	w.Write(data)
}

func (s *Supervisor) hStopProgram(w http.ResponseWriter, r *http.Request) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.rejectDraining(w) {
		return
	}
	name := mux.Vars(r)["name"]
	_, ok := s.getProcess(name)
	var data []byte
	if !ok {
		data, _ = json.Marshal(map[string]interface{}{
			"status": 1,
			"error":  fmt.Sprintf("Process %s not exists", strconv.Quote(name)),
		})
	} else {
		s.mu.Lock()
		if _, ok := s.hookDesired[name]; ok {
			s.hookDesired[name] = false
		}
		s.mu.Unlock()
		warning := s.saveActionIntent(name, false)
		if err := s.stopAndWait(name); err != nil {
			s.renderJSON(w, JSONResponse{Status: 1, Value: err.Error()})
			return
		}
		result := map[string]interface{}{"status": 0, "name": name}
		if warning != "" {
			result["warning"] = warning
		}
		data, _ = json.Marshal(result)
	}
	w.Write(data)
}

func (s *Supervisor) hWebhook(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name, category := vars["name"], vars["category"]
	if category != "github" && category != "trigger" {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		http.Error(w, "invalid webhook body", http.StatusBadRequest)
		return
	}
	s.opMu.Lock()
	if s.rejectDraining(w) {
		s.opMu.Unlock()
		return
	}
	proc, ok := s.getProcess(name)
	if !ok {
		s.opMu.Unlock()
		http.Error(w, "webhook not authorized", http.StatusForbidden)
		return
	}
	pg := proc.configuredProgram()
	hook := pg.WebHook
	if !hook.isEnabled() || !verifyProgramWebhook(r, hook, category, body) {
		s.opMu.Unlock()
		http.Error(w, "webhook not authorized", http.StatusForbidden)
		return
	}
	setAuditActor(w, controlPrincipal{ID: category + ":" + name, Kind: "webhook"}, "")
	s.mu.RLock()
	_, busy := s.hookDesired[name]
	s.mu.RUnlock()
	if busy {
		s.opMu.Unlock()
		http.Error(w, "webhook already running", 409)
		return
	}
	cmd := managedcmd.CommandString(hook.Command)
	cmd.Dir = pg.Dir
	if pg.User != "" {
		if err := cmd.SetUser(pg.User); err != nil {
			s.opMu.Unlock()
			http.Error(w, "webhook execution identity unavailable", http.StatusConflict)
			return
		}
	}
	desired := proc.Desired()
	if err := s.stopAndWait(name); err != nil {
		s.opMu.Unlock()
		http.Error(w, err.Error(), 500)
		return
	}
	hookCtx := s.hookCtx
	if hookCtx == nil {
		hookCtx = context.Background()
	}
	timeout := time.Duration(hook.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(hookCtx, timeout)
	s.mu.Lock()
	if s.hookDesired == nil {
		s.hookDesired = make(map[string]bool)
	}
	s.hookDesired[name] = desired
	s.mu.Unlock()
	s.hooks.Add(1)
	s.opMu.Unlock()
	go func() {
		defer s.hooks.Done()
		defer cancel()
		cmd.Stdout = proc.Output
		cmd.Stderr = proc.Output
		err := cmd.Start()
		if err == nil {
			done := GoFunc(cmd.Wait)
			select {
			case err = <-done:
			case <-ctx.Done():
				err = ctx.Err()
			}
			cleanupErr := cmd.Stop(3 * time.Second)
			if cleanupErr != nil {
				s.failCleanup(cleanupErr)
				return
			}
		}
		if err != nil {
			log.Warnf("webhook command failed: %v", err)
		}
		s.opMu.Lock()
		defer s.opMu.Unlock()
		s.mu.Lock()
		desired = s.hookDesired[name]
		delete(s.hookDesired, name)
		s.mu.Unlock()
		if desired && !s.isDraining() {
			if current, ok := s.getProcess(name); ok && current == proc {
				proc.Operate(StartEvent)
			}
		}
	}()
	io.WriteString(w, "success triggered")
}

func verifyProgramWebhook(r *http.Request, hook WebHook, category string, body []byte) bool {
	if category == "trigger" {
		key := r.Header.Get("X-Gopm-Webhook-Key")
		return hook.Key != "" && key != "" && hook.allowsEvent(r.Header.Get("X-Gopm-Event")) &&
			credentialEqual(credentialDigest(key), credentialDigest(hook.Key))
	}
	signature, ok := strings.CutPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
	if !ok || hook.Github.Secret == "" || !hook.allowsEvent(r.Header.Get("X-GitHub-Event")) {
		return false
	}
	decoded, err := hex.DecodeString(signature)
	mac := hmac.New(sha256.New, []byte(hook.Github.Secret))
	_, _ = mac.Write(body)
	return err == nil && hmac.Equal(decoded, mac.Sum(nil))
}

var upgrader = websocket.Upgrader{}

func (s *Supervisor) wsEvents(w http.ResponseWriter, r *http.Request) {
	c, closeStream, err := upgradeControlStream(w, r)
	if err != nil {
		log.Print("upgrade:", err)
		return
	}
	defer closeStream()

	name := fmt.Sprintf("events-%d", time.Now().UnixNano())
	ch := s.eventB.NewChanString(name)
	defer s.eventB.CloseWriter(name)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-done:
			return
		case <-r.Context().Done():
			return
		case message, ok := <-ch:
			if !ok {
				return
			}
			c.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if err := c.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
				return
			}
		}
	}
}

func (s *Supervisor) wsLog(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]
	proc, ok := s.getProcess(name)
	if !ok {
		log.Println("No such process")
		// TODO: raise error here?
		return
	}

	c, closeStream, err := upgradeControlStream(w, r)
	if err != nil {
		log.Print("upgrade:", err)
		return
	}
	defer closeStream()

	// Keep text frames for existing clients. Browser log viewers can request the original bytes.
	messageType := websocket.TextMessage
	if r.URL.Query().Get("format") == "binary" {
		messageType = websocket.BinaryMessage
	}
	key := fmt.Sprintf("log-%d", time.Now().UnixNano())
	dropped := proc.Output.Dropped()
	ch := proc.Output.NewChanString(key)
	defer proc.Output.CloseWriter(key)
	history := make([]byte, 0, maxEncodedLogSecretBytes-1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-done:
			return
		case <-r.Context().Done():
			return
		case data, ok := <-ch:
			if !ok || proc.Output.Dropped() != dropped {
				return
			}
			secrets, err := s.logSecrets(proc)
			if err != nil || r.Context().Err() != nil {
				return
			}
			combined := append(history, data...)
			message := appRedactLog(combined, len(history), len(combined), true, true, secrets)
			history = append(history[:0], combined[max(0, len(combined)-cap(history)):]...)
			c.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if err := c.WriteMessage(messageType, message); err != nil {
				return
			}
		}
	}
}

// Performance
func (s *Supervisor) wsPerf(w http.ResponseWriter, r *http.Request) {
	c, closeStream, err := upgradeControlStream(w, r)
	if err != nil {
		log.Print("upgrade:", err)
		return
	}
	defer closeStream()

	name := mux.Vars(r)["name"]
	proc, ok := s.getProcess(name)
	if !ok {
		log.Println("No such process")
		// TODO: raise error here?
		return
	}
	for {
		c.SetWriteDeadline(time.Now().Add(3 * time.Second))
		pid := proc.PID()
		if pid <= 0 {
			return
		}
		ps, err := gops.NewProcess(pid)
		if err != nil {
			break
		}
		mainPinfo, err := ps.ProcInfo()
		if err != nil {
			break
		}
		pi := ps.ChildrenProcInfo(true)
		pi.Add(mainPinfo)

		err = c.WriteJSON(pi)
		if err != nil {
			break
		}
		time.Sleep(700 * time.Millisecond)
	}
}

func (s *Supervisor) Close() error { return s.drain(context.Background()) }

func (s *Supervisor) catchExitSignal() {
	sigC := make(chan os.Signal, 1)
	signal.Notify(sigC, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for sig := range sigC {
			if sig == syscall.SIGHUP {
				log.Println("Receive SIGHUP, just ignore")
				continue
			}
			log.Printf("Got signal: %v, stopping all running process\n", sig)
			if err := s.Close(); err != nil {
				log.Error(err)
				return
			}
			if guardianEnabled() {
				if err := workerRequestShutdown(); err != nil {
					log.Error(err)
				}
				return
			}
			break
		}
		os.Exit(0)
	}()
}

func (s *Supervisor) AutoStartPrograms() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.autoStartProgramsLocked()
}

func (s *Supervisor) autoStartProgramsLocked() error {
	if restored, err := s.restoreIntent(); err != nil {
		return err
	} else if restored {
		return nil
	}
	programs := s.procs()
	intent := make(map[string]bool, len(programs))
	for _, proc := range programs {
		intent[proc.Name] = !s.ownershipReviewPending && proc.StartAuto
	}
	for _, proc := range programs {
		if intent[proc.Name] {
			proc.Operate(StartEvent)
		}
	}
	if err := s.saveIntentOverrides(intent); err != nil {
		return errors.New("could not save initial runtime intent; configured programs were still scheduled")
	}
	return nil
}

func newSupervisorHandler() (suv *Supervisor, hdlr http.Handler, err error) {
	configDir := filepath.Join(defaultGopmDir, "conf")
	if activeConfigPath != "" {
		configDir = filepath.Dir(activeConfigPath)
	}
	suv = &Supervisor{
		ConfigDir: configDir,
		pgMap:     make(map[string]Program, 0),
		procMap:   make(map[string]*Process, 0),
		eventB:    NewWriteBroadcaster(4 * 1024),
	}
	if loadErr := suv.loadStartupPrograms(); loadErr != nil {
		suv.startupWarnings = append(suv.startupWarnings, loadErr.Error())
	}
	suv.hookCtx, suv.hookCancel = context.WithCancel(context.Background())

	r := mux.NewRouter()
	r.HandleFunc("/", suv.hIndex)
	r.HandleFunc("/settings/{name}", suv.hSetting)

	r.HandleFunc("/api/status", suv.hStatus)
	r.HandleFunc("/api/diagnostics", suv.hDiagnostics).Methods("GET")
	r.HandleFunc("/api/restart", suv.hRestart).Methods("POST")
	r.HandleFunc("/api/restart", suv.hRestartStatus).Methods("GET")
	r.HandleFunc("/api/shutdown", suv.hShutdown).Methods("POST")
	r.HandleFunc("/api/reload", suv.hReload).Methods("POST")

	r.HandleFunc("/api/programs", suv.hGetProgramList).Methods("GET")
	r.HandleFunc("/api/programs/{name}", suv.hGetProgram).Methods("GET")
	r.HandleFunc("/api/programs/{name}", suv.hDelProgram).Methods("DELETE")
	r.HandleFunc("/api/programs/{name}", suv.hUpdateProgram).Methods("PUT")
	r.HandleFunc("/api/programs", suv.hAddProgram).Methods("POST")
	r.HandleFunc("/api/programs/{name}/start", suv.hStartProgram).Methods("POST")
	r.HandleFunc("/api/programs/{name}/stop", suv.hStopProgram).Methods("POST")

	r.HandleFunc("/ws/events", suv.wsEvents)
	r.HandleFunc("/ws/logs/{name}", suv.wsLog)
	r.HandleFunc("/ws/perfs/{name}", suv.wsPerf)

	r.HandleFunc("/webhooks/{name}/{category}", suv.hWebhook).Methods("POST")

	return suv, r, nil
}
