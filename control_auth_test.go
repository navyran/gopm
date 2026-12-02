package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type authFixture struct {
	t *testing.T
	http.Handler
	cookie *http.Cookie
	csrf   string
}

func (f *authFixture) call(method, path string, payload any, token string) *httptest.ResponseRecorder {
	f.t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			f.t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, "http://127.0.0.1:11313"+path, bytes.NewReader(body))
	r.RemoteAddr = "127.0.0.1:48319"
	if payload != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if f.cookie != nil {
		r.AddCookie(f.cookie)
		r.Header.Set("X-CSRF-Token", f.csrf)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	return w
}

func expectAuthStatus(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("status %d, want %d: %s", w.Code, code, w.Body.String())
	}
}

func (f *authFixture) setup() {
	f.t.Helper()
	w := f.call("POST", "/api/v1/auth/setup", map[string]string{"username": "admin", "password": "test-password-not-for-use"}, "")
	expectAuthStatus(f.t, w, 204)
	f.cookie = w.Result().Cookies()[0]
	w = f.call("GET", "/api/v1/auth/status", nil, "")
	expectAuthStatus(f.t, w, 200)
	var status struct{ CSRF string }
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || status.CSRF == "" {
		f.t.Fatal("missing CSRF token")
	}
	f.csrf = status.CSRF
}

func TestControlAuthModesAndKeys(t *testing.T) {
	file := filepath.Join(t.TempDir(), "security.json")
	a, err := openControlAuth(file, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if controlIdentity(r).allows("apps:read", "alpha") {
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(403)
	})
	f := &authFixture{t: t, Handler: a.wrap(protected)}
	expectAuthStatus(t, f.call("GET", "/api/v1/apps/alpha", nil, ""), 204)
	r := httptest.NewRequest("GET", "http://example.test/api/v1/apps/alpha", nil)
	r.RemoteAddr = "127.0.0.1:48319"
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	expectAuthStatus(t, w, 401)
	r = httptest.NewRequest("POST", "http://127.0.0.1:11313/api/programs", nil)
	r.RemoteAddr = "127.0.0.1:48319"
	r.Header.Set("Origin", "https://example.test")
	w = httptest.NewRecorder()
	f.ServeHTTP(w, r)
	expectAuthStatus(t, w, 403)
	f.setup()
	anonymous := &authFixture{t: t, Handler: f.Handler}
	expectAuthStatus(t, anonymous.call("GET", "/api/v1/apps/alpha", nil, ""), 401)
	expectAuthStatus(t, anonymous.call("GET", "/distributed/api/programs", nil, ""), 401)
	expectAuthStatus(t, anonymous.call("GET", "/ws/events", nil, ""), 401)
	expectAuthStatus(t, anonymous.call("GET", "/res/index.html", nil, ""), 401)
	w = f.call("POST", "/api/v1/keys", keyChange{Name: "read-alpha", Scopes: []string{"apps:read"}, Apps: []string{"alpha"}, ExpiresAt: time.Now().Add(time.Hour)}, "")
	expectAuthStatus(t, w, 201)
	var key struct {
		Key   keyView
		Token string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &key); err != nil || key.Token == "" || key.Key.State != "active" {
		t.Fatal("expected an active key and one-time token")
	}
	path := "/api/v1/keys/" + key.Key.ID
	expectAuthStatus(t, anonymous.call("GET", "/api/v1/apps/alpha", nil, key.Token), 204)
	expectAuthStatus(t, anonymous.call("GET", "/api/diagnostics", nil, key.Token), 403)
	expectAuthStatus(t, anonymous.call("POST", path, keyChange{Action: "rotate"}, key.Token), 403)
	expectAuthStatus(t, f.call("PATCH", path, keyChange{Action: "disable"}, ""), 200)
	expectAuthStatus(t, anonymous.call("GET", "/api/v1/apps/alpha", nil, key.Token), 401)
	expectAuthStatus(t, f.call("PATCH", path, keyChange{Action: "enable"}, ""), 200)
	expectAuthStatus(t, f.call("DELETE", path, nil, ""), 200)
	expectAuthStatus(t, f.call("PATCH", path, keyChange{Action: "enable"}, ""), 409)
	fresh, err := openControlAuth(file, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f.Handler = fresh.wrap(protected)
	expectAuthStatus(t, f.call("GET", "/api/v1/apps/alpha", nil, key.Token), 401)
	expectAuthStatus(t, f.call("GET", "/api/v1/apps/alpha", nil, ""), 401)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	_, secret, _ := strings.Cut(key.Token, ".")
	if bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte("test-password-not-for-use")) {
		t.Fatal("plain credentials persisted")
	}
}

