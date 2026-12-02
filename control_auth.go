package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	sessionCookie          = "gopm_session"
	defaultControlUsername = "admin"
	defaultControlPassword = "12345678"
)

var credentialEncoding = base64.RawURLEncoding
var errInvalidSecurityState = errors.New("invalid security state; use local account recovery")

type controlKey struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Digest       string    `json:"digest"`
	Scopes       []string  `json:"scopes"`
	Apps         []string  `json:"apps"`
	State        string    `json:"state"`
	CreatedAt    time.Time `json:"createdAt"`
	ExpiresAt    time.Time `json:"expiresAt"`
	NeverExpires bool      `json:"neverExpires,omitempty"`
	LastUsed     time.Time `json:"lastUsed,omitempty"`
}

func (k controlKey) state(now time.Time) string {
	if k.State != "revoked" && !k.NeverExpires && !now.Before(k.ExpiresAt) {
		return "expired"
	}
	return k.State
}

type controlDisk struct {
	Version            int                   `json:"version"`
	Username           string                `json:"username"`
	Salt               string                `json:"salt"`
	Hash               string                `json:"hash"`
	DefaultCredentials bool                  `json:"defaultCredentials,omitempty"`
	Keys               map[string]controlKey `json:"keys"`
}

type controlSession struct {
	Created time.Time
	Expires time.Time
}

type controlAuth struct {
	// Auth changes exclude admission of mutating requests until persisted.
	admission                  sync.RWMutex
	mu                         sync.Mutex
	path                       string
	audit                      controlAudit
	disk                       controlDisk
	legacyUser, legacyPassword string
	legacyBasic                bool
	clearLegacy                func() error
	sealed                     bool
	sessions                   map[string]controlSession
	streams                    map[uint64]controlStream
	nextStream                 uint64
	loginWindow                time.Time
	loginAttempts              int
}

type controlStream struct {
	identity controlPrincipal
	cancel   context.CancelFunc
}

type controlPrincipal struct {
	ID          string
	Admin       bool
	Kind        string
	Scopes      []string
	Apps        []string
	Expires     time.Time
	RecentUntil time.Time
	CSRF        string
}

func (p controlPrincipal) allows(scope, app string) bool {
	if p.Admin {
		return true
	}
	if p.Kind != "key" {
		return false
	}
	allowed := false
	for _, item := range p.Scopes {
		allowed = allowed || item == scope
	}
	if !allowed {
		return false
	}
	if app == "" {
		return true
	}
	for _, item := range p.Apps {
		if item == "*" || item == app {
			return true
		}
	}
	return false
}

type controlContextKey struct{}

func controlIdentity(r *http.Request) controlPrincipal {
	p, _ := r.Context().Value(controlContextKey{}).(controlPrincipal)
	return p
}

