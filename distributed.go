package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

const (
	maxNodes        = 128
	maxNodeStore    = 1 << 20
	maxNodeResponse = 2 << 20
)

var (
	nodeIDPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	nodeHostLabel     = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	nodeBearerPattern = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)
)

type outboundNode struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	BaseURL    string `json:"baseUrl"`
	Version    uint64 `json:"version"`
	Credential string `json:"credential"`
}

type nodeView struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	BaseURL              string `json:"baseUrl"`
	Version              uint64 `json:"version"`
	CredentialConfigured bool   `json:"credentialConfigured"`
}

func (n outboundNode) view() nodeView {
	return nodeView{ID: n.ID, Name: n.Name, BaseURL: n.BaseURL, Version: n.Version, CredentialConfigured: n.Credential != ""}
}

type nodeChange struct {
	ID         string  `json:"id"`
	Name       *string `json:"name"`
	BaseURL    *string `json:"baseUrl"`
	Credential *string `json:"credential"`
	Version    *uint64 `json:"version"`
}

type nodeStore struct {
	Schema   int                     `json:"schema"`
	Revision uint64                  `json:"revision"`
	Nodes    map[string]outboundNode `json:"nodes"`
}

type nodeAPI struct {
	path              string
	allowLoopbackHTTP bool
	client            *http.Client
	mu                sync.RWMutex
	store             nodeStore
}

func registerNodeAPI(r *mux.Router, s *Supervisor) error {
	a, err := openNodeAPI(filepath.Join(s.ConfigDir, "nodes.json"), false)
	if err != nil {
		return err
	}
	a.register(r)
	return nil
}

func openNodeAPI(path string, allowLoopbackHTTP bool) (*nodeAPI, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxConnsPerHost = 8
	transport.MaxResponseHeaderBytes = 64 << 10
	a := &nodeAPI{
		path: path, allowLoopbackHTTP: allowLoopbackHTTP,
		client: &http.Client{
			Transport: transport, Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		store: nodeStore{Schema: 1, Nodes: make(map[string]outboundNode)},
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxNodeStore || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("invalid node store permissions, type or size")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxNodeStore+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxNodeStore || json.Unmarshal(data, &a.store) != nil || a.store.Schema != 1 || a.store.Nodes == nil || len(a.store.Nodes) > maxNodes {
		return nil, errors.New("invalid node store")
	}
	credentials := make(map[string]bool, len(a.store.Nodes))
	for id, node := range a.store.Nodes {
		if id != node.ID || node.Version == 0 || node.Version > a.store.Revision || a.validate(node) != nil || credentials[node.Credential] {
			return nil, errors.New("invalid node store entry")
		}
		credentials[node.Credential] = true
	}
	return a, nil
}

func (a *nodeAPI) register(r *mux.Router) {
	const resource = "/api/v1/nodes"
	r.HandleFunc(resource, a.list).Methods(http.MethodGet)
	r.HandleFunc(resource, a.change).Methods(http.MethodPost)
	r.HandleFunc(resource+"/{node}", a.change).Methods(http.MethodPatch, http.MethodDelete)
	r.HandleFunc(resource+"/{node}/apps", a.forward("/api/v1/apps", "")).Methods(http.MethodGet)
	r.HandleFunc(resource+"/{node}/apps/{app}", a.forward("/api/v1/apps/", "")).Methods(http.MethodGet)
	r.HandleFunc(resource+"/{node}/apps/{app}/actions/{action:start|stop|restart}", a.forward("/api/v1/apps/", "/actions/")).Methods(http.MethodPost)
	r.HandleFunc(resource+"/{node}/operations/{operation}", a.forward("/api/v1/operations/", "")).Methods(http.MethodGet)
	r.HandleFunc(resource+"/{node}/apps/{app}/logs", a.forward("/api/v1/apps/", "/logs")).Methods(http.MethodGet)

	// The older dashboard may still request its aggregate. It does not initiate
	// outbound calls. All other legacy routes are retired.
	r.HandleFunc("/distributed/api/programs", func(w http.ResponseWriter, r *http.Request) {
		if nodeAccess(w, r, true) {
			controlJSON(w, http.StatusOK, map[string]any{})
		}
	}).Methods(http.MethodGet)
	r.PathPrefix("/distributed/").HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nodeError(w, http.StatusGone, "legacy distributed routes retired; use /api/v1/nodes")
	})
}

func nodeError(w http.ResponseWriter, status int, message string) {
	controlJSON(w, status, map[string]string{"error": message})
}

func nodeAccess(w http.ResponseWriter, r *http.Request, allowLocal bool) bool {
	identity := controlIdentity(r)
	if identity.Admin && (identity.Kind == "session" || (allowLocal && identity.Kind == "local")) {
		return true
	}
	status := http.StatusForbidden
	if identity.Kind == "" {
		status = http.StatusUnauthorized
	}
	nodeError(w, status, "administrator session required")
	return false
}

