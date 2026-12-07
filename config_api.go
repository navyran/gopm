package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gorilla/mux"
	"github.com/navyran/gopm/internal/log"
	"github.com/navyran/gopm/internal/managedcmd"
	"gopkg.in/yaml.v2"
)

const configBodyLimit = 2 << 20

// StagedListener is persisted separately from the currently active address.
// Armed is set only when the administrator requests a guardian handoff.
type StagedListener struct {
	Address     string `json:"address" yaml:"address"`
	AllowRemote bool   `json:"allowRemote" yaml:"allow_remote"`
	Armed       bool   `json:"armed" yaml:"armed"`
	OperationID string `json:"-" yaml:"operation_id,omitempty"`
}

func disarmConfigListener(config Configuration, message string) Configuration {
	plan := *config.PendingListen
	plan.Armed = false
	plan.OperationID = ""
	config.PendingListen = &plan
	config.ListenError = message
	return config
}

type pendingConfigListener struct {
	net.Listener
	previousAddress string
	next            Configuration
}

// openConfigListener binds before signalling guardian readiness. If the
// candidate cannot bind, the worker opens the previous address instead.
func openConfigListener() (net.Listener, error) {
	config := runtimeConfigSnapshot()
	pending := config.PendingListen
	if pending == nil || !pending.Armed {
		return net.Listen("tcp", config.Server.Addr)
	}
	if !guardianEnabled() || os.Getenv("GOPM_RECOVERY") != "1" || pending.OperationID == "" || pending.OperationID != workerGuardianOperationID() {
		listener, err := net.Listen("tcp", config.Server.Addr)
		if err != nil {
			return nil, err
		}
		next := disarmConfigListener(config, "listener handoff interrupted; previous address retained")
		next.Version = settingsVersion(config) + 1
		return &pendingConfigListener{Listener: listener, previousAddress: config.Server.Addr, next: next}, nil
	}
	listener, err := net.Listen("tcp", pending.Address)
	next := config
	next.PendingListen = nil
	next.Version = settingsVersion(config) + 1
	if err == nil {
		next.Server.Addr = pending.Address
		next.AllowRemote = pending.AllowRemote
		next.ListenError = ""
	} else {
		next.ListenError = "candidate listener could not bind; previous address restored"
		listener, err = net.Listen("tcp", config.Server.Addr)
		if err != nil {
			return nil, err
		}
	}
	return &pendingConfigListener{Listener: listener, previousAddress: config.Server.Addr, next: next}, nil
}

// finalizeConfigListener commits immediately before serving HTTP, after the
// worker has initialized authentication and restored its process intent.
func finalizeConfigListener(listener net.Listener) (net.Listener, error) {
	pending, ok := listener.(*pendingConfigListener)
	if !ok {
		return listener, nil
	}
	if err := writeInstanceConfig(activeConfigPath, pending.next); err != nil {
		if pending.next.Server.Addr != pending.previousAddress {
			listener.Close()
			listener, err = net.Listen("tcp", pending.previousAddress)
			if err != nil {
				return nil, err
			}
		}
		prior := disarmConfigListener(runtimeConfigSnapshot(), "listener settings could not be saved; previous address restored")
		prior.Version = pending.next.Version
		publishRuntimeConfig(prior)
		return listener, nil
	}
	publishRuntimeConfig(pending.next)
	return listener, nil
}

// Apply state is stored outside programs.yml so staged changes cannot affect
// guardian's hash of the effective Supervisor configuration.
type appConfigRevision struct {
	Version uint64    `yaml:"version"`
	At      time.Time `yaml:"at"`
	Action  string    `yaml:"action"`
	Program *Program  `yaml:"program,omitempty"`
}

type appConfigRecord struct {
	History     []appConfigRevision `yaml:"history"`
	Running     uint64              `yaml:"running,omitempty"`
	Applying    uint64              `yaml:"applying,omitempty"`
	BeforeHash  string              `yaml:"before_hash,omitempty"`
	BeforeOrder []string            `yaml:"before_order,omitempty"`
	Failure     string              `yaml:"failure,omitempty"`
}

func (rec *appConfigRecord) beginApply(s *Supervisor) {
	rec.Applying = rec.latest().Version
	rec.BeforeHash = s.configurationHash()
	rec.BeforeOrder = nil
	for _, pg := range s.programs() {
		rec.BeforeOrder = append(rec.BeforeOrder, pg.Name)
	}
	rec.Failure = ""
}

func (rec *appConfigRecord) endApply() {
	rec.Applying = 0
	rec.BeforeHash = ""
	rec.BeforeOrder = nil
}

func (rec appConfigRecord) latest() appConfigRevision {
	if len(rec.History) == 0 {
		return appConfigRevision{}
	}
	return rec.History[len(rec.History)-1]
}

func (rec appConfigRecord) revision(version uint64) *Program {
	for i := len(rec.History) - 1; i >= 0; i-- {
		if rec.History[i].Version == version {
			return rec.History[i].Program
		}
	}
	return nil
}

func (rec appConfigRecord) append(p *Program, action string) appConfigRecord {
	revision := appConfigRevision{Version: rec.latest().Version + 1, At: time.Now().UTC(), Action: action, Program: p}
	rec.History = append(append([]appConfigRevision(nil), rec.History...), revision)
	rec.Failure = ""
	return rec
}

type configAPI struct {
	s            *Supervisor
	path         string
	instancePath string
	records      map[string]appConfigRecord // protected by s.opMu, including settings writes
	historyErr   error                      // protected by s.opMu after startup
}

func registerConfigAPI(r *mux.Router, s *Supervisor) error {
	api := &configAPI{s: s, path: filepath.Join(s.ConfigDir, "app-config-history.yml"), instancePath: activeConfigPath}
	if api.instancePath == "" {
		api.instancePath = filepath.Join(s.ConfigDir, "config.yml")
	}
	s.configAPI = api
	r.HandleFunc("/api/v1/settings", configAccess("", api.settings)).Methods(http.MethodGet, http.MethodPatch)
	r.HandleFunc("/api/v1/settings/listener/validate", configAccess("", api.validateListener)).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/settings/listener/apply", configAccess("", api.applyListener)).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/apps", api.historyAccess("apps:register", api.createApp)).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/apps/{id}/config", api.historyAccess("apps:configure", api.app)).Methods(http.MethodGet, http.MethodPatch, http.MethodDelete)
	r.HandleFunc("/api/v1/apps/{id}/config/apply", api.historyAccess("apps:configure", api.applyApp)).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/apps/{id}/config/history", api.historyAccess("apps:configure", api.appHistory)).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/apps/{id}/config/rollback", api.historyAccess("apps:configure", api.rollbackApp)).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/config/export", api.historyAccess("", api.export)).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/config/import/preview", configAccess("", api.importPreview)).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/config/import", configAccess("", api.importCommit)).Methods(http.MethodPost)
	return api.loadHistory(true)
}

