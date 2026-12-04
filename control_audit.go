package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navyran/gopm/internal/log"
)

const auditLimit = 2 << 20

type controlAudit struct {
	mu   sync.Mutex
	path string
}

type auditEntry struct {
	At       time.Time `json:"at"`
	ID       string    `json:"requestId"`
	Actor    string    `json:"actor"`
	Method   string    `json:"method"`
	Resource string    `json:"resource"`
	App      string    `json:"app,omitempty"`
	Status   int       `json:"status"`
}

func (a *controlAudit) append(e auditEntry) error {
	if a.path == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(a.path), 0700); err != nil {
		return err
	}
	if info, err := os.Stat(a.path); err == nil && info.Size() >= auditLimit {
		// A single previous segment bounds retention and disk use.
		if err := os.Rename(a.path, a.path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(a.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(e)
}

func (a *controlAudit) read() ([]auditEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entries := make([]auditEntry, 0)
	for _, path := range []string{a.path + ".1", a.path} {
		f, err := os.Open(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		scan := bufio.NewScanner(io.LimitReader(f, auditLimit+8192))
		for scan.Scan() {
			var e auditEntry
			if json.Unmarshal(scan.Bytes(), &e) == nil {
				entries = append(entries, e)
			}
		}
		err = scan.Err()
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(entries) > 300 {
		entries = entries[len(entries)-300:]
	}
	return entries, nil
}

type auditResponse struct {
	http.ResponseWriter
	status int
	actor  string
}

func (w *auditResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *auditResponse) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *auditResponse) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (a *controlAuth) auditRequest(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func()) {
	if controlRead(r.Method) {
		return w, func() {}
	}
	wrapped := &auditResponse{ResponseWriter: w, actor: "anonymous"}
	id, _ := credentialRandom(12)
	w.Header().Set("X-Request-ID", id)
	resource, app := auditResource(r.URL.Path)
	return wrapped, func() {
		code := wrapped.status
		if code == 0 {
			code = 200
		}
		if code == 401 || len(app) > 128 {
			app = ""
		}
		if err := a.audit.append(auditEntry{At: time.Now(), ID: id, Actor: wrapped.actor, Method: r.Method, Resource: resource, App: app, Status: code}); err != nil {
			log.Warn("management audit write failed")
		}
	}
}

func setAuditActor(w http.ResponseWriter, p controlPrincipal, username string) {
	if aw, ok := w.(*auditResponse); ok && p.Kind != "" {
		aw.actor = p.Kind
		if p.Kind == "session" {
			aw.actor += "/" + username
		}
		if p.Kind == "key" {
			aw.actor += "/" + p.ID
		}
	}
}

func auditResource(path string) (string, string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 4 && parts[0] == "api" && parts[1] == "v1" && parts[2] == "apps" {
		name := "apps"
		if len(parts) >= 5 {
			switch parts[4] {
			case "actions", "config", "jobs", "logs":
				name += "/" + parts[4]
			}
		}
		if len(parts) >= 6 && parts[4] == "actions" && (parts[5] == "start" || parts[5] == "stop" || parts[5] == "restart") {
			name += "/" + parts[5]
		}
		return name, parts[3]
	}
	if len(parts) >= 3 && (parts[0] == "webhooks" || (parts[0] == "api" && parts[1] == "programs")) {
		if parts[0] == "webhooks" {
			return "webhook", parts[1]
		}
		return "legacy/program", parts[2]
	}
	if len(parts) >= 3 && parts[0] == "api" && parts[1] == "v1" {
		switch parts[2] {
		case "host":
			if len(parts) == 6 && parts[3] == "processes" && parts[5] == "stop" {
				if pid, err := strconv.ParseInt(parts[4], 10, 32); err == nil && pid > 1 {
					return "host/processes/" + strconv.FormatInt(pid, 10) + "/stop", ""
				}
				return "host/processes/stop", ""
			}
		case "auth", "keys", "apps", "operations", "jobs", "settings", "config", "nodes":
			return parts[2], ""
		}
	}
	return "management", ""
}