func openControlAuth(path, legacyUser, legacyPassword string, legacyBasic bool) (*controlAuth, error) {
	a := &controlAuth{path: path, audit: controlAudit{path: filepath.Join(filepath.Dir(path), "audit.jsonl")}, legacyUser: legacyUser, legacyPassword: legacyPassword, legacyBasic: legacyBasic,
		disk: controlDisk{Version: 1, Keys: map[string]controlKey{}}, sessions: map[string]controlSession{}, streams: map[uint64]controlStream{}}
	required, err := a.hasProtectionMarker()
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && !required {
		return a, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, errInvalidSecurityState
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 32<<20 {
		return nil, errInvalidSecurityState
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &a.disk) != nil || a.disk.Version != 1 || a.disk.Username == "" || !validPasswordRecord(a.disk) {
		return nil, errInvalidSecurityState
	}
	if a.disk.Keys == nil {
		a.disk.Keys = map[string]controlKey{}
	}
	for id, k := range a.disk.Keys {
		if id == "" || id != k.ID || len(k.Digest) != 64 || k.NeverExpires != k.ExpiresAt.IsZero() {
			return nil, errInvalidSecurityState
		}
	}
	if !required {
		if err := a.writeProtectionMarker(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

func (a *controlAuth) hasProtectionMarker() (bool, error) {
	_, err := os.Lstat(a.path + ".required")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (a *controlAuth) writeProtectionMarker() error {
	return atomicSave(a.path+".required", []byte("administrator configured\n"))
}

func validPasswordRecord(d controlDisk) bool {
	salt, e1 := credentialEncoding.DecodeString(d.Salt)
	hash, e2 := credentialEncoding.DecodeString(d.Hash)
	return e1 == nil && e2 == nil && len(salt) == 16 && len(hash) == 32
}

func credentialRandom(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return credentialEncoding.EncodeToString(raw), nil
}

func credentialDigest(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func credentialEqual(left, right string) bool {
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}

func encodePassword(password, salt string) string {
	s, _ := credentialEncoding.DecodeString(salt)
	return credentialEncoding.EncodeToString(argon2.IDKey([]byte(password), s, 3, 64*1024, 2, 32))
}

func (a *controlAuth) saveLocked(next controlDisk) error {
	data, err := json.Marshal(next)
	if err != nil || len(data) > 32<<20 {
		return errors.New("security state exceeds storage limit")
	}
	required, err := a.hasProtectionMarker()
	if err != nil {
		return err
	}
	// A crash between these writes leaves the instance sealed on restart.
	if !required {
		if err := a.writeProtectionMarker(); err != nil {
			return err
		}
	}
	if err := atomicSave(a.path, data); err != nil {
		if !required && a.disk.Username == "" {
			if removeErr := os.Remove(a.path + ".required"); removeErr != nil {
				a.sealed = true
			}
		}
		return err
	}
	a.disk = next
	return nil
}

func (a *controlAuth) protectedLocked() bool {
	return a.sealed || a.disk.Username != "" || a.legacyUser != ""
}

func directLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host).IsLoopback() &&
		r.Header.Get("Forwarded") == "" && r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("X-Real-IP") == ""
}

func localControlHost(host string) bool {
	if split, _, err := net.SplitHostPort(host); err == nil {
		host = split
	}
	host = strings.Trim(host, "[]")
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

func localControlRequest(r *http.Request) bool {
	return directLoopback(r) && localControlHost(r.Host)
}

func sameControlOrigin(r *http.Request) bool {
	raw := r.Header.Get("Origin")
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" &&
		(u.Scheme == "https" || (u.Scheme == "http" && r.TLS == nil)) && strings.EqualFold(u.Host, r.Host)
}

func controlRead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func (a *controlAuth) principalLocked(r *http.Request, now time.Time) controlPrincipal {
	if a.sealed {
		return controlPrincipal{}
	}
	auth := r.Header.Get("Authorization")
	if prefix, token, ok := strings.Cut(auth, " "); ok && strings.EqualFold(prefix, "Bearer") {
		id, secret, ok := strings.Cut(token, ".")
		k, found := a.disk.Keys[id]
		if !ok || !found || k.state(now) != "active" || !credentialEqual(k.Digest, credentialDigest(secret)) {
			return controlPrincipal{}
		}
		if now.Sub(k.LastUsed) >= time.Minute {
			k.LastUsed = now
			a.disk.Keys[id] = k
		}
		return controlPrincipal{ID: id, Kind: "key", Scopes: k.Scopes, Apps: k.Apps, Expires: k.ExpiresAt}
	}
	if auth != "" && a.legacyBasic && a.legacyUser != "" && a.disk.Username == "" {
		user, password, ok := r.BasicAuth()
		if ok && credentialEqual(credentialDigest(user), credentialDigest(a.legacyUser)) && credentialEqual(credentialDigest(password), credentialDigest(a.legacyPassword)) {
			return controlPrincipal{ID: "legacy", Kind: "legacy", Admin: true}
		}
		return controlPrincipal{}
	}
	if auth != "" {
		return controlPrincipal{}
	}
	if c, err := r.Cookie(sessionCookie); err == nil && (!a.disk.DefaultCredentials || localControlRequest(r)) {
		id := credentialDigest(c.Value)
		if session, ok := a.sessions[id]; ok && now.Before(session.Expires) {
			return controlPrincipal{ID: id, Kind: "session", Admin: true, Expires: session.Expires,
				RecentUntil: session.Created.Add(10 * time.Minute), CSRF: credentialDigest("csrf:" + c.Value)}
		}
	}
	if !a.protectedLocked() && localControlRequest(r) {
		return controlPrincipal{ID: "local", Kind: "local", Admin: true}
	}
	return controlPrincipal{}
}

func (a *controlAuth) invalidateStreamsLocked(match func(controlPrincipal) bool) {
	for id, s := range a.streams {
		if match(s.identity) {
			s.cancel()
			delete(a.streams, id)
		}
	}
}

// Track before entering the streaming handler so revocation cannot miss a handshake.
func (a *controlAuth) streamLocked(r *http.Request, p controlPrincipal) (*http.Request, func()) {
	var ctx context.Context
	var cancel context.CancelFunc
	if p.Expires.IsZero() {
		ctx, cancel = context.WithCancel(r.Context())
	} else {
		ctx, cancel = context.WithDeadline(r.Context(), p.Expires)
	}
	a.nextStream++
	id := a.nextStream
	a.streams[id] = controlStream{identity: p, cancel: cancel}
	return r.WithContext(ctx), func() { cancel(); a.mu.Lock(); delete(a.streams, id); a.mu.Unlock() }
}

func controlStreamRequest(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

func controlKeyRoute(r *http.Request, p controlPrincipal) bool {
	path := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch r.URL.Path {
	case "/api/v1/openapi":
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	case "/api/restart":
		return (r.Method == http.MethodGet || r.Method == http.MethodPost) && p.allows("instance:operate", "")
	case "/api/shutdown":
		return r.Method == http.MethodPost && p.allows("instance:operate", "")
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/") {
		// Individual resource handlers enforce the scope and resource ID.
		return len(path) >= 3 && (path[2] == "apps" || path[2] == "operations" || path[2] == "jobs")
	}
	if len(path) == 3 && path[0] == "ws" && path[1] == "logs" {
		return p.allows("logs:read", path[2])
	}
	if len(path) == 3 && path[0] == "ws" && path[1] == "perfs" {
		return p.allows("apps:read", path[2])
	}
	if len(path) == 3 && path[0] == "api" && path[1] == "programs" && r.Method == http.MethodGet {
		return p.allows("apps:configure", path[2])
	}
	if len(path) == 4 && path[0] == "api" && path[1] == "programs" && r.Method == http.MethodPost && (path[3] == "start" || path[3] == "stop") {
		return p.allows("apps:operate", path[2])
	}
	return false
}

func (a *controlAuth) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w, finishAudit := a.auditRequest(w, r)
		defer finishAudit()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !sameControlOrigin(r) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "invalid request origin", http.StatusForbidden)
			return
		}
		if a.serveAuth(w, r) {
			return
		}
		if !controlRead(r.Method) {
			a.admission.RLock()
			defer a.admission.RUnlock()
		}
		a.mu.Lock()
		protected := a.protectedLocked()
		p := a.principalLocked(r, time.Now())
		setAuditActor(w, p, a.disk.Username)
		if r.URL.Path == "/api/v1/audit" && r.Method == http.MethodGet && p.Admin && p.Kind != "legacy" {
			a.mu.Unlock()
			entries, err := a.audit.read()
			if err != nil {
				http.Error(w, "audit unavailable", 500)
				return
			}
			controlJSON(w, 200, entries)
			return
		}
		// Only these routes can establish an independent webhook identity.
		// The handler verifies the credential against the effective application.
		parts := strings.Split(r.URL.Path, "/")
		if p.Kind == "" && protected && r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "webhooks" && parts[2] != "" {
			if (parts[3] == "github" && strings.HasPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")) ||
				(parts[3] == "trigger" && r.Header.Get("X-Gopm-Webhook-Key") != "") {
				p = controlPrincipal{Kind: "webhook"}
			}
		}
		finish := func() {}
		if p.Kind != "" && controlStreamRequest(r) {
			r, finish = a.streamLocked(r, p)
		}
		a.mu.Unlock()
		defer finish()
		if p.Kind == "" {
			if protected && r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") && !strings.HasPrefix(r.URL.Path, "/api/") {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if p.Kind == "session" && !controlRead(r.Method) && !credentialEqual(p.CSRF, r.Header.Get("X-CSRF-Token")) {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		if p.Kind == "key" && !controlKeyRoute(r, p) {
			http.Error(w, "scope required", http.StatusForbidden)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), controlContextKey{}, p))
		next.ServeHTTP(w, r)
	})
}