func (api *configAPI) loadHistory(startup bool) (historyErr error) {
	defer func() { api.historyErr = historyErr }()
	if api.s.programLoadErr != nil {
		return errors.New("application configuration history unavailable until programs.yml is repaired")
	}
	api.records = make(map[string]appConfigRecord)
	if data, err := os.ReadFile(api.path); err == nil {
		if err := yaml.UnmarshalStrict(data, &api.records); err != nil {
			return errors.New("invalid application configuration history")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if api.records == nil {
		api.records = make(map[string]appConfigRecord)
	}
	if startup {
		if err := api.restoreInterruptedConfig(); err != nil {
			return err
		}
	}
	if err := api.reconcileEffective(); err != nil {
		return errors.New("could not persist current application configuration versions")
	}
	return nil
}

func (api *configAPI) historyAccess(scope string, handler http.HandlerFunc) http.HandlerFunc {
	return configAccess(scope, func(w http.ResponseWriter, r *http.Request) {
		api.s.opMu.Lock()
		err := api.historyErr
		api.s.opMu.Unlock()
		if err != nil {
			configError(w, http.StatusServiceUnavailable, "application configuration history is unavailable")
			return
		}
		handler(w, r)
	})
}

// appConfigVersions is used by the application status endpoints.
func (s *Supervisor) appConfigVersions(id string) (saved, running uint64) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.configAPI == nil || s.configAPI.historyErr != nil {
		if _, exists := s.getProcess(id); exists {
			return 1, 1
		}
		return 0, 0
	}
	rec := s.configAPI.record(id)
	return rec.latest().Version, rec.Running
}

func configAccess(scope string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity := controlIdentity(r)
		allowed := identity.Admin && (identity.Kind == "session" || identity.Kind == "local")
		if scope != "" {
			allowed = identity.allows(scope, mux.Vars(r)["id"])
		}
		if !allowed {
			configError(w, http.StatusForbidden, "configuration access denied")
			return
		}
		handler(w, r)
	}
}

func recentConfigSession(w http.ResponseWriter, r *http.Request) bool {
	identity := controlIdentity(r)
	if identity.Kind == "session" && time.Now().Before(identity.RecentUntil) {
		return true
	}
	configError(w, http.StatusForbidden, "recent administrator sign-in required")
	return false
}

func (api *configAPI) effective(id string) *Program {
	api.s.mu.RLock()
	defer api.s.mu.RUnlock()
	if pg, ok := api.s.pgMap[id]; ok {
		return &pg
	}
	return nil
}

func sameConfigProgram(left, right *Program) bool {
	if left == nil || right == nil {
		return left == right
	}
	// YAML normalizes empty and nil slices and includes the write-only fields.
	first, err1 := yaml.Marshal(left)
	second, err2 := yaml.Marshal(right)
	return err1 == nil && err2 == nil && string(first) == string(second)
}

// Compare with Supervisor on every access so legacy CRUD and reload invalidate
// stale versions. Unfinished transactions are recovered from the effective YAML.
func (api *configAPI) record(id string) appConfigRecord {
	rec := api.records[id]
	effective := api.effective(id)
	if rec.Applying != 0 {
		if sameConfigProgram(effective, rec.revision(rec.Applying)) {
			rec.Running = rec.Applying
			if effective == nil {
				rec.Running = 0
			}
		} else if rec.latest().Program == nil {
			rec.History = rec.History[:len(rec.History)-1]
			rec.Failure = "application deletion was interrupted"
		} else {
			rec.Failure = "application of the saved version was interrupted"
		}
		rec.endApply()
	}
	if !sameConfigProgram(rec.revision(rec.Running), effective) {
		rec = rec.append(effective, "external")
		rec.Running = 0
		if effective != nil {
			rec.Running = rec.latest().Version
		}
	}
	return rec
}

// A worker can exit after replacing programs.yml but before updating runtime.json.
// Restore the prior YAML only when this journal proves that exact runtime hash.
func (api *configAPI) restoreInterruptedConfig() error {
	if os.Getenv("GOPM_RECOVERY") != "1" {
		return nil
	}
	data, err := os.ReadFile(api.s.runtimeSnapshotPath())
	if err != nil {
		return nil // Supervisor validates the recovery file during startup.
	}
	var snapshot runtimeSnapshot
	if json.Unmarshal(data, &snapshot) != nil || snapshot.Version != 1 || snapshot.ConfigHash == api.s.configurationHash() {
		return nil
	}
	for id, rec := range api.records {
		if rec.Applying == 0 || rec.BeforeHash != snapshot.ConfigHash || !sameConfigProgram(api.effective(id), rec.revision(rec.Applying)) {
			continue
		}
		byName := make(map[string]Program)
		for _, pg := range api.s.programs() {
			byName[pg.Name] = pg
		}
		if prior := rec.revision(rec.Running); prior != nil {
			byName[id] = *prior
		} else {
			delete(byName, id)
		}
		previous := make([]Program, 0, len(rec.BeforeOrder))
		for _, name := range rec.BeforeOrder {
			if pg, exists := byName[name]; exists {
				previous = append(previous, pg)
			}
		}
		if len(previous) != len(byName) {
			continue
		}
		encoded, err := yaml.Marshal(previous)
		if err != nil {
			return errors.New("could not verify interrupted application configuration")
		}
		hash := sha256.Sum256(encoded)
		if hex.EncodeToString(hash[:]) != snapshot.ConfigHash {
			continue
		}
		if err := api.s.savePrograms(previous); err != nil {
			return errors.New("could not restore interrupted application configuration")
		}
		return api.s.loadDB()
	}
	return nil
}

// Record the effective versions before clients can observe them. Otherwise a
// later restart could reuse a version after an out-of-band YAML edit.
func (api *configAPI) reconcileEffective() error {
	next := api.copyRecords()
	for id := range next {
		next[id] = api.record(id)
	}
	for _, pg := range api.s.programs() {
		if _, exists := next[pg.Name]; !exists {
			next[pg.Name] = api.record(pg.Name)
		}
	}
	if reflect.DeepEqual(next, api.records) {
		return nil
	}
	return api.writeRecords(next)
}

