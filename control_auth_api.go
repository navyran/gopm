package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type controlCredentials struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	NewPassword string `json:"newPassword"`
}

type keyChange struct {
	Name      string    `json:"name"`
	Scopes    []string  `json:"scopes"`
	Apps      []string  `json:"apps"`
	ExpiresAt time.Time `json:"expiresAt"`
	Action    string    `json:"action"`
}

func controlJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func decodeControlJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.EqualFold(strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]), "application/json") {
		http.Error(w, "application/json required", http.StatusUnsupportedMediaType)
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

const controlCredentialsRequirement = "username required (maximum 128 bytes); password must contain at least 7 Unicode characters and at most 512 bytes"

func validControlCredentials(username, password string) bool {
	return username != "" && len(username) <= 128 && utf8.RuneCountInString(password) >= 7 && len(password) <= 512
}

func (a *controlAuth) verifyPasswordLocked(username, password string) bool {
	if a.disk.Username != "" {
		match := credentialEqual(a.disk.Hash, encodePassword(password, a.disk.Salt))
		return match && credentialEqual(credentialDigest(username), credentialDigest(a.disk.Username))
	}
	return a.legacyUser != "" && credentialEqual(credentialDigest(username), credentialDigest(a.legacyUser)) &&
		credentialEqual(credentialDigest(password), credentialDigest(a.legacyPassword))
}

func updateControlPassword(d controlDisk, username, password string) (controlDisk, error) {
	salt, err := credentialRandom(16)
	if err != nil {
		return d, err
	}
	d.Username, d.Salt = username, salt
	d.Hash = encodePassword(password, salt)
	// Changing only the name must not make the factory password usable remotely.
	d.DefaultCredentials = d.DefaultCredentials && password == defaultControlPassword
	return d, nil
}

func secureControlCookie(r *http.Request) bool {
	return r.TLS != nil || strings.HasPrefix(r.Header.Get("Origin"), "https://")
}

func (a *controlAuth) issueSessionLocked(w http.ResponseWriter, r *http.Request) error {
	value, err := credentialRandom(32)
	if err != nil {
		return err
	}
	now := time.Now()
	for id, session := range a.sessions {
		if !now.Before(session.Expires) {
			delete(a.sessions, id)
		}
	}
	if len(a.sessions) >= 256 {
		return errors.New("session limit reached")
	}
	expires := now.Add(12 * time.Hour)
	a.sessions[credentialDigest(value)] = controlSession{Created: now, Expires: expires}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: value, Path: "/", HttpOnly: true, Secure: secureControlCookie(r), SameSite: http.SameSiteStrictMode, Expires: expires})
	return nil
}

func (a *controlAuth) allowLoginLocked(now time.Time) bool {
	if !now.Before(a.loginWindow.Add(time.Minute)) {
		a.loginWindow = now
		a.loginAttempts = 0
	}
	if a.loginAttempts >= 12 {
		return false
	}
	a.loginAttempts++
	return true
}