func (a *nodeAPI) validate(n outboundNode) error {
	if !nodeIDPattern.MatchString(n.ID) {
		return errors.New("node ID must be 1 to 63 lowercase letters, digits, underscores or hyphens and start with a letter or digit")
	}
	if n.Name == "" || len(n.Name) > 128 || strings.ContainsFunc(n.Name, func(r rune) bool { return r < 32 || r == 127 }) {
		return errors.New("node name must be 1 to 128 bytes without control characters")
	}
	if _, err := parseNodeEndpoint(n.BaseURL, a.allowLoopbackHTTP); err != nil {
		return err
	}
	if len(n.Credential) < 16 || len(n.Credential) > 512 || !nodeBearerPattern.MatchString(n.Credential) {
		return errors.New("an independent bearer credential of 16 to 512 bytes is required")
	}
	return nil
}

func parseNodeEndpoint(raw string, allowLoopbackHTTP bool) (*url.URL, error) {
	invalid := errors.New("node base URL must be an HTTPS origin without user info, a path, query or fragment")
	if len(raw) > 512 || strings.Contains(raw, "#") {
		return nil, invalid
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" || u.RawPath != "" ||
		(u.Path != "" && u.Path != "/") || u.ForceQuery || u.RawQuery != "" {
		return nil, invalid
	}
	host := u.Hostname()
	ip, ipErr := netip.ParseAddr(host)
	if u.Scheme != "https" && !(allowLoopbackHTTP && u.Scheme == "http" && ip.IsLoopback()) {
		return nil, invalid
	}
	if ipErr == nil {
		if ip.Zone() != "" || (ip.Is6() && !strings.HasPrefix(u.Host, "[")) {
			return nil, invalid
		}
	} else {
		if len(host) > 253 || strings.ContainsAny(u.Host, "[]") {
			return nil, invalid
		}
		for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
			if !nodeHostLabel.MatchString(label) {
				return nil, invalid
			}
		}
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, invalid
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return nil, invalid
		}
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = ""
	return u, nil
}

func (a *nodeAPI) list(w http.ResponseWriter, r *http.Request) {
	if !nodeAccess(w, r, true) {
		return
	}
	a.mu.RLock()
	nodes := make([]nodeView, 0, len(a.store.Nodes))
	for _, node := range a.store.Nodes {
		nodes = append(nodes, node.view())
	}
	a.mu.RUnlock()
	slices.SortFunc(nodes, func(a, b nodeView) int { return strings.Compare(a.ID, b.ID) })
	controlJSON(w, http.StatusOK, nodes)
}

func (a *nodeAPI) change(w http.ResponseWriter, r *http.Request) {
	if !nodeAccess(w, r, false) {
		return
	}
	if !time.Now().Before(controlIdentity(r).RecentUntil) {
		nodeError(w, http.StatusForbidden, "recent administrator sign-in required")
		return
	}
	var input nodeChange
	if r.Method == http.MethodDelete {
		version, err := strconv.ParseUint(r.URL.Query().Get("version"), 10, 64)
		if err != nil {
			nodeError(w, http.StatusBadRequest, "version is required")
			return
		}
		input.Version = &version
	} else if !decodeControlJSON(w, r, &input) {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	id := mux.Vars(r)["node"]
	current, exists := a.store.Nodes[id]
	if r.Method == http.MethodPost {
		id = input.ID
		if _, exists := a.store.Nodes[id]; exists || len(a.store.Nodes) >= maxNodes {
			nodeError(w, http.StatusConflict, "node ID already exists or node limit reached")
			return
		}
		current.ID = id
	} else {
		if !exists {
			nodeError(w, http.StatusNotFound, "node not found")
			return
		}
		if input.ID != "" && input.ID != id {
			nodeError(w, http.StatusBadRequest, "node ID cannot be changed")
			return
		}
		if input.Version == nil {
			nodeError(w, http.StatusBadRequest, "version is required")
			return
		}
		if *input.Version != current.Version {
			nodeError(w, http.StatusConflict, "node configuration changed; reload and try again")
			return
		}
	}
	next := a.store
	next.Revision++
	if next.Revision == 0 {
		nodeError(w, http.StatusInternalServerError, "node version limit reached")
		return
	}
	next.Nodes = maps.Clone(next.Nodes)
	if r.Method == http.MethodDelete {
		delete(next.Nodes, id)
	} else {
		if input.Name != nil {
			current.Name = strings.TrimSpace(*input.Name)
		}
		if input.BaseURL != nil {
			base, err := parseNodeEndpoint(strings.TrimSpace(*input.BaseURL), a.allowLoopbackHTTP)
			if err != nil {
				nodeError(w, http.StatusBadRequest, err.Error())
				return
			}
			if exists && base.String() != current.BaseURL && (input.Credential == nil || *input.Credential == current.Credential) {
				nodeError(w, http.StatusBadRequest, "a new credential is required when changing the node base URL")
				return
			}
			current.BaseURL = base.String()
		}
		if input.Credential != nil {
			current.Credential = *input.Credential
		}
		if err := a.validate(current); err != nil {
			nodeError(w, http.StatusBadRequest, err.Error())
			return
		}
		for otherID, node := range next.Nodes {
			if otherID != id && node.Credential == current.Credential {
				nodeError(w, http.StatusConflict, "node credential is already assigned")
				return
			}
		}
		current.Version = next.Revision
		next.Nodes[id] = current
	}
	data, err := json.Marshal(next)
	if err == nil {
		err = atomicSave(a.path, data)
	}
	if err != nil {
		nodeError(w, http.StatusInternalServerError, "could not save node configuration")
		return
	}
	a.store = next
	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		controlJSON(w, http.StatusCreated, current.view())
	default:
		controlJSON(w, http.StatusOK, current.view())
	}
}