func TestControlAuthKeyCreationDefaults(t *testing.T) {
	s, router := newAppAPIFixture(t)
	file := filepath.Join(t.TempDir(), "security.json")
	a, err := openControlAuth(file, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	admin := &authFixture{t: t, Handler: a.wrap(router)}
	admin.setup()
	caller := &authFixture{t: t, Handler: admin.Handler}
	issue := func(path string, body any) (keyView, string) {
		t.Helper()
		response := admin.call("POST", path, body, "")
		expectAuthStatus(t, response, http.StatusCreated)
		var issued struct {
			Key   keyView
			Token string
		}
		if err := json.Unmarshal(response.Body.Bytes(), &issued); err != nil || issued.Key.State != "active" || issued.Token == "" {
			t.Fatal("expected a newly issued active key")
		}
		return issued.Key, issued.Token
	}

	const keys = "/api/v1/keys"
	const alpha = "/api/v1/apps/alpha"
	const beta = "/api/v1/apps/beta"
	read := []string{"apps:read"}
	putAppAPIFixture(t, s, Program{Name: "alpha"})
	key, token := issue(keys, map[string]any{"name": "all-read", "scopes": read})
	if key.ExpiresAt != nil || len(key.Apps) != 1 || key.Apps[0] != "*" {
		t.Fatal("new key should cover all applications and have no expiration")
	}
	path := keys + "/" + key.ID
	expectAuthStatus(t, caller.call("GET", alpha, nil, token), http.StatusOK)
	putAppAPIFixture(t, s, Program{Name: "beta"})
	expectAuthStatus(t, caller.call("GET", beta, nil, token), http.StatusOK)
	expectAuthStatus(t, caller.call("POST", beta+"/actions/start", nil, token), http.StatusForbidden)

	replacement, replacementToken := issue(path, map[string]string{"action": "rotate"})
	if replacement.ID == key.ID || replacement.ExpiresAt != nil || len(replacement.Apps) != 1 || replacement.Apps[0] != "*" {
		t.Fatal("replacement should retain the original key's scope and lack of expiration")
	}
	expectAuthStatus(t, caller.call("GET", beta, nil, replacementToken), http.StatusOK)
	expectAuthStatus(t, caller.call("GET", beta, nil, token), http.StatusOK)
	replacementPath := keys + "/" + replacement.ID
	expectAuthStatus(t, admin.call("PATCH", replacementPath, keyChange{Action: "update", Name: "all-read-replacement", Scopes: read, Apps: []string{"*"}}, ""), http.StatusOK)
	expectAuthStatus(t, admin.call("DELETE", path, nil, ""), http.StatusOK)

	expiry := time.Now().Add(time.Hour).UTC()
	restricted, restrictedToken := issue(keys, keyChange{Name: "alpha-only", Scopes: read, Apps: []string{"alpha"}, ExpiresAt: expiry})
	restrictedPath := keys + "/" + restricted.ID
	expectAuthStatus(t, caller.call("GET", alpha, nil, restrictedToken), http.StatusOK)
	expectAuthStatus(t, caller.call("GET", beta, nil, restrictedToken), http.StatusForbidden)
	expectAuthStatus(t, admin.call("PATCH", restrictedPath, keyChange{Action: "update", Name: "alpha-only", Scopes: read, Apps: []string{"alpha"}}, ""), http.StatusBadRequest)
	expectAuthStatus(t, admin.call("POST", restrictedPath, keyChange{Action: "rotate"}, ""), http.StatusBadRequest)
	rotated, rotatedToken := issue(restrictedPath, keyChange{Action: "rotate", ExpiresAt: expiry})
	if rotated.ExpiresAt == nil || !rotated.ExpiresAt.Equal(expiry) || len(rotated.Apps) != 1 || rotated.Apps[0] != "alpha" {
		t.Fatal("dated replacement should retain the app restriction and use the requested expiration")
	}
	expectAuthStatus(t, caller.call("GET", alpha, nil, rotatedToken), http.StatusOK)

	fresh, err := openControlAuth(file, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if at := expiry.AddDate(1, 0, 0); fresh.disk.Keys[replacement.ID].state(at) != "active" || fresh.disk.Keys[restricted.ID].state(at) != "expired" {
		t.Fatal("reloaded keys should follow their persisted expiration rules")
	}
	caller.Handler = fresh.wrap(router)
	expectAuthStatus(t, caller.call("GET", beta, nil, replacementToken), http.StatusOK)
	expectAuthStatus(t, caller.call("GET", beta, nil, token), http.StatusUnauthorized)
	expectAuthStatus(t, caller.call("GET", "/api/v1/apps/alpha", nil, restrictedToken), http.StatusOK)
	expectAuthStatus(t, caller.call("GET", beta, nil, restrictedToken), http.StatusForbidden)
	expectAuthStatus(t, caller.call("GET", beta, nil, rotatedToken), http.StatusForbidden)
}

func TestControlAuthCutsOverExistingStream(t *testing.T) {
	a, err := openControlAuth(filepath.Join(t.TempDir(), "security.json"), "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, cleanup, err := upgradeControlStream(w, r)
		if err != nil {
			return
		}
		defer cleanup()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("connected"))
		_, _, _ = conn.ReadMessage()
	})))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	f := &authFixture{t: t, Handler: a.wrap(http.NotFoundHandler())}
	f.setup()
	if _, _, err := conn.ReadMessage(); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("open stream did not close: %v", err)
	}
}

