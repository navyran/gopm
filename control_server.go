package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
)

func serveControlAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	path := "/control.html"
	switch r.URL.Path {
	case "/res/control.js":
		path = "/js/control.js"
	case "/res/locale.js":
		path = "/js/locale.js"
	case "/res/control.css":
		path = "/css/control.css"
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	request := r.Clone(r.Context())
	request.URL.Path = path
	http.FileServer(Assets).ServeHTTP(w, request)
}

func configureControlServer(suv *Supervisor, handler http.Handler) (http.Handler, error) {
	router := handler.(*mux.Router)
	legacy := runtimeConfigSnapshot().Server.HttpAuth
	user, password := "", ""
	if legacy.Enabled {
		user, password = legacy.User, legacy.Password
	}
	auth, err := openControlAuth(filepath.Join(suv.ConfigDir, "security.json"), user, password, legacy.Compatibility)
	if err != nil {
		return nil, err
	}
	if auth.disk.Username == "" && legacy.Enabled && (user == "" || password == "") {
		return nil, errors.New("legacy authentication enabled without valid credentials")
	}
	if !auth.protectedLocked() {
		initial, err := updateControlPassword(auth.disk, defaultControlUsername, defaultControlPassword)
		if err != nil {
			return nil, err
		}
		initial.DefaultCredentials = true
		if err := auth.saveLocked(initial); err != nil {
			return nil, err
		}
	}
	if activeConfigPath != "" {
		auth.clearLegacy = func() error {
			suv.opMu.Lock()
			defer suv.opMu.Unlock()
			next := runtimeConfigSnapshot()
			if err := scrubLegacyConfig(activeConfigPath, &next); err != nil {
				return err
			}
			publishRuntimeConfig(next)
			return nil
		}
		if auth.disk.Username != "" {
			auth.purgeLegacyLocked()
		}
	}
	if err := registerConfigAPI(router, suv); err != nil {
		suv.startupWarnings = append(suv.startupWarnings, "application configuration history is unavailable")
	}
	if err := registerAppAPI(router, suv); err != nil {
		suv.startupWarnings = append(suv.startupWarnings, "application execution history is unavailable; legacy program controls are available")
	}
	if err := registerNodeAPI(router, suv); err != nil {
		suv.startupWarnings = append(suv.startupWarnings, "distributed node store is unavailable")
	}
	updates := &updateChecker{query: func(ctx context.Context) ([]githubRelease, error) {
		return queryUpdateReleases(ctx, newUpdateClient())
	}}
	router.HandleFunc("/api/v1/update", updates.serveHTTP).Methods(http.MethodGet)
	registerHostAPI(router)
	router.HandleFunc("/api/v1/openapi", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		http.ServeFileFS(w, r, embeddedAssets, "res/openapi.yaml")
	}).Methods(http.MethodGet, http.MethodHead)
	router.HandleFunc("/manage", serveControlAsset).Methods(http.MethodGet, http.MethodHead)
	router.PathPrefix("/res/").Handler(http.StripPrefix("/res/", http.FileServer(Assets)))
	return auth.wrap(router), nil
}

// Close both ends of a hijacked HTTP connection when its authenticated
// request context expires or is revoked. Closing a WebSocket is concurrent-safe.
func upgradeControlStream(w http.ResponseWriter, r *http.Request) (*websocket.Conn, func(), error) {
	if err := r.Context().Err(); err != nil {
		return nil, nil, err
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil, nil, err
	}
	closed := make(chan struct{})
	go func() {
		select {
		case <-r.Context().Done():
			_ = conn.Close()
		case <-closed:
		}
	}()
	return conn, func() { close(closed); _ = conn.Close() }, nil
}

func setClientCredential(r *http.Request, token string) {
	if value := strings.TrimSpace(token); value != "" {
		r.Header.Set("Authorization", "Bearer "+value)
	}
}