func (api *configAPI) writeRecords(next map[string]appConfigRecord) error {
	data, err := yaml.Marshal(next)
	if err == nil {
		err = atomicSave(api.path, data)
	}
	if err == nil {
		api.records = next
	}
	return err
}

func (api *configAPI) copyRecords() map[string]appConfigRecord {
	next := make(map[string]appConfigRecord, len(api.records))
	for id, rec := range api.records {
		next[id] = rec
	}
	return next
}

func (api *configAPI) writeRecord(id string, rec appConfigRecord) error {
	next := api.copyRecords()
	next[id] = rec
	return api.writeRecords(next)
}

func configJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func configError(w http.ResponseWriter, status int, message string) {
	configJSON(w, status, map[string]string{"error": message})
}

func readConfigRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, configBodyLimit))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil {
		err = dec.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		configError(w, http.StatusRequestEntityTooLarge, "configuration request is too large")
	} else {
		configError(w, http.StatusBadRequest, "invalid configuration request")
	}
	return false
}

func requireConfigVersion(w http.ResponseWriter, supplied *uint64, actual uint64) bool {
	if supplied == nil {
		configError(w, http.StatusBadRequest, "version is required")
		return false
	}
	if *supplied != actual {
		configJSON(w, http.StatusConflict, map[string]any{"error": "configuration version changed", "version": actual})
		return false
	}
	return true
}

func (api *configAPI) lockWrite(w http.ResponseWriter, r *http.Request) bool {
	api.s.opMu.Lock()
	if !appWriteAuthorized(w, r) {
		api.s.opMu.Unlock()
		return false
	}
	if api.s.isDraining() {
		api.s.opMu.Unlock()
		configError(w, http.StatusServiceUnavailable, "server is draining")
		return false
	}
	return true
}

// A secret is never echoed. Each write explicitly keeps, replaces or clears it.
type secretEdit[T any] struct {
	Action string `json:"action"`
	Value  *T     `json:"value,omitempty"`
}

func (edit *secretEdit[T]) apply(dst *T) error {
	if edit == nil {
		return nil
	}
	switch edit.Action {
	case "keep":
		if edit.Value == nil {
			return nil
		}
	case "replace":
		if edit.Value != nil {
			*dst = *edit.Value
			return nil
		}
	case "clear":
		if edit.Value == nil {
			var zero T
			*dst = zero
			return nil
		}
	}
	return errors.New("invalid secret action or value")
}

type notificationPatch struct {
	Mode           *string               `json:"mode,omitempty"`
	PushoverToken  *secretEdit[string]   `json:"pushoverToken,omitempty"`
	PushoverUsers  *secretEdit[[]string] `json:"pushoverUsers,omitempty"`
	DingtalkGroups *secretEdit[[]struct {
		Secret  string   `json:"secret"`
		Mobiles []string `json:"mobiles"`
	}] `json:"dingtalkGroups,omitempty"`
}

func (patch *notificationPatch) apply(noti *Notifications, mode *string) error {
	if patch == nil {
		return nil
	}
	if patch.Mode != nil {
		if mode == nil || (*patch.Mode != "inherit" && *patch.Mode != "override" && *patch.Mode != "disabled") {
			return errors.New("invalid notification mode")
		}
		*mode = *patch.Mode
	}
	if err := patch.PushoverToken.apply(&noti.Pushover.ApiKey); err != nil {
		return err
	}
	if err := patch.PushoverUsers.apply(&noti.Pushover.Users); err != nil {
		return err
	}
	if edit := patch.DingtalkGroups; edit != nil {
		if err := edit.apply(&[]struct {
			Secret  string   `json:"secret"`
			Mobiles []string `json:"mobiles"`
		}{}); err != nil {
			return err
		}
		if edit.Action != "keep" {
			noti.Dingtalk.Groups = nil
			if edit.Value != nil {
				for _, group := range *edit.Value {
					noti.Dingtalk.Groups = append(noti.Dingtalk.Groups, struct {
						Secret  string   `yaml:"secret"`
						Mobiles []string `yaml:"mobile"`
					}{group.Secret, group.Mobiles})
				}
			}
		}
	}
	return validateNotificationConfig(*noti)
}

func validateNotificationConfig(noti Notifications) error {
	if len(noti.Pushover.Users) > 100 || len(noti.Dingtalk.Groups) > 100 {
		return errors.New("too many notification recipients")
	}
	for _, group := range noti.Dingtalk.Groups {
		if group.Secret == "" || len(group.Mobiles) > 100 {
			return errors.New("invalid dingtalk group")
		}
	}
	return nil
}

func notificationView(noti Notifications, mode string) map[string]any {
	if mode == "" {
		mode = "inherit"
		if noti.Pushover.ApiKey != "" || len(noti.Pushover.Users) > 0 || len(noti.Dingtalk.Groups) > 0 {
			mode = "override"
		}
	}
	return map[string]any{"mode": mode, "pushoverTokenConfigured": noti.Pushover.ApiKey != "", "pushoverUsersCount": len(noti.Pushover.Users), "dingtalkGroupsCount": len(noti.Dingtalk.Groups)}
}

type webhookPatch struct {
	Enabled *bool               `json:"enabled,omitempty"`
	Events  *[]string           `json:"events,omitempty"`
	Command *string             `json:"command,omitempty"`
	Timeout *int                `json:"timeout,omitempty"`
	Secret  *secretEdit[string] `json:"secret,omitempty"`
	Key     *secretEdit[string] `json:"key,omitempty"`
}

type appConfigPatch struct {
	DisplayName   *string               `json:"displayName,omitempty"`
	Command       *string               `json:"command,omitempty"`
	StopCommand   *string               `json:"stopCommand,omitempty"`
	Directory     *string               `json:"directory,omitempty"`
	User          *string               `json:"user,omitempty"`
	StartAuto     *bool                 `json:"startAuto,omitempty"`
	StartRetries  *int                  `json:"startRetries,omitempty"`
	StartSeconds  *int                  `json:"startSeconds,omitempty"`
	StopTimeout   *int                  `json:"stopTimeout,omitempty"`
	Environ       *secretEdit[[]string] `json:"environ,omitempty"`
	Notifications *notificationPatch    `json:"notifications,omitempty"`
	Webhook       *webhookPatch         `json:"webhook,omitempty"`
	Log           *LogPolicy            `json:"log,omitempty"`
	Jobs          *[]JobSpec            `json:"jobs,omitempty"`
}

