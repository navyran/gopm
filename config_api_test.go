package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

func configTestServer(t *testing.T) (*Supervisor, *mux.Router) {
	t.Helper()
	root := t.TempDir()
	oldPath, oldHome, oldLive := activeConfigPath, defaultGopmDir, liveConfiguration.Load()
	activeConfigPath, defaultGopmDir = filepath.Join(root, "config.yml"), root
	publishRuntimeConfig(defaultConfiguration())
	t.Cleanup(func() {
		activeConfigPath, defaultGopmDir = oldPath, oldHome
		liveConfiguration.Store(oldLive)
	})
	return configTestLoad(t, root)
}

func configTestLoad(t *testing.T, root string) (*Supervisor, *mux.Router) {
	t.Helper()
	s := &Supervisor{
		ConfigDir: root, pgMap: make(map[string]Program), procMap: make(map[string]*Process),
		eventB: NewWriteBroadcaster(4 * 1024),
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
		for _, p := range s.procs() {
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		}
		s.eventB.CloseWriters()
	})
	if err := s.loadDB(); err != nil {
		t.Fatal(err)
	}
	r := mux.NewRouter()
	if err := registerConfigAPI(r, s); err != nil {
		t.Fatal(err)
	}
	return s, r
}

var configTestLocal = controlPrincipal{Kind: "local", Admin: true}

