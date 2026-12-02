package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

const testNodeCredential = "gopm_testNode.a_unique_node_secret"

func nodeTestSession() controlPrincipal {
	return controlPrincipal{Admin: true, Kind: "session", RecentUntil: time.Now().Add(time.Minute)}
}

func nodeTestRequest(router http.Handler, identity controlPrincipal, method, path, body string, headers http.Header) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if headers != nil {
		request.Header = headers.Clone()
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	request = request.WithContext(context.WithValue(request.Context(), controlContextKey{}, identity))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func nodeTestAssertStatus(t *testing.T, response *httptest.ResponseRecorder, expected int) {
	t.Helper()
	if response.Code != expected {
		t.Fatalf("got status %d, want %d: %s", response.Code, expected, response.Body.String())
	}
}

func nodeTestCreate(testNodeID, endpoint, credential string) string {
	return fmt.Sprintf(`{"id":%q,"name":"Remote node","baseUrl":%q,"credential":%q}`, testNodeID, endpoint, credential)
}

func TestNodeEndpoint(t *testing.T) {
	for _, test := range []struct {
		input         string
		allowLoopback bool
		want          string
	}{
		{"https://NODE.example:8443/", false, "https://node.example:8443"},
		{"https://node.internal", false, "https://node.internal"},
		{"https://[::1]:443", false, "https://[::1]:443"},
		{"http://127.0.0.1:9000", true, "http://127.0.0.1:9000"},
		{"http://[::1]:9000", true, "http://[::1]:9000"},
		{"http://127.0.0.1:9000", false, ""},
		{"http://localhost:9000", true, ""},
		{"http://192.0.2.1:9000", true, ""},
		{"https://name:secret@node.example", false, ""},
		{"https://node.example/path", false, ""},
		{"https://node.example/%2f", false, ""},
		{"https://node.example?", false, ""},
		{"https://node.example#", false, ""},
		{"https://node.example:65536", false, ""},
		{"https://node.example:", false, ""},
		{"https://[::1%25en0]", false, ""},
		{"https://[not-ip]", false, ""},
		{"https://", false, ""},
	} {
		t.Run(test.input, func(t *testing.T) {
			endpoint, err := parseNodeEndpoint(test.input, test.allowLoopback)
			if test.want == "" {
				if err == nil {
					t.Fatalf("accepted invalid endpoint: %s", endpoint)
				}
				return
			}
			if err != nil || endpoint.String() != test.want {
				t.Fatalf("got %v, %v, want %s", endpoint, err, test.want)
			}
		})
	}
}

func TestNodeConfiguration(t *testing.T) {
	root := t.TempDir()
	router := mux.NewRouter()
	if err := registerNodeAPI(router, &Supervisor{ConfigDir: root}); err != nil {
		t.Fatal(err)
	}
	session := nodeTestSession()
	local := controlPrincipal{Admin: true, Kind: "local"}
	list := "/api/v1/nodes"
	item := list + "/test-node"
	input := nodeTestCreate("test-node", "https://test.example/", testNodeCredential)

	response := nodeTestRequest(router, local, http.MethodGet, list, "", nil)
	nodeTestAssertStatus(t, response, http.StatusOK)
	if strings.TrimSpace(response.Body.String()) != "[]" {
		t.Fatalf("unexpected new store view: %s", response.Body)
	}
	nodeTestAssertStatus(t, nodeTestRequest(router, controlPrincipal{}, http.MethodGet, list, "", nil), http.StatusUnauthorized)
	nodeTestAssertStatus(t, nodeTestRequest(router, local, http.MethodPost, list, input, nil), http.StatusForbidden)
	nodeTestAssertStatus(t, nodeTestRequest(router, controlPrincipal{Admin: true, Kind: "legacy"}, http.MethodPost, list, input, nil), http.StatusForbidden)
	nodeTestAssertStatus(t, nodeTestRequest(router, controlPrincipal{Kind: "key"}, http.MethodGet, list, "", nil), http.StatusForbidden)
	nodeTestAssertStatus(t, nodeTestRequest(router, controlPrincipal{Admin: true, Kind: "session"}, http.MethodPost, list, input, nil), http.StatusForbidden)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPost, list, nodeTestCreate("test-node", "http://127.0.0.1", testNodeCredential), nil), http.StatusBadRequest)

	response = nodeTestRequest(router, session, http.MethodPost, list, input, nil)
	nodeTestAssertStatus(t, response, http.StatusCreated)
	if strings.Contains(response.Body.String(), testNodeCredential) || strings.Contains(response.Body.String(), `"credential"`) {
		t.Fatal("node creation response disclosed its credential")
	}
	var node nodeView
	if err := json.Unmarshal(response.Body.Bytes(), &node); err != nil || node.BaseURL != "https://test.example" || node.Version != 1 || !node.CredentialConfigured {
		t.Fatalf("invalid node view: %+v %v", node, err)
	}
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPost, list, input, nil), http.StatusConflict)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPost, list, nodeTestCreate("other", "https://other.example", testNodeCredential), nil), http.StatusConflict)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPatch, item, `{"name":"stale","version":0}`, nil), http.StatusConflict)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPatch, item, `{"baseUrl":"https://other.example","version":1}`, nil), http.StatusBadRequest)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPatch, item, `{"credential":"","version":1}`, nil), http.StatusBadRequest)

	response = nodeTestRequest(router, session, http.MethodPatch, item, `{"name":"Renamed node","version":1}`, nil)
	nodeTestAssertStatus(t, response, http.StatusOK)
	if err := json.Unmarshal(response.Body.Bytes(), &node); err != nil || node.Name != "Renamed node" || node.Version != 2 {
		t.Fatalf("invalid updated node view: %+v %v", node, err)
	}
	const rotatedCredential = "gopm_rotated.a_new_unique_node_secret"
	response = nodeTestRequest(router, session, http.MethodPatch, item, fmt.Sprintf(`{"baseUrl":"https://other.example/","credential":%q,"version":2}`, rotatedCredential), nil)
	nodeTestAssertStatus(t, response, http.StatusOK)
	if strings.Contains(response.Body.String(), rotatedCredential) {
		t.Fatal("node update response disclosed the rotated credential")
	}
	path := filepath.Join(root, "nodes.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("node store mode is %o", info.Mode().Perm())
	}
	disk, err := openNodeAPI(path, false)
	if err != nil {
		t.Fatalf("node store failed to reload: %v", err)
	}
	stored := disk.store.Nodes["test-node"]
	if stored.Credential != rotatedCredential || stored.Version != 3 || stored.BaseURL != "https://other.example" {
		t.Fatal("node store did not persist the updated credential, version and endpoint")
	}
	router = mux.NewRouter()
	disk.register(router)
	response = nodeTestRequest(router, local, http.MethodGet, list, "", nil)
	nodeTestAssertStatus(t, response, http.StatusOK)
	if strings.Contains(response.Body.String(), testNodeCredential) || !strings.Contains(response.Body.String(), `"name":"Renamed node"`) {
		t.Fatal("list did not return the expected sanitized node")
	}
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodDelete, item+"?version=1", "", nil), http.StatusConflict)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodDelete, item+"?version=3", "", nil), http.StatusNoContent)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodGet, item+"/apps", "", nil), http.StatusNotFound)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPost, list, input, nil), http.StatusCreated)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodDelete, item+"?version=3", "", nil), http.StatusConflict)
}

func TestNodeStoreFailureLeavesPublishedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.json")
	api, err := openNodeAPI(path, false)
	if err != nil {
		t.Fatal(err)
	}
	router := mux.NewRouter()
	api.register(router)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	session := nodeTestSession()
	list := "/api/v1/nodes"
	response := nodeTestRequest(router, session, http.MethodPost, list, nodeTestCreate("test-node", "https://test.example", testNodeCredential), nil)
	nodeTestAssertStatus(t, response, http.StatusInternalServerError)
	response = nodeTestRequest(router, session, http.MethodGet, list, "", nil)
	nodeTestAssertStatus(t, response, http.StatusOK)
	if strings.TrimSpace(response.Body.String()) != "[]" {
		t.Fatalf("failed write changed published state: %s", response.Body)
	}
	if _, err := openNodeAPI(path, false); err == nil {
		t.Fatal("non-regular node store accepted")
	}
	invalid := filepath.Join(t.TempDir(), "nodes.json")
	if err := atomicSave(invalid, []byte(`{"schema":1,"revision":1,"nodes":{"test-node":{"id":"test-node","name":"Test","baseUrl":"https://test.example","version":1}}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := openNodeAPI(invalid, false); err == nil {
		t.Fatal("node store with missing credential accepted")
	}
}

func TestNodeAuthenticatedTLSForwarding(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testNodeCredential || r.Header.Get("Cookie") != "" {
			t.Error("upstream did not receive only the node's bearer credential")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[]`)
	}))
	defer upstream.Close()

	root := t.TempDir()
	api, err := openNodeAPI(filepath.Join(root, "nodes.json"), false)
	if err != nil {
		t.Fatal(err)
	}
	router := mux.NewRouter()
	api.register(router)
	auth, err := openControlAuth(filepath.Join(root, "security.json"), "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	handler := auth.wrap(router)
	request := httptest.NewRequest(http.MethodPost, "http://localhost/api/v1/auth/setup", strings.NewReader(`{"username":"test-admin","password":"node-test-admin-password"}`))
	request.RemoteAddr = "127.0.0.1:50000"
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	nodeTestAssertStatus(t, response, http.StatusNoContent)
	cookies := response.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("setup did not issue the administrator session")
	}
	cookie := cookies[0]
	list := "/api/v1/nodes"
	input := nodeTestCreate("tls-node", upstream.URL, testNodeCredential)
	browser := http.Header{"Cookie": {cookie.Name + "=" + cookie.Value}}
	nodeTestAssertStatus(t, nodeTestRequest(handler, controlPrincipal{}, http.MethodPost, list, input, browser), http.StatusForbidden)
	browser.Set("X-CSRF-Token", credentialDigest("csrf:"+cookie.Value))
	nodeTestAssertStatus(t, nodeTestRequest(handler, controlPrincipal{}, http.MethodPost, list, input, browser), http.StatusCreated)
	apps := list + "/tls-node/apps"
	nodeTestAssertStatus(t, nodeTestRequest(handler, controlPrincipal{}, http.MethodGet, apps, "", nil), http.StatusUnauthorized)
	nodeTestAssertStatus(t, nodeTestRequest(handler, controlPrincipal{}, http.MethodGet, apps, "", browser), http.StatusBadGateway)
	if requests.Load() != 0 {
		t.Fatal("the node credential reached a server with an untrusted certificate")
	}

	transport := api.client.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	api.client.Transport = transport
	defer transport.CloseIdleConnections()
	nodeTestAssertStatus(t, nodeTestRequest(handler, controlPrincipal{}, http.MethodGet, apps, "", browser), http.StatusOK)
	if requests.Load() != 1 {
		t.Fatal("the authenticated request did not reach the trusted TLS node")
	}
}