func assignConfig[T any](dst *T, patch *T) {
	if patch != nil {
		*dst = *patch
	}
}

func (patch appConfigPatch) apply(pg *Program) error {
	assignConfig(&pg.DisplayName, patch.DisplayName)
	assignConfig(&pg.Command, patch.Command)
	assignConfig(&pg.StopCommand, patch.StopCommand)
	assignConfig(&pg.Dir, patch.Directory)
	assignConfig(&pg.User, patch.User)
	assignConfig(&pg.StartAuto, patch.StartAuto)
	assignConfig(&pg.StartRetries, patch.StartRetries)
	assignConfig(&pg.StartSeconds, patch.StartSeconds)
	assignConfig(&pg.StopTimeout, patch.StopTimeout)
	assignConfig(&pg.Log, patch.Log)
	assignConfig(&pg.Jobs, patch.Jobs)
	if err := patch.Environ.apply(&pg.Environ); err != nil {
		return err
	}
	if err := patch.Notifications.apply(&pg.Notifications, &pg.NotificationMode); err != nil {
		return err
	}
	if hook := patch.Webhook; hook != nil {
		if hook.Enabled != nil {
			pg.WebHook.Enabled = hook.Enabled
		} else if pg.WebHook.Enabled == nil && !pg.WebHook.isEnabled() {
			disabled := false
			pg.WebHook.Enabled = &disabled
		}
		assignConfig(&pg.WebHook.Events, hook.Events)
		assignConfig(&pg.WebHook.Command, hook.Command)
		assignConfig(&pg.WebHook.Timeout, hook.Timeout)
		if err := hook.Secret.apply(&pg.WebHook.Github.Secret); err != nil {
			return err
		}
		if err := hook.Key.apply(&pg.WebHook.Key); err != nil {
			return err
		}
	}
	return validateAppConfig(*pg)
}

func validateLogPolicy(policy LogPolicy) error {
	for _, bound := range []struct {
		value    *int
		name     string
		min, max int
	}{
		{policy.MaxSizeMB, "maxSizeMB", 1, 1024}, {policy.MaxAgeDays, "maxAgeDays", 0, 3650}, {policy.MaxBackups, "maxBackups", 0, 10000},
	} {
		if bound.value != nil && (*bound.value < bound.min || *bound.value > bound.max) {
			return fmt.Errorf("log %s must be between %d and %d", bound.name, bound.min, bound.max)
		}
	}
	return nil
}

func validAppConfigID(id string) bool {
	return id != "" && id != "." && id != ".." && id != "*" && id == strings.TrimSpace(id) && len(id) <= 128 && !strings.ContainsAny(id, "/\\") && strings.IndexFunc(id, unicode.IsControl) < 0
}

func validateAppConfig(pg Program) error {
	if err := pg.Check(); err != nil {
		return err
	}
	if strings.TrimSpace(pg.Command) == "" || strings.ContainsRune(pg.Command+pg.StopCommand+pg.Dir+pg.WebHook.Command, 0) {
		return errors.New("command is required and commands and directory cannot contain NUL")
	}
	if len(pg.DisplayName) > 256 || strings.IndexFunc(pg.DisplayName, unicode.IsControl) >= 0 {
		return errors.New("invalid display name")
	}
	if pg.User != "" {
		if err := managedcmd.CommandString(pg.Command).SetUser(pg.User); err != nil {
			return errors.New("execution user is invalid or unsupported on this host")
		}
	}
	seen := make(map[string]bool)
	for _, entry := range pg.Environ {
		key, _, ok := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if !ok || key == "" || strings.ContainsRune(entry, 0) || seen[key] {
			return errors.New("environment must contain unique NAME=value entries")
		}
		seen[key] = true
	}
	if err := validateNotificationConfig(pg.Notifications); err != nil {
		return err
	}
	switch pg.NotificationMode {
	case "", "inherit", "override", "disabled":
	default:
		return errors.New("invalid notification mode")
	}
	hook := pg.WebHook
	if hook.isEnabled() && (strings.TrimSpace(hook.Command) == "" || (hook.Github.Secret == "" && hook.Key == "") || (hook.Enabled != nil && len(hook.Events) == 0)) {
		return errors.New("enabled webhooks require a command, a credential and allowed events")
	}
	seen = make(map[string]bool)
	for _, event := range hook.Events {
		if event == "" || len(event) > 64 || strings.IndexFunc(event, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' }) >= 0 || seen[event] {
			return errors.New("invalid or duplicate webhook event")
		}
		seen[event] = true
	}
	return nil
}

func appConfigView(pg *Program) any {
	if pg == nil {
		return nil
	}
	return map[string]any{
		"appId": pg.Name, "displayName": pg.DisplayName, "command": pg.Command, "stopCommand": pg.StopCommand,
		"directory": pg.Dir, "user": pg.User, "startAuto": pg.StartAuto, "startRetries": pg.StartRetries,
		"startSeconds": pg.StartSeconds, "stopTimeout": pg.StopTimeout, "log": pg.Log, "jobs": pg.Jobs,
		"environ":       map[string]any{"configured": len(pg.Environ) > 0, "count": len(pg.Environ)},
		"notifications": notificationView(pg.Notifications, pg.NotificationMode),
		"webhook":       map[string]any{"enabled": pg.WebHook.isEnabled(), "events": pg.WebHook.Events, "command": pg.WebHook.Command, "timeout": pg.WebHook.Timeout, "secretConfigured": pg.WebHook.Github.Secret != "", "keyConfigured": pg.WebHook.Key != "", "legacy": pg.WebHook.Enabled == nil && pg.WebHook.Command != ""},
	}
}

func appRuntimeChanged(old, next *Program) bool {
	if old == nil || next == nil {
		return old != next
	}
	return old.Command != next.Command || old.StopCommand != next.StopCommand || old.Dir != next.Dir || old.User != next.User ||
		old.StartRetries != next.StartRetries || old.StartSeconds != next.StartSeconds || old.StopTimeout != next.StopTimeout || !reflect.DeepEqual(old.Environ, next.Environ)
}

func (api *configAPI) appResponse(id string, rec appConfigRecord) map[string]any {
	latest := rec.latest()
	status := "applied"
	if rec.Running != latest.Version {
		status = "pending"
	}
	if rec.Failure != "" {
		status = "failed"
	}
	process, exists := api.s.getProcess(id)
	state := "unregistered"
	desired := false
	if exists {
		state = string(process.State())
		desired = process.Desired() || process.IsRunning()
	}
	return map[string]any{"appId": id, "savedVersion": latest.Version, "runningVersion": rec.Running,
		"applyStatus": status, "applyError": rec.Failure, "processState": state,
		"needsRestart": desired && appRuntimeChanged(rec.revision(rec.Running), latest.Program), "config": appConfigView(latest.Program)}
}