func configTestRequest(router http.Handler, identity controlPrincipal, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r = r.WithContext(context.WithValue(r.Context(), controlContextKey{}, identity))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func configTestDo(t *testing.T, router http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	w := configTestRequest(router, configTestLocal, method, path, body)
	if w.Code != status {
		t.Fatalf("%s %s got %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	return w
}

func configTestJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func checkConfigVersions(t *testing.T, w *httptest.ResponseRecorder, saved, running uint64, status string) {
	t.Helper()
	var result struct {
		Saved   uint64 `json:"savedVersion"`
		Running uint64 `json:"runningVersion"`
		Status  string `json:"applyStatus"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Saved != saved || result.Running != running || result.Status != status {
		t.Fatalf("configuration versions want (%d, %d, %q): %s (%v)", saved, running, status, w.Body, err)
	}
}

func TestConfigAPIDraftsRollbackRedactionAndRecovery(t *testing.T) {
	s, router := configTestServer(t)
	const app = "/api/v1/apps/alpha/config"
	created := configTestDo(t, router, "POST", "/api/v1/apps", `{"appId":"alpha","command":"old-command","displayName":"Alpha","stopCommand":"old-stop","environ":{"action":"replace","value":["CONFIG_TEST_ENV=first-secret"]},"notifications":{"mode":"override","pushoverToken":{"action":"replace","value":"push-secret"},"pushoverUsers":{"action":"replace","value":["push-user"]},"dingtalkGroups":{"action":"replace","value":[{"secret":"ding-secret","mobiles":["private-mobile"]}]}},"webhook":{"enabled":true,"events":["push"],"command":"old-hook","secret":{"action":"replace","value":"hook-secret"},"key":{"action":"replace","value":"hook-key"}},"log":{"daily":false,"maxAgeDays":3}}`, http.StatusCreated)
	checkConfigVersions(t, created, 1, 1, "applied")
	process, _ := s.getProcess("alpha")
	originalHash := s.configurationHash()
	draft := configTestDo(t, router, "PATCH", app, `{"version":1,"command":"new-command","environ":{"action":"clear"}}`, http.StatusOK)
	checkConfigVersions(t, draft, 2, 1, "pending")
	if s.configurationHash() != originalHash || process.Command != "old-command" {
		t.Fatal("saving a draft changed effective configuration")
	}
	configTestDo(t, router, "PATCH", app, `{"version":1,"mode":"apply","command":"stale-command"}`, http.StatusConflict)
	applied := configTestDo(t, router, "POST", app+"/apply", `{"version":2}`, http.StatusOK)
	checkConfigVersions(t, applied, 2, 2, "applied")
	restarted, _ := s.getProcess("alpha")
	if restarted == process || restarted.Command != "new-command" || len(restarted.Environ) != 0 {
		t.Fatal("effective application did not receive the saved command and environment change")
	}
	rolled := configTestDo(t, router, "POST", app+"/rollback", `{"version":2,"targetVersion":1,"mode":"apply"}`, http.StatusOK)
	checkConfigVersions(t, rolled, 3, 3, "applied")
	metadata := configTestDo(t, router, "PATCH", app, `{"version":3,"mode":"apply","displayName":"Updated display"}`, http.StatusOK)
	checkConfigVersions(t, metadata, 4, 4, "applied")
	current, _ := s.getProcess("alpha")
	if current == restarted || current.configuredProgram().DisplayName != "Updated display" || current.Name != "alpha" {
		t.Fatal("rollback or display name was not applied")
	}
	configTestDo(t, router, "PATCH", app, `{"version":4,"mode":"apply","log":{"daily":false,"maxBackups":2}}`, http.StatusOK)
	withLog, _ := s.getProcess("alpha")
	if withLog != current || withLog.configuredProgram().Log.MaxBackups == nil || *withLog.configuredProgram().Log.MaxBackups != 2 {
		t.Fatal("log policy update must preserve the current process instance")
	}
	history := configTestDo(t, router, "GET", app+"/history", "", http.StatusOK)
	export := configTestDo(t, router, "GET", "/api/v1/config/export", "", http.StatusOK)
	for _, response := range []*httptest.ResponseRecorder{created, draft, applied, rolled, metadata, history, export} {
		for _, secret := range []string{"CONFIG_TEST_ENV", "first-secret", "push-secret", "push-user", "ding-secret", "private-mobile", "hook-secret", "hook-key"} {
			if bytes.Contains(response.Body.Bytes(), []byte(secret)) {
				t.Fatalf("response exposed %s", secret)
			}
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, recoveredRouter := configTestLoad(t, s.ConfigDir)
	checkConfigVersions(t, configTestDo(t, recoveredRouter, "GET", app, "", http.StatusOK), 5, 5, "applied")
	p, _ := recovered.getProcess("alpha")
	if len(p.Environ) != 1 || p.Environ[0] != "CONFIG_TEST_ENV=first-secret" {
		t.Fatal("rollback did not restore write-only environment")
	}
	configTestDo(t, recoveredRouter, "DELETE", app+"?version=5", "", http.StatusNoContent)
	configTestDo(t, recoveredRouter, "GET", app, "", http.StatusNotFound)
	checkConfigVersions(t, configTestDo(t, recoveredRouter, "POST", app+"/rollback", `{"version":6,"targetVersion":5,"mode":"apply"}`, http.StatusOK), 7, 7, "applied")
}

func TestConfigAPIScopesAndConcurrentVersions(t *testing.T) {
	s, router := configTestServer(t)
	const app = "/api/v1/apps/alpha/config"
	configTestDo(t, router, "POST", "/api/v1/apps", `{"appId":"alpha","command":"old"}`, http.StatusCreated)
	key := controlPrincipal{Kind: "key", Scopes: []string{"apps:configure"}, Apps: []string{"other"}}
	for _, path := range []string{app, app + "/history", "/api/v1/settings", "/api/v1/config/export"} {
		if w := configTestRequest(router, key, "GET", path, ""); w.Code != http.StatusForbidden {
			t.Fatalf("scoped key %s: %d", path, w.Code)
		}
	}
	key.Apps = []string{"alpha"}
	if w := configTestRequest(router, key, "GET", app, ""); w.Code != http.StatusOK {
		t.Fatalf("app-scoped config access: %d", w.Code)
	}
	if w := configTestRequest(router, key, "POST", "/api/v1/apps", `{"appId":"new","command":"command"}`); w.Code != http.StatusForbidden {
		t.Fatalf("configure key registered without apps:register: %d", w.Code)
	}
	key.Scopes = []string{"apps:register"}
	if w := configTestRequest(router, key, "POST", "/api/v1/apps", `{"appId":"new","command":"command"}`); w.Code != http.StatusCreated {
		t.Fatalf("registration key: %d", w.Code)
	}

	var group sync.WaitGroup
	codes := make(chan int, 2)
	payloads := []string{`{"version":1,"command":"first"}`, `{"version":1,"command":"second"}`}
	for _, body := range payloads {
		group.Go(func() { codes <- configTestRequest(router, configTestLocal, "PATCH", app, body).Code })
	}
	group.Wait()
	first, second := <-codes, <-codes
	if first+second != http.StatusOK+http.StatusConflict || first == second {
		t.Fatalf("concurrent save returned %d, %d", first, second)
	}
	if err := s.addOrUpdateProgram(Program{Name: "alpha", Command: "external"}); err != nil {
		t.Fatal(err)
	}
	configTestDo(t, router, "POST", app+"/apply", `{"version":2}`, http.StatusConflict)
	checkConfigVersions(t, configTestDo(t, router, "GET", app, "", http.StatusOK), 3, 3, "applied")
	if saved, running := s.appConfigVersions("alpha"); saved != 3 || running != 3 {
		t.Fatalf("status integration returned %d, %d", saved, running)
	}
}

func TestConfigAPIApplyFailurePreservesPriorVersion(t *testing.T) {
	s, router := configTestServer(t)
	const app = "/api/v1/apps/alpha/config"
	body := configTestJSON(t, map[string]any{"appId": "alpha", "command": appFixtureIdleCommand(t), "stopTimeout": 1})
	configTestDo(t, router, "POST", "/api/v1/apps", body, http.StatusCreated)
	p, _ := s.getProcess("alpha")
	p.Operate(StartEvent)
	if !confirmApplicationStartup(p, time.Now().Add(3*time.Second)) {
		t.Fatal("test application did not start")
	}
	w := configTestDo(t, router, "PATCH", app, `{"version":1,"mode":"apply","directory":"path-which-does-not-exist"}`, http.StatusConflict)
	checkConfigVersions(t, w, 2, 1, "failed")
	p, _ = s.getProcess("alpha")
	if p.Dir != "" || !confirmApplicationStartup(p, time.Now().Add(3*time.Second)) {
		t.Fatalf("prior application version was not restarted: %s", w.Body)
	}
}

func TestConfigAPIImportPreviewAndSettingsPersistence(t *testing.T) {
	s, router := configTestServer(t)
	config := runtimeConfigSnapshot()
	config.Server.HttpAuth.Enabled = true
	config.Server.HttpAuth.User = "operator"
	config.Server.HttpAuth.Password = "legacy-password-marker"
	config.Server.HttpAuth.Compatibility = true
	publishRuntimeConfig(config)
	configTestDo(t, router, "PATCH", "/api/v1/settings", `{"version":1,"name":"instance","master":"127.0.0.1:11313","notifications":{"pushoverToken":{"action":"replace","value":"instance-token-marker"}}}`, http.StatusOK)
	configTestDo(t, router, "PATCH", "/api/v1/settings", `{"version":1,"name":"stale"}`, http.StatusConflict)
	current, err := readConf(activeConfigPath)
	if err != nil || current.Server.Name != "instance" || current.Server.Master != "127.0.0.1:11313" || !current.Server.HttpAuth.Compatibility {
		t.Fatalf("instance settings did not persist (%v)", err)
	}
	legacy := "- name: new\n  command: command\n  environ:\n    - CONFIG_TEST=hidden-value\n"
	preview := configTestDo(t, router, "POST", "/api/v1/config/import/preview", configTestJSON(t, map[string]any{"yaml": legacy}), http.StatusOK)
	if strings.Contains(preview.Body.String(), "hidden-value") || !strings.Contains(preview.Body.String(), `"action":"create"`) {
		t.Fatalf("invalid preview: %s", preview.Body)
	}
	if _, err := os.Stat(s.configAPI.path); !os.IsNotExist(err) {
		t.Fatalf("preview wrote application history: %v", err)
	}
	configTestDo(t, router, "POST", "/api/v1/config/import", configTestJSON(t, map[string]any{"yaml": legacy, "versions": map[string]int{"new": 0}}), http.StatusOK)
	checkConfigVersions(t, configTestDo(t, router, "GET", "/api/v1/apps/new/config", "", http.StatusOK), 1, 0, "pending")
	settings := "server:\n  name: imported\n  addr: 127.0.0.1:11313\n  httpauth:\n    enabled: false\n    username: wrong\n    password: incoming-password-marker\n"
	configTestDo(t, router, "POST", "/api/v1/config/import", configTestJSON(t, map[string]any{"yaml": settings, "settingsVersion": 2}), http.StatusOK)
	current, err = readConf(activeConfigPath)
	if err != nil || current.Server.Name != "imported" || current.Server.HttpAuth != config.Server.HttpAuth {
		t.Fatalf("import replaced authentication or did not persist (%v)", err)
	}
	export := configTestDo(t, router, "GET", "/api/v1/config/export", "", http.StatusOK)
	for _, secret := range []string{"legacy-password-marker", "incoming-password-marker", "instance-token-marker", "hidden-value"} {
		if strings.Contains(export.Body.String(), secret) {
			t.Fatalf("export exposed %s", secret)
		}
	}
	configTestDo(t, router, "POST", "/api/v1/config/import/preview", configTestJSON(t, map[string]any{"yaml": export.Body.String()}), http.StatusOK)
}

func TestConfigAPIRecoversInterruptedApplyAgainstRuntimeHash(t *testing.T) {
	s, router := configTestServer(t)
	const app = "/api/v1/apps/alpha/config"
	configTestDo(t, router, "POST", "/api/v1/apps", `{"appId":"alpha","command":"previous"}`, http.StatusCreated)
	configTestDo(t, router, "POST", "/api/v1/apps", `{"appId":"second","command":"other"}`, http.StatusCreated)
	configTestDo(t, router, "PATCH", app, `{"version":1,"command":"candidate"}`, http.StatusOK)
	originalHash := s.configurationHash()
	s.opMu.Lock()
	rec := s.configAPI.record("alpha")
	rec.beginApply(s)
	err := s.configAPI.writeRecord("alpha", rec)
	if err == nil {
		err = s.replaceProgram(*rec.latest().Program, true)
	}
	s.opMu.Unlock()
	if err != nil || s.configurationHash() == originalHash {
		t.Fatalf("could not simulate interrupted application commit (%v)", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPM_RECOVERY", "1")
	recovered, recoveredRouter := configTestLoad(t, s.ConfigDir)
	if restored, err := recovered.restoreIntent(); err != nil || !restored || recovered.configurationHash() != originalHash {
		t.Fatalf("guardian recovery with interrupted configuration returned restored=%t, err=%v", restored, err)
	}
	checkConfigVersions(t, configTestDo(t, recoveredRouter, "GET", app, "", http.StatusOK), 2, 1, "failed")
}

func TestConfigAPISaveFailurePreservesVersions(t *testing.T) {
	s, router := configTestServer(t)
	const app = "/api/v1/apps/alpha/config"
	configTestDo(t, router, "POST", "/api/v1/apps", `{"appId":"alpha","command":"previous"}`, http.StatusCreated)
	s.configAPI.path = s.ConfigDir
	configTestDo(t, router, "PATCH", app, `{"version":1,"command":"uncommitted"}`, http.StatusInternalServerError)
	checkConfigVersions(t, configTestDo(t, router, "GET", app, "", http.StatusOK), 1, 1, "applied")
	s.configAPI.instancePath = s.ConfigDir
	configTestDo(t, router, "PATCH", "/api/v1/settings", `{"version":1,"name":"uncommitted"}`, http.StatusInternalServerError)
	if settingsVersion(runtimeConfigSnapshot()) != 1 || runtimeConfigSnapshot().Server.Name != "" {
		t.Fatal("failed settings write changed current settings")
	}
}

func configTestBoundAddress(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

func TestConfigAPILogPolicyKeepsExistingRotationDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	daily := false
	maxBackups := 3
	out := newPolicyLog(path, LogPolicy{MaxBackups: &maxBackups}.withOverrides(LogPolicy{Daily: &daily}))
	defer out.Close()
	clock := time.Now()
	out.now = func() time.Time { return clock }
	if _, err := out.Write([]byte("first day\n")); err != nil {
		t.Fatal(err)
	}
	clock = clock.AddDate(0, 0, 1)
	if _, err := out.Write([]byte("second day\n")); err != nil {
		t.Fatal(err)
	}
	if out.logger.MaxAge != 14 || out.logger.MaxBackups != 3 {
		t.Fatal("log policy did not preserve inherited defaults")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "first day\nsecond day\n" {
		t.Fatalf("log policy did not disable daily rollover (%v)", err)
	}
}

func TestConfigAPIListenerValidationAndFallback(t *testing.T) {
	_, router := configTestServer(t)
	occupied := configTestBoundAddress(t)
	defer occupied.Close()
	body := configTestJSON(t, map[string]any{"address": occupied.Addr().String()})
	configTestDo(t, router, "POST", "/api/v1/settings/listener/validate", body, http.StatusConflict)
	candidate := configTestBoundAddress(t)
	candidateAddress := candidate.Addr().String()
	candidate.Close()
	previous := configTestBoundAddress(t)
	config := runtimeConfigSnapshot()
	config.Server.Addr = previous.Addr().String()
	previous.Close()
	publishRuntimeConfig(config)
	body = configTestJSON(t, map[string]any{"version": 1, "address": candidateAddress})
	configTestDo(t, router, "PATCH", "/api/v1/settings", body, http.StatusOK)
	staged := runtimeConfigSnapshot()
	if staged.PendingListen == nil || staged.PendingListen.Address != candidateAddress || staged.Server.Addr != config.Server.Addr || staged.PendingListen.Armed {
		t.Fatal("listener was not staged separately from active settings")
	}
	configTestDo(t, router, "POST", "/api/v1/settings/listener/apply", `{"version":2}`, http.StatusConflict)
	configTestDo(t, router, "PATCH", "/api/v1/settings", `{"version":2,"address":"0.0.0.0:11313","allowRemote":true}`, http.StatusForbidden)

	t.Setenv("GOPM_WORKER", "1")
	t.Setenv("GOPM_RECOVERY", "1")
	t.Setenv("GOPM_OPERATION_ID", "listener-test")
	staged.PendingListen = &StagedListener{Address: occupied.Addr().String(), AllowRemote: true, Armed: true, OperationID: "listener-test"}
	publishRuntimeConfig(staged)
	listener, err := openConfigListener()
	if err != nil {
		t.Fatal(err)
	}
	if listener.Addr().String() != config.Server.Addr || runtimeConfigSnapshot().PendingListen == nil {
		t.Error("fallback did not bind the previous listener before confirmation")
	}
	listener, err = finalizeConfigListener(listener)
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
	restored := runtimeConfigSnapshot()
	if restored.PendingListen != nil || restored.AllowRemote || restored.ListenError == "" {
		t.Fatal("listener fallback did not restore previous access policy")
	}
	restored.PendingListen = &StagedListener{Address: candidateAddress, Armed: true, OperationID: "listener-test"}
	publishRuntimeConfig(restored)
	listener, err = openConfigListener()
	if err != nil {
		t.Fatal(err)
	}
	if runtimeConfigSnapshot().Server.Addr != config.Server.Addr {
		t.Fatal("candidate was promoted before confirmation")
	}
	listener, err = finalizeConfigListener(listener)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	promoted, err := readConf(activeConfigPath)
	if err != nil || listener.Addr().String() != candidateAddress || promoted.Server.Addr != candidateAddress || promoted.PendingListen != nil || promoted.ListenError != "" {
		t.Fatalf("available listener was not confirmed and persisted (%v)", err)
	}
}

func TestConfigAPITracksLegacyWritesAndOfflineEdits(t *testing.T) {
	s, router := configTestServer(t)
	const path = "/api/v1/apps/alpha/config"
	program := Program{Name: "alpha", Command: "original-command"}
	if err := s.addOrUpdateProgram(program); err != nil {
		t.Fatal(err)
	}
	checkConfigVersions(t, configTestDo(t, router, "GET", path, "", http.StatusOK), 1, 1, "applied")
	program.Command = "offline-command"
	if err := s.savePrograms([]Program{program}); err != nil {
		t.Fatal(err)
	}
	reloaded, router := configTestLoad(t, s.ConfigDir)
	checkConfigVersions(t, configTestDo(t, router, "GET", path, "", http.StatusOK), 2, 2, "applied")
	configTestDo(t, router, "PATCH", path, `{"version":1,"displayName":"stale"}`, http.StatusConflict)
	program.DisplayName = "reloaded from YAML"
	if err := reloaded.savePrograms([]Program{program}); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.reloadDB(); err != nil {
		t.Fatal(err)
	}
	checkConfigVersions(t, configTestDo(t, router, "GET", path, "", http.StatusOK), 3, 3, "applied")
	if err := reloaded.removeProgram(program.Name); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.addOrUpdateProgram(program); err != nil {
		t.Fatal(err)
	}
	_, restarted := configTestLoad(t, s.ConfigDir)
	checkConfigVersions(t, configTestDo(t, restarted, "GET", path, "", http.StatusOK), 5, 5, "applied")
}

func TestConfigAPIRechecksExpiryAfterWriteLock(t *testing.T) {
	s, router := configTestServer(t)
	configTestDo(t, router, "POST", "/api/v1/apps", `{"appId":"alpha","command":"original-command"}`, http.StatusCreated)
	const path = "/api/v1/apps/alpha/config"
	identity := controlPrincipal{Kind: "key", Scopes: []string{"apps:configure"}, Apps: []string{"alpha"}, Expires: time.Now().Add(25 * time.Millisecond)}
	s.opMu.Lock()
	result := make(chan int, 1)
	go func() {
		result <- configTestRequest(router, identity, "PATCH", path, `{"version":1,"displayName":"expired"}`).Code
	}()
	<-time.After(time.Until(identity.Expires))
	s.opMu.Unlock()
	if status := <-result; status != http.StatusUnauthorized {
		t.Fatalf("expired write returned %d", status)
	}
	checkConfigVersions(t, configTestDo(t, router, "GET", path, "", http.StatusOK), 1, 1, "applied")
}

func TestConfigAPIListenerDisarmsRejectedGuardianHandoff(t *testing.T) {
	s, router := configTestServer(t)
	candidate := configTestBoundAddress(t)
	address := candidate.Addr().String()
	candidate.Close()
	payload := configTestJSON(t, map[string]any{"version": 1, "address": address})
	configTestDo(t, router, "PATCH", "/api/v1/settings", payload, http.StatusOK)
	parent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/prepare-restart" {
			http.Error(w, "ledger failed after preparation", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(parent.Close)
	t.Setenv("GOPM_WORKER", "1")
	t.Setenv("GOPM_GUARDIAN_ADDR", strings.TrimPrefix(parent.URL, "http://"))
	t.Setenv("GOPM_GUARDIAN_TOKEN", strings.Repeat("a", 64))
	configTestDo(t, router, "POST", "/api/v1/settings/listener/apply", `{"version":2}`, http.StatusAccepted)
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		result := runtimeConfigSnapshot()
		if result.PendingListen != nil && !result.PendingListen.Armed && result.ListenError != "" {
			persisted, err := readConf(s.configAPI.instancePath)
			if err != nil || persisted.PendingListen == nil || persisted.PendingListen.OperationID != "" || persisted.PendingListen.Armed {
				t.Fatalf("could not read the disarmed plan from disk: %v", err)
			}
			s.mu.RLock()
			phase, draining := s.restart.Phase, s.draining
			s.mu.RUnlock()
			if phase != "restart_aborted" || draining {
				t.Fatalf("rejected handoff left phase %q and draining=%v", phase, draining)
			}
			configTestDo(t, router, "POST", "/api/v1/apps", `{"appId":"after-abort","command":"not-launched"}`, http.StatusCreated)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("rejected handoff left the listener plan armed")
}

func TestConfigAPIListenerOverlapAndInterruptedHandoff(t *testing.T) {
	_, router := configTestServer(t)
	current := configTestBoundAddress(t)
	address := current.Addr().String()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	config := runtimeConfigSnapshot()
	config.Server.Addr = address
	publishRuntimeConfig(config)
	candidate := net.JoinHostPort("0.0.0.0", port)
	payload := configTestJSON(t, map[string]any{"address": candidate, "allowRemote": true})
	configTestDo(t, router, "POST", "/api/v1/settings/listener/validate", payload, http.StatusOK)
	current.Close()
	t.Setenv("GOPM_WORKER", "1")
	t.Setenv("GOPM_RECOVERY", "1")
	t.Setenv("GOPM_OPERATION_ID", "other-restart")
	config.PendingListen = &StagedListener{Address: candidate, AllowRemote: true, Armed: true, OperationID: "aborted-restart"}
	publishRuntimeConfig(config)
	listener, err := openConfigListener()
	if err != nil {
		t.Fatal(err)
	}
	listener, err = finalizeConfigListener(listener)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	result := runtimeConfigSnapshot()
	if listener.Addr().String() != address || result.AllowRemote || result.PendingListen == nil || result.PendingListen.Armed || result.PendingListen.OperationID != "" || result.ListenError == "" {
		t.Fatal("interrupted handoff did not persist a disarmed plan on the original address")
	}
}