func validNodeAppSegment(s string) bool {
	return s != "" && len(s) <= 256 && s != "." && s != ".." && !strings.ContainsAny(s, "/\\%") &&
		!strings.ContainsFunc(s, func(r rune) bool { return r < 32 || r == 127 })
}

func (a *nodeAPI) forward(prefix, suffix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !nodeAccess(w, r, false) {
			return
		}
		vars := mux.Vars(r)
		a.mu.RLock()
		node, exists := a.store.Nodes[vars["node"]]
		a.mu.RUnlock()
		if !exists || node.Credential == "" {
			nodeError(w, http.StatusNotFound, "node not found")
			return
		}
		base, err := parseNodeEndpoint(node.BaseURL, a.allowLoopbackHTTP)
		if err != nil {
			nodeError(w, http.StatusBadGateway, "invalid node endpoint")
			return
		}

		app, operation := vars["app"], vars["operation"]
		if (app != "" && !validNodeAppSegment(app)) || (operation != "" && !appRecordID(operation)) {
			nodeError(w, http.StatusBadRequest, "invalid remote resource ID")
			return
		}
		action := vars["action"]
		base.Path = prefix + app + operation + suffix + action
		base.RawPath = prefix + url.PathEscape(app) + operation + suffix + action
		if suffix == "/logs" {
			query, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || len(query.Get("cursor")) > 512 || len(query.Get("limit")) > 6 {
				nodeError(w, http.StatusBadRequest, "invalid log query")
				return
			}
			allowed := url.Values{}
			for _, name := range []string{"cursor", "limit"} {
				if value := query.Get(name); value != "" {
					allowed.Set(name, value)
				}
			}
			base.RawQuery = allowed.Encode()
		}
		var idempotency string
		if r.Method == http.MethodPost {
			if err := appEmptyRequest(w, r); err != nil {
				nodeError(w, http.StatusBadRequest, err.Error())
				return
			}
			idempotency, err = appIdempotencyKey(r)
			if err != nil {
				nodeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		request, err := http.NewRequestWithContext(r.Context(), r.Method, base.String(), nil)
		if err != nil {
			nodeError(w, http.StatusBadGateway, "could not create node request")
			return
		}
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Authorization", "Bearer "+node.Credential)
		if idempotency != "" {
			key := appHash([]byte(controlIdentity(r).ID + "\x00" + idempotency))
			request.Header.Set("Idempotency-Key", key)
		}
		a.doForward(w, request, node)
	}
}

func (a *nodeAPI) doForward(w http.ResponseWriter, request *http.Request, node outboundNode) {
	response, err := a.client.Do(request)
	if err != nil {
		nodeError(w, http.StatusBadGateway, "node unavailable")
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		nodeError(w, http.StatusBadGateway, "node redirect refused")
		return
	}
	if response.StatusCode == http.StatusUnauthorized {
		nodeError(w, http.StatusBadGateway, "node rejected its credential")
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		nodeError(w, response.StatusCode, "node request failed")
		return
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxNodeResponse+1))
	if err != nil || mediaType != "application/json" || readErr != nil || len(body) > maxNodeResponse {
		nodeError(w, http.StatusBadGateway, "invalid node response")
		return
	}
	// Re-encode JSON so it stays inert in browsers and an escaped credential
	// can be detected before sending a response.
	var value any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF {
		nodeError(w, http.StatusBadGateway, "invalid node response")
		return
	}
	body, err = json.Marshal(value)
	if err != nil || len(body) > maxNodeResponse || bytes.Contains(body, []byte(node.Credential)) {
		nodeError(w, http.StatusBadGateway, "invalid node response")
		return
	}
	if response.StatusCode == http.StatusAccepted && request.Method == http.MethodPost {
		if record, ok := value.(map[string]any); ok {
			if id, ok := record["id"].(string); ok && appRecordID(id) {
				w.Header().Set("Location", "/api/v1/nodes/"+node.ID+"/operations/"+id)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(body)
}