type appConfigMutation struct {
	Version *uint64 `json:"version"`
	Mode    string  `json:"mode,omitempty"`
	appConfigPatch
}

func appConfigMode(w http.ResponseWriter, mode string, defaultApply bool) (apply, ok bool) {
	switch mode {
	case "":
		return defaultApply, true
	case "save":
		return false, true
	case "apply":
		return true, true
	default:
		configError(w, http.StatusBadRequest, "mode must be save or apply")
		return false, false
	}
}

func (api *configAPI) createApp(w http.ResponseWriter, r *http.Request) {
	var request struct {
		AppID string `json:"appId"`
		appConfigMutation
	}
	if !readConfigRequest(w, r, &request) {
		return
	}
	if !validAppConfigID(request.AppID) {
		configError(w, http.StatusBadRequest, "invalid appId")
		return
	}
	apply, ok := appConfigMode(w, request.Mode, true)
	if !ok || !api.lockWrite(w, r) {
		return
	}
	defer api.s.opMu.Unlock()
	rec := api.record(request.AppID)
	if rec.latest().Program != nil || api.effective(request.AppID) != nil {
		configError(w, http.StatusConflict, "application already exists")
		return
	}
	if request.Version != nil && !requireConfigVersion(w, request.Version, rec.latest().Version) {
		return
	}
	pg := Program{Name: request.AppID}
	if err := request.appConfigPatch.apply(&pg); err != nil {
		configError(w, http.StatusBadRequest, err.Error())
		return
	}
	api.saveApp(w, request.AppID, rec.append(&pg, "create"), apply, http.StatusCreated)
}

func (api *configAPI) app(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if r.Method == http.MethodGet {
		api.s.opMu.Lock()
		defer api.s.opMu.Unlock()
		rec := api.record(id)
		if rec.latest().Program == nil {
			configError(w, http.StatusNotFound, "application not found")
			return
		}
		configJSON(w, http.StatusOK, api.appResponse(id, rec))
		return
	}
	var req appConfigMutation
	if r.Method == http.MethodDelete && r.URL.Query().Has("version") {
		version, err := strconv.ParseUint(r.URL.Query().Get("version"), 10, 64)
		if err != nil {
			configError(w, http.StatusBadRequest, "invalid version")
			return
		}
		req.Version = &version
	} else if !readConfigRequest(w, r, &req) {
		return
	}
	apply, ok := appConfigMode(w, req.Mode, false)
	if !ok || !api.lockWrite(w, r) {
		return
	}
	defer api.s.opMu.Unlock()
	rec := api.record(id)
	if rec.latest().Program == nil {
		configError(w, http.StatusNotFound, "application not found")
		return
	}
	if !requireConfigVersion(w, req.Version, rec.latest().Version) {
		return
	}
	if r.Method == http.MethodDelete {
		api.deleteApp(w, id, rec)
		return
	}
	pg := *rec.latest().Program
	if err := req.appConfigPatch.apply(&pg); err != nil {
		configError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !sameConfigProgram(&pg, rec.latest().Program) {
		rec = rec.append(&pg, "save")
	}
	api.saveApp(w, id, rec, apply, http.StatusOK)
}

func (api *configAPI) deleteApp(w http.ResponseWriter, id string, rec appConfigRecord) {
	deleted := rec.append(nil, "delete")
	if api.effective(id) != nil {
		// Persist the intent first. A failed stop restores the prior saved record.
		deleted.beginApply(api.s)
		if err := api.writeRecord(id, deleted); err != nil {
			configError(w, http.StatusInternalServerError, "could not save application deletion")
			return
		}
		if err := api.s.deleteProgram(id, true); err != nil {
			_ = api.writeRecord(id, rec)
			configError(w, http.StatusConflict, "could not remove the running application")
			return
		}
		if err := api.s.snapshotIntent(); err != nil {
			log.Printf("gopm: could not save runtime intent after removing application: %v", err)
		}
	}
	deleted.endApply()
	deleted.Running = 0
	if err := api.writeRecord(id, deleted); err != nil {
		configError(w, http.StatusInternalServerError, "could not finalize application deletion")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api *configAPI) applyApp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version *uint64 `json:"version"`
	}
	if !readConfigRequest(w, r, &req) || !api.lockWrite(w, r) {
		return
	}
	defer api.s.opMu.Unlock()
	id := mux.Vars(r)["id"]
	rec := api.record(id)
	if rec.latest().Program == nil {
		configError(w, http.StatusNotFound, "application not found")
		return
	}
	if requireConfigVersion(w, req.Version, rec.latest().Version) {
		api.saveApp(w, id, rec, true, http.StatusOK)
	}
}

func (api *configAPI) appHistory(w http.ResponseWriter, r *http.Request) {
	api.s.opMu.Lock()
	defer api.s.opMu.Unlock()
	rec := api.record(mux.Vars(r)["id"])
	if len(rec.History) == 0 {
		configError(w, http.StatusNotFound, "application not found")
		return
	}
	history := make([]map[string]any, 0, len(rec.History))
	for i := len(rec.History) - 1; i >= 0; i-- {
		rev := rec.History[i]
		history = append(history, map[string]any{"version": rev.Version, "at": rev.At, "action": rev.Action, "config": appConfigView(rev.Program)})
	}
	configJSON(w, http.StatusOK, map[string]any{"history": history})
}

func (api *configAPI) rollbackApp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version       *uint64 `json:"version"`
		TargetVersion uint64  `json:"targetVersion"`
		Mode          string  `json:"mode,omitempty"`
	}
	if !readConfigRequest(w, r, &req) {
		return
	}
	apply, ok := appConfigMode(w, req.Mode, false)
	if !ok || !api.lockWrite(w, r) {
		return
	}
	defer api.s.opMu.Unlock()
	id := mux.Vars(r)["id"]
	rec := api.record(id)
	if !requireConfigVersion(w, req.Version, rec.latest().Version) {
		return
	}
	pg := rec.revision(req.TargetVersion)
	if pg == nil {
		configError(w, http.StatusNotFound, "configuration version not found")
		return
	}
	if err := validateAppConfig(*pg); err != nil {
		configError(w, http.StatusBadRequest, err.Error())
		return
	}
	api.saveApp(w, id, rec.append(pg, "rollback"), apply, http.StatusOK)
}