func (a *controlAuth) serveAuth(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	switch path {
	case "/login", "/res/control.js", "/res/control.css", "/res/locale.js":
		serveControlAsset(w, r)
		return true
	}
	if !strings.HasPrefix(path, "/api/v1/auth/") && path != "/api/v1/keys" && !strings.HasPrefix(path, "/api/v1/keys/") {
		return false
	}
	a.admission.Lock()
	defer a.admission.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	p := a.principalLocked(r, now)
	setAuditActor(w, p, a.disk.Username)
	if path == "/api/v1/auth/status" && r.Method == http.MethodGet {
		controlJSON(w, 200, map[string]any{"protected": a.protectedLocked(), "authenticated": p.Kind == "session" || p.Kind == "local",
			"local": p.Kind == "local", "csrf": p.CSRF, "username": a.statusUsername(p), "recent": now.Before(p.RecentUntil),
			"defaultCredentials": a.disk.DefaultCredentials && a.disk.Username == defaultControlUsername && localControlRequest(r)})
		return true
	}
	if path == "/api/v1/auth/login" && r.Method == http.MethodPost {
		if a.sealed {
			http.Error(w, "local account recovery required", http.StatusServiceUnavailable)
			return true
		}
		if a.disk.DefaultCredentials && !localControlRequest(r) {
			http.Error(w, "default password requires local login", http.StatusForbidden)
			return true
		}
		var input controlCredentials
		if !decodeControlJSON(w, r, &input) {
			return true
		}
		if len(input.Password) > 512 || len(input.Username) > 128 {
			http.Error(w, "invalid credentials", 401)
			return true
		}
		if !a.allowLoginLocked(now) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many attempts", 429)
			return true
		}
		if !a.verifyPasswordLocked(input.Username, input.Password) {
			http.Error(w, "invalid credentials", 401)
			return true
		}
		if a.disk.Username == "" {
			next, err := updateControlPassword(a.disk, a.legacyUser, input.Password)
			if err != nil || a.saveLocked(next) != nil {
				http.Error(w, "could not migrate security state", 500)
				return true
			}
			a.invalidateStreamsLocked(func(p controlPrincipal) bool { return p.Kind == "legacy" })
		}
		a.purgeLegacyLocked()
		if err := a.issueSessionLocked(w, r); err != nil {
			http.Error(w, "could not create session", 503)
			return true
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	if path == "/api/v1/auth/setup" && r.Method == http.MethodPost {
		if a.protectedLocked() {
			http.Error(w, "administrator already configured", 409)
			return true
		}
		if p.Kind != "local" {
			http.Error(w, "local setup required", 403)
			return true
		}
		var input controlCredentials
		if !decodeControlJSON(w, r, &input) {
			return true
		}
		input.Username = strings.TrimSpace(input.Username)
		if !validControlCredentials(input.Username, input.Password) {
			http.Error(w, controlCredentialsRequirement, 400)
			return true
		}
		next, err := updateControlPassword(a.disk, input.Username, input.Password)
		if err != nil || a.saveLocked(next) != nil {
			http.Error(w, "could not save security state", 500)
			return true
		}
		a.invalidateStreamsLocked(func(p controlPrincipal) bool { return p.Kind == "local" })
		a.purgeLegacyLocked()
		if err := a.issueSessionLocked(w, r); err != nil {
			http.Error(w, "sign in to continue", 503)
			return true
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	if p.Kind != "session" {
		code := http.StatusUnauthorized
		if p.Kind != "" {
			code = http.StatusForbidden
		}
		http.Error(w, "administrator session required", code)
		return true
	}
	if !controlRead(r.Method) && !credentialEqual(p.CSRF, r.Header.Get("X-CSRF-Token")) {
		http.Error(w, "invalid CSRF token", 403)
		return true
	}
	switch {
	case path == "/api/v1/auth/logout" && r.Method == http.MethodPost:
		delete(a.sessions, p.ID)
		a.invalidateStreamsLocked(func(stream controlPrincipal) bool { return stream.ID == p.ID })
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", HttpOnly: true, Secure: secureControlCookie(r), SameSite: http.SameSiteStrictMode, MaxAge: -1})
		w.WriteHeader(http.StatusNoContent)
	case path == "/api/v1/auth/reauthenticate" && r.Method == http.MethodPost:
		var input controlCredentials
		if !decodeControlJSON(w, r, &input) {
			return true
		}
		if len(input.Password) > 512 || !a.allowLoginLocked(now) || !a.verifyPasswordLocked(a.disk.Username, input.Password) {
			http.Error(w, "verification failed", 403)
			return true
		}
		session := a.sessions[p.ID]
		session.Created = now
		a.sessions[p.ID] = session
		w.WriteHeader(http.StatusNoContent)
	case path == "/api/v1/auth/password" && r.Method == http.MethodPost:
		var input controlCredentials
		if !decodeControlJSON(w, r, &input) {
			return true
		}
		name := strings.TrimSpace(input.Username)
		if name == "" {
			name = a.disk.Username
		}
		if len(input.Password) > 512 {
			http.Error(w, "invalid credentials", 400)
			return true
		}
		if !validControlCredentials(name, input.NewPassword) {
			http.Error(w, controlCredentialsRequirement, 400)
			return true
		}
		if !a.allowLoginLocked(now) || !a.verifyPasswordLocked(a.disk.Username, input.Password) {
			http.Error(w, "verification failed", 403)
			return true
		}
		next, err := updateControlPassword(a.disk, name, input.NewPassword)
		if err != nil || a.saveLocked(next) != nil {
			http.Error(w, "could not save security state", 500)
			return true
		}
		clear(a.sessions)
		a.invalidateStreamsLocked(func(p controlPrincipal) bool { return p.Kind == "session" })
		if a.issueSessionLocked(w, r) != nil {
			http.Error(w, "sign in to continue", 503)
			return true
		}
		w.WriteHeader(http.StatusNoContent)
	case path == "/api/v1/auth/sessions" && r.Method == http.MethodDelete:
		if !now.Before(p.RecentUntil) {
			http.Error(w, "recent authentication required", 403)
			return true
		}
		clear(a.sessions)
		a.invalidateStreamsLocked(func(p controlPrincipal) bool { return p.Kind == "session" })
		w.WriteHeader(http.StatusNoContent)
	case path == "/api/v1/keys" || strings.HasPrefix(path, "/api/v1/keys/"):
		a.serveKeysLocked(w, r, p, now)
	default:
		http.NotFound(w, r)
	}
	return true
}

func (a *controlAuth) statusUsername(p controlPrincipal) string {
	if p.Kind == "session" {
		return a.disk.Username
	}
	return ""
}

type keyView struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Scopes    []string   `json:"scopes"`
	Apps      []string   `json:"apps"`
	State     string     `json:"state"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
	LastUsed  time.Time  `json:"lastUsed"`
}

func publicControlKey(k controlKey, now time.Time) keyView {
	view := keyView{ID: k.ID, Name: k.Name, Scopes: k.Scopes, Apps: k.Apps, State: k.state(now), CreatedAt: k.CreatedAt, LastUsed: k.LastUsed}
	if !k.NeverExpires {
		view.ExpiresAt = &k.ExpiresAt
	}
	return view
}

func validateKey(change keyChange, now time.Time) bool {
	if strings.TrimSpace(change.Name) == "" || len(change.Name) > 128 || len(change.Scopes) == 0 || len(change.Scopes) > 8 || len(change.Apps) > 256 {
		return false
	}
	if !change.ExpiresAt.IsZero() && (!change.ExpiresAt.After(now) || change.ExpiresAt.After(now.AddDate(1, 0, 0))) {
		return false
	}
	for _, scope := range change.Scopes {
		switch scope {
		case "apps:read", "apps:operate", "apps:configure", "logs:read", "jobs:run", "apps:register", "instance:operate":
		default:
			return false
		}
		if scope != "apps:register" && scope != "instance:operate" && len(change.Apps) == 0 {
			return false
		}
	}
	for _, app := range change.Apps {
		if app == "" || len(app) > 256 || strings.ContainsAny(app, "/\\\x00") {
			return false
		}
	}
	return true
}

func (a *controlAuth) serveKeysLocked(w http.ResponseWriter, r *http.Request, p controlPrincipal, now time.Time) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/keys/")
	if r.URL.Path == "/api/v1/keys" {
		id = ""
	}
	if r.Method == http.MethodGet && id == "" {
		views := make([]keyView, 0, len(a.disk.Keys))
		for _, k := range a.disk.Keys {
			views = append(views, publicControlKey(k, now))
		}
		slices.SortFunc(views, func(a, b keyView) int { return strings.Compare(a.ID, b.ID) })
		controlJSON(w, 200, views)
		return
	}
	if !now.Before(p.RecentUntil) {
		http.Error(w, "recent authentication required", 403)
		return
	}
	var change keyChange
	if r.Method != http.MethodDelete && !decodeControlJSON(w, r, &change) {
		return
	}
	k, exists := a.disk.Keys[id]
	if id != "" && !exists {
		http.NotFound(w, r)
		return
	}
	secret := ""
	switch {
	case r.Method == http.MethodPost && id == "", r.Method == http.MethodPost && change.Action == "rotate":
		if len(a.disk.Keys) >= 4096 {
			http.Error(w, "key record limit reached", 409)
			return
		}
		if exists {
			if k.State == "revoked" {
				http.Error(w, "key is revoked", 409)
				return
			}
			change.Name, change.Scopes, change.Apps = k.Name, k.Scopes, k.Apps
		} else if change.Apps == nil {
			change.Apps = []string{"*"}
		}
		if (exists && !k.NeverExpires && change.ExpiresAt.IsZero()) || !validateKey(change, now) {
			http.Error(w, "invalid key settings", 400)
			return
		}
		newID, err := credentialRandom(12)
		if err == nil {
			secret, err = credentialRandom(32)
		}
		if err != nil {
			http.Error(w, "could not generate key", 500)
			return
		}
		k = controlKey{ID: "gopm_" + newID, Name: strings.TrimSpace(change.Name), Digest: credentialDigest(secret), Scopes: change.Scopes, Apps: change.Apps,
			State: "active", CreatedAt: now, ExpiresAt: change.ExpiresAt, NeverExpires: change.ExpiresAt.IsZero()}
	case (r.Method == http.MethodPatch || r.Method == http.MethodDelete) && exists:
		if k.State == "revoked" {
			http.Error(w, "key is revoked", 409)
			return
		}
		if r.Method == http.MethodDelete {
			change.Action = "revoke"
		}
		switch change.Action {
		case "enable":
			if k.state(now) == "expired" {
				http.Error(w, "key has expired", 409)
				return
			}
			k.State = "active"
		case "disable":
			k.State = "disabled"
		case "revoke":
			k.State = "revoked"
		case "update":
			if k.state(now) == "expired" || (!k.NeverExpires && change.ExpiresAt.IsZero()) || !validateKey(change, now) {
				http.Error(w, "invalid key settings", 400)
				return
			}
			k.Name, k.Scopes, k.Apps, k.ExpiresAt = strings.TrimSpace(change.Name), change.Scopes, change.Apps, change.ExpiresAt
			k.NeverExpires = change.ExpiresAt.IsZero()
		default:
			http.Error(w, "invalid key action", 400)
			return
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	next := a.disk
	next.Keys = make(map[string]controlKey, len(a.disk.Keys)+1)
	for id, key := range a.disk.Keys {
		next.Keys[id] = key
	}
	next.Keys[k.ID] = k
	if a.saveLocked(next) != nil {
		http.Error(w, "could not save key", 500)
		return
	}
	a.invalidateStreamsLocked(func(stream controlPrincipal) bool { return stream.Kind == "key" && stream.ID == k.ID })
	if secret != "" {
		controlJSON(w, 201, map[string]any{"key": publicControlKey(k, now), "token": k.ID + "." + secret})
		return
	}
	controlJSON(w, 200, publicControlKey(k, now))
}