func TestNodeForwarding(t *testing.T) {
	var redirectCalls atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectCalls.Add(1)
	}))
	defer redirectTarget.Close()

	var upstreamCalls atomic.Int32
	const app = "应用 alpha"
	const operation = "6a620701ad1b48f280bafdae20d44a9a"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testNodeCredential {
			t.Error("upstream did not receive the dedicated node credential")
		}
		for _, name := range []string{"Cookie", "X-CSRF-Token", "Origin", "X-Forwarded-For", "Proxy-Authorization", "X-Arbitrary-Header"} {
			if r.Header.Get(name) != "" {
				t.Errorf("inbound %s reached upstream", name)
			}
		}
		if body, err := io.ReadAll(r.Body); err != nil || len(body) != 0 {
			t.Errorf("inbound body reached upstream, read error %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "gopm_session=node-poisoned-cookie")
		w.Header().Set("WWW-Authenticate", "Basic realm=node")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/apps":
			if r.URL.RawQuery != "" {
				t.Errorf("unexpected upstream query: %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `[{"id":"application","name":"<remote>"}]`)
		case r.URL.Path == "/api/v1/apps/"+app+"/logs":
			if r.URL.RawQuery != "cursor=YWJj&limit=64" {
				t.Errorf("unexpected log query: %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"data":"hello"}`)
		case r.URL.Path == "/api/v1/apps/"+app+"/actions/restart" && r.Method == http.MethodPost:
			if key := r.Header.Get("Idempotency-Key"); len(key) != 64 {
				t.Error("action did not receive a normalized idempotency key")
			}
			w.Header().Set("Location", redirectTarget.URL)
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprintf(w, `{"id":%q}`, operation)
		case r.URL.Path == "/api/v1/operations/"+operation:
			_, _ = io.WriteString(w, `{"status":"queued"}`)
		case r.URL.Path == "/api/v1/apps/redirect":
			http.Redirect(w, r, redirectTarget.URL, http.StatusTemporaryRedirect)
		case r.URL.Path == "/api/v1/apps/echo":
			_, _ = fmt.Fprintf(w, `{"secret":"\u0067%s"}`, testNodeCredential[1:])
		case r.URL.Path == "/api/v1/apps/refused":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprintf(w, `{"secret":%q}`, testNodeCredential)
		default:
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer upstream.Close()

	api, err := openNodeAPI(filepath.Join(t.TempDir(), "nodes.json"), true)
	if err != nil {
		t.Fatal(err)
	}
	router := mux.NewRouter()
	api.register(router)
	session := nodeTestSession()
	list := "/api/v1/nodes"
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPost, list, nodeTestCreate("test-node", upstream.URL, testNodeCredential), nil), http.StatusCreated)
	apps := list + "/test-node/apps"
	appPath := apps + "/" + url.PathEscape(app)
	header := http.Header{
		"Authorization":       {"Basic incoming-not-forwarded"},
		"Cookie":              {"gopm_session=master-session"},
		"Origin":              {"https://master.example"},
		"X-Csrf-Token":        {"master-csrf"},
		"X-Forwarded-For":     {"192.0.2.2"},
		"Proxy-Authorization": {"Basic proxy-stuff"},
		"X-Arbitrary-Header":  {"never forward"},
		"Idempotency-Key":     {"request-id"},
	}

	response := nodeTestRequest(router, session, http.MethodGet, apps+"?baseUrl="+url.QueryEscape(redirectTarget.URL), "", header)
	nodeTestAssertStatus(t, response, http.StatusOK)
	if response.Header().Get("Set-Cookie") != "" || response.Header().Get("WWW-Authenticate") != "" || strings.Contains(response.Body.String(), "<remote>") {
		t.Fatal("upstream header or unsafe body reached caller")
	}
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodGet, appPath+"/logs?limit=64&cursor=YWJj&host=ignored", "", header), http.StatusOK)
	response = nodeTestRequest(router, session, http.MethodPost, appPath+"/actions/restart", `{}`, header)
	nodeTestAssertStatus(t, response, http.StatusAccepted)
	operationPath := list + "/test-node/operations/" + operation
	if actual := response.Header().Get("Location"); actual != operationPath {
		t.Fatalf("got operation Location %q, want %q", actual, operationPath)
	}
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodGet, operationPath, "", header), http.StatusOK)

	for _, name := range []string{"redirect", "echo", "refused"} {
		response = nodeTestRequest(router, session, http.MethodGet, apps+"/"+name, "", header)
		nodeTestAssertStatus(t, response, http.StatusBadGateway)
		if response.Header().Get("Location") != "" || strings.Contains(response.Body.String(), testNodeCredential) {
			t.Fatalf("unsafe %s response forwarded", name)
		}
	}
	calls := upstreamCalls.Load()
	local := controlPrincipal{Admin: true, Kind: "local"}
	nodeTestAssertStatus(t, nodeTestRequest(router, local, http.MethodGet, apps, "", nil), http.StatusForbidden)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodGet, list+"/missing/apps", "", nil), http.StatusNotFound)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPost, appPath+"/actions/restart", `{"remote":"host"}`, nil), http.StatusBadRequest)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodGet, apps+"/%252e%252e", "", nil), http.StatusBadRequest)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodGet, "/distributed/"+strings.TrimPrefix(upstream.URL, "http://")+"/api/programs", "", nil), http.StatusGone)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodPost, "/distributed/join", "", nil), http.StatusGone)
	nodeTestAssertStatus(t, nodeTestRequest(router, session, http.MethodGet, "/distributed/api/programs", "", nil), http.StatusOK)
	if upstreamCalls.Load() != calls || redirectCalls.Load() != 0 {
		t.Fatal("rejected requests reached an upstream destination")
	}
}