func (api *configAPI) saveApp(w http.ResponseWriter, id string, rec appConfigRecord, apply bool, status int) {
	latest := rec.latest()
	if apply && latest.Version != rec.Running {
		rec.beginApply(api.s)
	}
	if err := api.writeRecord(id, rec); err != nil {
		configError(w, http.StatusInternalServerError, "could not save application configuration")
		return
	}
	if rec.Applying != 0 {
		old := rec.revision(rec.Running)
		rec.Failure = api.setEffective(old, latest.Program)
		rec.endApply()
		if sameConfigProgram(latest.Program, api.effective(id)) {
			rec.Running = latest.Version
		}
		if err := api.writeRecord(id, rec); err != nil {
			configError(w, http.StatusInternalServerError, "could not finalize application status")
			return
		}
		if rec.Failure != "" {
			status = http.StatusConflict
		}
	}
	configJSON(w, status, api.appResponse(id, rec))
}

// s.opMu is held across the optimistic check, persistence and Supervisor apply.
func (api *configAPI) setEffective(old, next *Program) string {
	if api.s.programHookBusy(next.Name) {
		return "an application webhook is running"
	}
	process, _ := api.s.getProcess(next.Name)
	wantRunning := process != nil && process.Desired()
	if process != nil && !appRuntimeChanged(old, next) {
		programs := api.s.programs()
		for i := range programs {
			if programs[i].Name == next.Name {
				programs[i] = *next
				break
			}
		}
		if err := api.s.savePrograms(programs); err != nil {
			return "could not persist the effective application configuration"
		}
		api.s.mu.Lock()
		api.s.pgMap[next.Name] = *next
		process.options.Store(next)
		api.s.mu.Unlock()
	} else if err := api.s.replaceProgram(*next, true); err != nil {
		return "could not replace the application configuration"
	} else if wantRunning {
		updated, _ := api.s.getProcess(next.Name)
		deadline := time.Now().Add(4 * time.Second)
		finish := api.s.boundedControl(deadline.Add(10 * time.Second))
		defer finish()
		if !confirmApplicationStartup(updated, deadline) {
			if err := api.s.replaceProgram(*old, true); err != nil {
				api.s.failCleanup(err)
				return "application startup failed and the previous configuration could not be restored"
			}
			restored, _ := api.s.getProcess(next.Name)
			restored.Operate(StartEvent)
			if err := api.s.snapshotIntent(); err != nil {
				log.Printf("gopm: could not save runtime intent after restoring application configuration: %v", err)
			}
			return "application did not start with the saved configuration; previous version restored"
		}
	}
	if err := api.s.snapshotIntent(); err != nil {
		log.Printf("gopm: could not save runtime intent after applying application configuration: %v", err)
	}
	return ""
}