func TestControlAuthLegacyIsProtectedDuringMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "security.json")
	a, err := openControlAuth(path, defaultControlUsername, defaultControlPassword, false)
	if err != nil {
		t.Fatal(err)
	}
	f := &authFixture{t: t, Handler: a.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))}
	expectAuthStatus(t, f.call("GET", "/api/v1/apps", nil, ""), 401)
	expectAuthStatus(t, f.call("POST", "/api/v1/auth/setup", map[string]string{"username": "intruder", "password": "too-much-information"}, ""), 409)
	expectAuthStatus(t, f.call("POST", "/api/v1/auth/login", map[string]string{"username": defaultControlUsername, "password": defaultControlPassword}, ""), 204)
	if a.disk.DefaultCredentials {
		t.Fatal("an explicitly configured legacy account must not become a factory account during migration")
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Contains(data, []byte(defaultControlUsername)) || bytes.Contains(data, []byte(defaultControlPassword)) {
		t.Fatal("hashed migration not persisted")
	}
	expectAuthStatus(t, f.call("GET", "/api/v1/apps", nil, ""), 401)
}

func TestControlAuthRotationAndOfflineRecovery(t *testing.T) {
	root := t.TempDir()
	configPath, securityPath := filepath.Join(root, "config.yml"), filepath.Join(root, "security.json")
	if err := writeInstanceConfig(configPath, defaultConfiguration()); err != nil {
		t.Fatal(err)
	}
	a, err := openControlAuth(securityPath, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	f := &authFixture{t: t, Handler: a.wrap(next)}
	f.setup()
	issue := func(path, action string) (id, token string) {
		t.Helper()
		response := f.call("POST", path, keyChange{Action: action, Name: "instance", Scopes: []string{"instance:operate"}, ExpiresAt: time.Now().Add(time.Hour)}, "")
		expectAuthStatus(t, response, http.StatusCreated)
		var result struct {
			Key   keyView
			Token string
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Token == "" || result.Key.State != "active" {
			t.Fatal("missing active key")
		}
		return result.Key.ID, result.Token
	}
	id, token := issue("/api/v1/keys", "")
	path := "/api/v1/keys/" + id
	anonymous := &authFixture{t: t, Handler: f.Handler}
	expectAuthStatus(t, anonymous.call("POST", "/api/restart", nil, token), http.StatusNoContent)
	rotatedID, rotated := issue(path, "rotate")
	expectAuthStatus(t, anonymous.call("POST", "/api/restart", nil, rotated), http.StatusNoContent)
	expectAuthStatus(t, f.call("DELETE", path, nil, ""), http.StatusOK)
	a.mu.Lock()
	expired := a.disk.Keys[rotatedID]
	expired.ExpiresAt = time.Now().Add(-time.Second)
	a.disk.Keys[rotatedID] = expired
	expectErr := a.saveLocked(a.disk)
	a.mu.Unlock()
	if expectErr != nil {
		t.Fatal(expectErr)
	}
	expectAuthStatus(t, anonymous.call("POST", "/api/restart", nil, rotated), http.StatusUnauthorized)
	const recoveredPassword = "synthetic-recovery-password"
	if err := recoverControlAccount(configPath, "recovered", recoveredPassword, false); err != nil {
		t.Fatal(err)
	}
	recovered, err := openControlAuth(securityPath, "", "", false)
	if err != nil || recovered.disk.Keys[id].State != "revoked" || recovered.disk.Keys[rotatedID].state(time.Now()) != "expired" {
		t.Fatalf("account recovery did not preserve key states: %v", err)
	}
	f = &authFixture{t: t, Handler: recovered.wrap(next)}
	expectAuthStatus(t, f.call("POST", "/api/v1/auth/login", map[string]string{"username": "recovered", "password": recoveredPassword}, ""), http.StatusNoContent)
	if err := os.Remove(securityPath); err != nil {
		t.Fatal(err)
	}
	if _, err := openControlAuth(securityPath, "", "", false); err != errInvalidSecurityState {
		t.Fatalf("missing authentication storage did not keep protection enabled: %v", err)
	}
	if err := recoverControlAccount(configPath, "recovered", recoveredPassword, false); err != errInvalidSecurityState {
		t.Fatalf("recovery proceeded without permission to replace missing storage: %v", err)
	}
	if err := recoverControlAccount(configPath, "recovered", recoveredPassword, true); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := openControlAuth(securityPath, "", "", false)
	if err != nil || len(rebuilt.disk.Keys) != 0 {
		t.Fatalf("explicit rebuild did not invalidate missing key records: %v", err)
	}
}