func confirmApplicationStartup(p *Process, deadline time.Time) bool {
	var since time.Time
	var pid int
	for time.Now().Before(deadline) {
		if p.State() == Fatal {
			return false
		}
		current := p.PID()
		if current != pid || current == 0 || p.State() != Running {
			pid, since = current, time.Now()
		} else if time.Since(since) >= 200*time.Millisecond {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func settingsVersion(config Configuration) uint64 {
	if config.Version == 0 {
		return 1
	}
	return config.Version
}

func writeInstanceConfig(path string, config Configuration) error {
	data, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	return atomicSave(path, data)
}

func (api *configAPI) persistSettings(config Configuration) error {
	config.Version = settingsVersion(config) + 1
	if err := writeInstanceConfig(api.instancePath, config); err != nil {
		return err
	}
	publishRuntimeConfig(config)
	return nil
}

func safeConfigEndpoint(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	return raw
}

func safeConfigMaster(raw string) string {
	if raw == "" || strings.ContainsAny(raw, "/@?# \t\r\n") {
		return ""
	}
	parsed, err := url.Parse("http://" + raw)
	if err != nil || parsed.Hostname() == "" {
		return ""
	}
	if port := parsed.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return ""
		}
	}
	return raw
}

func instanceSettingsView(config Configuration) map[string]any {
	return map[string]any{"version": settingsVersion(config), "name": config.Server.Name, "address": config.Server.Addr,
		"allowRemote": config.AllowRemote, "master": safeConfigMaster(config.Server.Master), "clientURL": safeConfigEndpoint(config.Client.ServerURL),
		"log": config.Log, "notifications": notificationView(config.Notifications, "global"),
		"pendingListener": config.PendingListen, "listenerError": config.ListenError, "listenerApplyAvailable": guardianEnabled()}
}

type settingsPatch struct {
	Version       *uint64            `json:"version"`
	Name          *string            `json:"name,omitempty"`
	Address       *string            `json:"address,omitempty"`
	AllowRemote   *bool              `json:"allowRemote,omitempty"`
	Master        *string            `json:"master,omitempty"`
	ClientURL     *string            `json:"clientURL,omitempty"`
	Log           *LogPolicy         `json:"log,omitempty"`
	Notifications *notificationPatch `json:"notifications,omitempty"`
}

func (api *configAPI) settings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		configJSON(w, http.StatusOK, instanceSettingsView(runtimeConfigSnapshot()))
		return
	}
	var req settingsPatch
	if !readConfigRequest(w, r, &req) || !api.lockWrite(w, r) {
		return
	}
	defer api.s.opMu.Unlock()
	current := runtimeConfigSnapshot()
	if !requireConfigVersion(w, req.Version, settingsVersion(current)) {
		return
	}
	next := current
	assignConfig(&next.Server.Name, req.Name)
	assignConfig(&next.Server.Master, req.Master)
	assignConfig(&next.Client.ServerURL, req.ClientURL)
	assignConfig(&next.Log, req.Log)
	if err := req.Notifications.apply(&next.Notifications, nil); err != nil {
		configError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateSettings(next); err != nil {
		configError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Address != nil || req.AllowRemote != nil {
		plan := StagedListener{Address: current.Server.Addr, AllowRemote: current.AllowRemote}
		if current.PendingListen != nil {
			plan = *current.PendingListen
		}
		assignConfig(&plan.Address, req.Address)
		assignConfig(&plan.AllowRemote, req.AllowRemote)
		if plan.AllowRemote && !recentConfigSession(w, r) {
			return
		}
		if err := stageConfigListener(r.Context(), &next, plan); err != nil {
			configError(w, http.StatusConflict, err.Error())
			return
		}
	}
	if err := api.persistSettings(next); err != nil {
		configError(w, http.StatusInternalServerError, "could not save instance settings")
		return
	}
	configJSON(w, http.StatusOK, instanceSettingsView(runtimeConfigSnapshot()))
}

func validateSettings(config Configuration) error {
	if len(config.Server.Name) > 256 || strings.IndexFunc(config.Server.Name, unicode.IsControl) >= 0 {
		return errors.New("invalid instance name")
	}
	if config.Server.Master != "" && safeConfigMaster(config.Server.Master) == "" {
		return errors.New("distributed master must be a host with an optional port")
	}
	if config.Client.ServerURL != "" {
		parsed, err := url.Parse(config.Client.ServerURL)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || safeConfigEndpoint(config.Client.ServerURL) == "" {
			return errors.New("client URL must be an HTTP or HTTPS URL without credentials or query parameters")
		}
	}
	if err := validateLogPolicy(config.Log); err != nil {
		return err
	}
	return validateNotificationConfig(config.Notifications)
}

func checkConfigListener(ctx context.Context, current Configuration, plan StagedListener) error {
	host, port, err := net.SplitHostPort(plan.Address)
	p, portErr := strconv.Atoi(port)
	ip := net.ParseIP(host)
	if err != nil || portErr != nil || p < 1 || p > 65535 || (host != "" && host != "localhost" && ip == nil) {
		return errors.New("listener must use an IP address or localhost and a port from 1 to 65535")
	}
	if !plan.AllowRemote && host != "localhost" && !ip.IsLoopback() {
		return errors.New("a non-loopback listener requires allowRemote")
	}
	if plan.Address == current.Server.Addr {
		return nil
	}
	currentHost, currentPort, currentErr := net.SplitHostPort(current.Server.Addr)
	if currentErr == nil && currentPort == port {
		currentIP := net.ParseIP(currentHost)
		// Overlapping binds are checked by the replacement worker after the
		// guardian releases the old listener.
		if host == "" || currentHost == "" || ip.IsUnspecified() || currentIP.IsUnspecified() ||
			(ip != nil && ip.Equal(currentIP)) || (host == "localhost" && currentIP.IsLoopback()) ||
			(currentHost == "localhost" && ip.IsLoopback()) {
			return nil
		}
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", plan.Address)
	if err != nil {
		return errors.New("candidate listener is unavailable")
	}
	return listener.Close()
}

func stageConfigListener(ctx context.Context, next *Configuration, plan StagedListener) error {
	if next.PendingListen != nil && next.PendingListen.Armed {
		return errors.New("listener handoff is in progress")
	}
	next.ListenError = ""
	if plan.Address == next.Server.Addr && plan.AllowRemote == next.AllowRemote {
		next.PendingListen = nil
		return nil
	}
	if err := checkConfigListener(ctx, *next, plan); err != nil {
		return err
	}
	next.PendingListen = &plan
	return nil
}

func (api *configAPI) validateListener(w http.ResponseWriter, r *http.Request) {
	var plan StagedListener
	if !readConfigRequest(w, r, &plan) {
		return
	}
	if err := checkConfigListener(r.Context(), runtimeConfigSnapshot(), plan); err != nil {
		configError(w, http.StatusConflict, err.Error())
		return
	}
	configJSON(w, http.StatusOK, map[string]bool{"available": true})
}

func (api *configAPI) applyListener(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version *uint64 `json:"version"`
	}
	if !readConfigRequest(w, r, &req) || !api.lockWrite(w, r) {
		return
	}
	defer api.s.opMu.Unlock()
	config := runtimeConfigSnapshot()
	if !requireConfigVersion(w, req.Version, settingsVersion(config)) {
		return
	}
	if !guardianEnabled() || config.PendingListen == nil || config.PendingListen.Armed {
		configError(w, http.StatusConflict, "an unarmed staged listener and guardian mode are required")
		return
	}
	plan := *config.PendingListen
	if (plan.AllowRemote || controlIdentity(r).Kind != "local") && !recentConfigSession(w, r) {
		return
	}
	if err := checkConfigListener(r.Context(), config, plan); err != nil {
		configError(w, http.StatusConflict, err.Error())
		return
	}
	api.s.restartLocked(w, &config)
}

type configBundle struct {
	Redacted bool           `yaml:"redacted,omitempty"`
	Settings *Configuration `yaml:"settings,omitempty"`
	Programs []Program      `yaml:"programs,omitempty"`
}

func (api *configAPI) export(w http.ResponseWriter, r *http.Request) {
	api.s.opMu.Lock()
	defer api.s.opMu.Unlock()
	config := runtimeConfigSnapshot()
	config.Server.HttpAuth.Enabled = false
	config.Server.HttpAuth.User = ""
	config.Server.HttpAuth.Password = ""
	config.Server.HttpAuth.Compatibility = false
	config.Server.Master = safeConfigMaster(config.Server.Master)
	config.Client.ServerURL = safeConfigEndpoint(config.Client.ServerURL)
	config.Notifications = Notifications{}
	config.PendingListen = nil
	config.ListenError = ""
	config.Version = 0
	bundle := configBundle{Redacted: true, Settings: &config}
	ids := make(map[string]bool)
	for id := range api.records {
		ids[id] = true
	}
	for _, pg := range api.s.programs() {
		ids[pg.Name] = true
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	for _, id := range ordered {
		if pg := api.record(id).latest().Program; pg != nil {
			redacted := *pg
			redacted.Environ = nil
			redacted.Notifications = Notifications{}
			redacted.WebHook.Github.Secret = ""
			redacted.WebHook.Key = ""
			bundle.Programs = append(bundle.Programs, redacted)
		}
	}
	data, err := yaml.Marshal(bundle)
	if err != nil {
		configError(w, http.StatusInternalServerError, "could not export configuration")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="gopm-config.yml"`)
	_, _ = w.Write(data)
}

type configImportRequest struct {
	YAML            string            `json:"yaml"`
	Resource        string            `json:"resource,omitempty"`
	Versions        map[string]uint64 `json:"versions,omitempty"`
	SettingsVersion *uint64           `json:"settingsVersion,omitempty"`
}

func readConfigBundle(raw string) (configBundle, error) {
	var bundle configBundle
	if strings.TrimSpace(raw) == "" {
		return bundle, errors.New("YAML is required")
	}
	var shape any
	decoder := yaml.NewDecoder(strings.NewReader(raw))
	decoder.SetStrict(true)
	if err := decoder.Decode(&shape); err != nil || decoder.Decode(new(any)) != io.EOF {
		return bundle, errors.New("invalid or duplicate YAML configuration fields")
	}
	switch root := shape.(type) {
	case []any:
		if err := yaml.UnmarshalStrict([]byte(raw), &bundle.Programs); err == nil {
			return bundle, nil
		}
	case map[any]any:
		if _, ok := root["programs"]; ok || root["settings"] != nil || root["redacted"] != nil {
			if err := yaml.UnmarshalStrict([]byte(raw), &bundle); err == nil && (bundle.Settings != nil || bundle.Programs != nil) {
				return bundle, nil
			}
		} else {
			settings := defaultConfiguration()
			if err := yaml.UnmarshalStrict([]byte(raw), &settings); err == nil && len(root) > 0 {
				if _, explicit := root["allow_remote"]; !explicit {
					settings.AllowRemote = externallyBoundListener(settings.Server.Addr)
				}
				bundle.Settings = &settings
				return bundle, nil
			}
		}
	}
	return configBundle{}, errors.New("invalid gopm configuration YAML")
}

type configImportChange struct {
	AppID   string `json:"appId"`
	Version uint64 `json:"version"`
	Action  string `json:"action"`
	Config  any    `json:"config"`
	Error   string `json:"error,omitempty"`
	program Program
}

func (api *configAPI) importChanges(bundle configBundle) []configImportChange {
	changes := make([]configImportChange, 0, len(bundle.Programs))
	seen := make(map[string]bool)
	for _, program := range bundle.Programs {
		rec := api.record(program.Name)
		old := rec.latest()
		change := configImportChange{AppID: program.Name, Version: old.Version, Action: "create"}
		if old.Program != nil {
			change.Action = "update"
		}
		if bundle.Redacted && old.Program != nil {
			program.Environ = old.Program.Environ
			program.Notifications = old.Program.Notifications
			program.WebHook.Github.Secret = old.Program.WebHook.Github.Secret
			program.WebHook.Key = old.Program.WebHook.Key
		}
		if sameConfigProgram(old.Program, &program) {
			change.Action = "unchanged"
		}
		if !validAppConfigID(program.Name) || seen[program.Name] {
			change.Error = "invalid or duplicate application ID"
		} else if err := validateAppConfig(program); err != nil {
			change.Error = err.Error()
		}
		seen[program.Name] = true
		change.Config = appConfigView(&program)
		change.program = program
		changes = append(changes, change)
	}
	return changes
}

func importSettings(ctx context.Context, current Configuration, bundle configBundle) (Configuration, error) {
	next := *bundle.Settings
	if next.Server.Addr == "" {
		next.Server.Addr = current.Server.Addr
		next.AllowRemote = current.AllowRemote
	}
	plan := StagedListener{Address: next.Server.Addr, AllowRemote: next.AllowRemote}
	next.Server.HttpAuth = current.Server.HttpAuth
	next.Server.Addr = current.Server.Addr
	next.AllowRemote = current.AllowRemote
	next.PendingListen = current.PendingListen
	next.ListenError = current.ListenError
	next.Version = current.Version
	if bundle.Redacted {
		next.Notifications = current.Notifications
	}
	if err := validateSettings(next); err != nil {
		return next, err
	}
	return next, stageConfigListener(ctx, &next, plan)
}

func (api *configAPI) importPreview(w http.ResponseWriter, r *http.Request) {
	api.importConfig(w, r, true)
}
func (api *configAPI) importCommit(w http.ResponseWriter, r *http.Request) {
	api.importConfig(w, r, false)
}

func (api *configAPI) importConfig(w http.ResponseWriter, r *http.Request, preview bool) {
	var req configImportRequest
	if !readConfigRequest(w, r, &req) {
		return
	}
	bundle, err := readConfigBundle(req.YAML)
	if err != nil {
		configError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !api.lockWrite(w, r) {
		return
	}
	defer api.s.opMu.Unlock()
	if api.historyErr != nil && bundle.Programs != nil && (preview || req.Resource != "settings") {
		configError(w, http.StatusServiceUnavailable, "application configuration history is unavailable")
		return
	}
	changes := api.importChanges(bundle)
	result := map[string]any{"apps": changes}
	if preview {
		if bundle.Settings != nil {
			next, err := importSettings(r.Context(), runtimeConfigSnapshot(), bundle)
			result["settings"] = instanceSettingsView(next)
			if err != nil {
				result["settingsError"] = err.Error()
			}
		}
		configJSON(w, http.StatusOK, result)
		return
	}
	resource := req.Resource
	if resource == "" && (bundle.Settings == nil || bundle.Programs == nil) {
		resource = "apps"
		if bundle.Settings != nil {
			resource = "settings"
		}
	}
	switch resource {
	case "apps":
		if bundle.Programs == nil {
			configError(w, http.StatusBadRequest, "import contains no application YAML")
			return
		}
		next := api.copyRecords()
		for i, change := range changes {
			if change.Error != "" {
				configJSON(w, http.StatusBadRequest, result)
				return
			}
			version, ok := req.Versions[change.AppID]
			if !ok {
				configError(w, http.StatusBadRequest, "each imported application requires its preview version")
				return
			}
			if !requireConfigVersion(w, &version, change.Version) {
				return
			}
			if change.Action != "unchanged" {
				rec := next[change.AppID].append(&change.program, "import")
				next[change.AppID] = rec
				changes[i].Version = rec.latest().Version
			}
		}
		if err := api.writeRecords(next); err != nil {
			configError(w, http.StatusInternalServerError, "could not save imported application drafts")
			return
		}
	case "settings":
		if bundle.Settings == nil {
			configError(w, http.StatusBadRequest, "import contains no instance settings")
			return
		}
		current := runtimeConfigSnapshot()
		if !requireConfigVersion(w, req.SettingsVersion, settingsVersion(current)) {
			return
		}
		next, err := importSettings(r.Context(), current, bundle)
		if err != nil {
			configError(w, http.StatusBadRequest, err.Error())
			return
		}
		if next.PendingListen != nil && next.PendingListen.AllowRemote && !recentConfigSession(w, r) {
			return
		}
		if err := api.persistSettings(next); err != nil {
			configError(w, http.StatusInternalServerError, "could not save imported instance settings")
			return
		}
		result["settings"] = instanceSettingsView(runtimeConfigSnapshot())
	default:
		configError(w, http.StatusBadRequest, "resource must select apps or settings for a combined import")
		return
	}
	configJSON(w, http.StatusOK, result)
}
