package main

import (
	"bufio"
	"context"
	"encoding/base64"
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
	"testing"
	"time"

	"github.com/gorilla/mux"
)

func newAppAPIFixture(t *testing.T) (*Supervisor, *mux.Router) {
	t.Helper()
	oldDir := defaultGopmDir
	defaultGopmDir = t.TempDir()
	s := &Supervisor{ConfigDir: filepath.Join(defaultGopmDir, "conf"), pgMap: map[string]Program{}, procMap: map[string]*Process{}, eventB: NewWriteBroadcaster(4096)}
	s.hookCtx, s.hookCancel = context.WithCancel(context.Background())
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
		defaultGopmDir = oldDir
	})
	r := mux.NewRouter()
	if err := registerAppAPI(r, s); err != nil {
		t.Fatal(err)
	}
	return s, r
}

func putAppAPIFixture(t *testing.T, s *Supervisor, pg Program) {
	t.Helper()
	if pg.Command == "" {
		pg.Command = "exit 23"
	}
	if pg.Dir == "" {
		pg.Dir = t.TempDir()
	}
	if err := s.addOrUpdateProgram(pg); err != nil {
		t.Fatal(err)
	}
}

func appFixtureKey(id string, scopes, apps []string) controlPrincipal {
	return controlPrincipal{Kind: "key", ID: id, Scopes: scopes, Apps: apps}
}

func appFixtureRequest(t *testing.T, r http.Handler, identity controlPrincipal, method, path, key, body string, expected int) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	request = request.WithContext(context.WithValue(request.Context(), controlContextKey{}, identity))
	response := httptest.NewRecorder()
	r.ServeHTTP(response, request)
	if response.Code != expected {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, response.Code, expected, response.Body)
	}
	return response
}

func appFixtureDecode[T any](t *testing.T, res *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(res.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode %s: %v", res.Body, err)
	}
	return value
}

func appFixtureAwait(t *testing.T, r http.Handler, identity controlPrincipal, location string) appExecution {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for {
		res := appFixtureRequest(t, r, identity, http.MethodGet, location, "", "", http.StatusOK)
		current := appFixtureDecode[appExecution](t, res)
		if current.FinishedAt != nil {
			return current
		}
		if time.Now().After(deadline) {
			t.Fatalf("execution still %s at %s", current.Status, location)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAppAPIReadScopesAndCapabilities(t *testing.T) {
	s, r := newAppAPIFixture(t)
	putAppAPIFixture(t, s, Program{Name: "alpha", DisplayName: "Alpha Service", Environ: []string{"TOKEN=temp-fixture-secret"}})
	putAppAPIFixture(t, s, Program{Name: "beta"})
	identity := appFixtureKey("read", []string{"apps:read"}, []string{"alpha"})
	res := appFixtureRequest(t, r, identity, http.MethodGet, "/api/v1/apps", "", "", http.StatusOK)
	list := appFixtureDecode[[]appStatus](t, res)
	if len(list) != 1 || list[0].ID != "alpha" || list[0].Name != "Alpha Service" || list[0].Status != "stopped" || list[0].DesiredState != "stopped" || list[0].AppliedVersion != 1 || list[0].SavedVersion != 1 {
		t.Fatalf("unexpected application list: %+v", list)
	}
	capabilities := list[0].Capabilities
	if len(capabilities.Actions) != 0 || capabilities.HistoricalLogs || capabilities.LogStream || capabilities.Desktop || capabilities.ServiceControl || capabilities.Platform != runtime.GOOS {
		t.Fatalf("unexpected capabilities: %+v", capabilities)
	}
	if strings.Contains(res.Body.String(), "temp-fixture-secret") || strings.Contains(res.Body.String(), "exit 23") {
		t.Fatalf("application list leaked configuration: %s", res.Body)
	}
	appFixtureRequest(t, r, identity, http.MethodGet, "/api/v1/apps/beta", "", "", http.StatusForbidden)
	appFixtureRequest(t, r, appFixtureKey("logs", []string{"logs:read"}, []string{"alpha"}), http.MethodGet, "/api/v1/apps", "", "", http.StatusForbidden)
	appFixtureRequest(t, r, identity, http.MethodPost, "/api/v1/apps/alpha/actions/stop", "", "", http.StatusForbidden)
}

func appFixtureIdleCommand(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`"%s" "-test.run=^TestAppAPIFixtureProcess$" -- idle`, exe)
	}
	return fmt.Sprintf("exec %q -test.run=^TestAppAPIFixtureProcess$ -- idle", exe)
}

func TestAppAPIActionOrderIdempotencyAndRecovery(t *testing.T) {
	s, r := newAppAPIFixture(t)
	putAppAPIFixture(t, s, Program{Name: "alpha", Command: appFixtureIdleCommand(t), StopTimeout: 1})
	putAppAPIFixture(t, s, Program{Name: "beta", Dir: filepath.Join(t.TempDir(), "missing")})
	identity := appFixtureKey("ops", []string{"apps:operate"}, []string{"alpha", "beta"})
	other := appFixtureKey("other", []string{"apps:operate"}, []string{"beta"})
	prefix := "/api/v1/apps/alpha/actions/"
	action := func(name, key string) *httptest.ResponseRecorder {
		return appFixtureRequest(t, r, identity, http.MethodPost, prefix+name, key, "{}", http.StatusAccepted)
	}
	s.opMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.opMu.Unlock()
		}
	}()
	start := action("start", "first")
	startRecord := appFixtureDecode[appExecution](t, start)
	restart := action("restart", "second")
	stop := action("stop", "third")
	replay := action("restart", "second")
	if replay.Header().Get("Location") != restart.Header().Get("Location") || startRecord.Status != "queued" {
		t.Fatalf("queued action or retry changed: %s / %s", start.Body, replay.Body)
	}
	if _, err := os.Stat(filepath.Join(s.ConfigDir, "app-executions", startRecord.ID+".json")); err != nil {
		t.Fatalf("accepted record was not saved: %v", err)
	}
	s.opMu.Unlock()
	locked = false
	var previous appExecution
	for _, response := range []*httptest.ResponseRecorder{start, restart, stop} {
		location := response.Header().Get("Location")
		current := appFixtureAwait(t, r, identity, location)
		if current.Status != "succeeded" || previous.FinishedAt != nil && current.StartedAt.Before(*previous.FinishedAt) {
			t.Fatalf("application actions ran out of order or failed: previous %+v current %+v", previous, current)
		}
		previous = current
		appFixtureRequest(t, r, other, http.MethodGet, location, "", "", http.StatusForbidden)
	}
	bad := appFixtureRequest(t, r, identity, http.MethodPost, "/api/v1/apps/beta/actions/start", "bad", "", http.StatusAccepted)
	result := appFixtureAwait(t, r, identity, bad.Header().Get("Location"))
	if result.Status != "failed" || result.Error == "" {
		t.Fatalf("startup failure reported as %+v", result)
	}

	interruptedID := "5d0f53aaab4f489da72bfab8a230071e"
	interrupted := appExecutionRecord{appExecution: appExecution{ID: interruptedID, AppID: "alpha", Action: "start", Status: "running", CreatedAt: time.Now()}, Owner: identity.ID}
	data, err := json.Marshal(interrupted)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicSave(filepath.Join(s.ConfigDir, "app-executions", interruptedID+".json"), data); err != nil {
		t.Fatal(err)
	}
	recovered := mux.NewRouter()
	if err := registerAppAPI(recovered, s); err != nil {
		t.Fatal(err)
	}
	result = appFixtureAwait(t, recovered, identity, "/api/v1/operations/"+interruptedID)
	if result.Status != "interrupted" || result.Error == "" {
		t.Fatalf("interrupted operation reported as %+v", result)
	}
	replay = appFixtureRequest(t, recovered, identity, http.MethodPost, prefix+"restart", "second", "", http.StatusAccepted)
	if replay.Header().Get("Location") != restart.Header().Get("Location") {
		t.Fatalf("replay generated a new operation after recovery: %s", replay.Body)
	}
}

func TestAppAPILogPagesScopeAndRedaction(t *testing.T) {
	s, r := newAppAPIFixture(t)
	putAppAPIFixture(t, s, Program{Name: "alpha", Environ: []string{"TOKEN=secret-1234"}})
	putAppAPIFixture(t, s, Program{Name: "beta"})
	identity := appFixtureKey("logs", []string{"logs:read"}, []string{"alpha"})
	dir := filepath.Join(defaultGopmDir, "log", "alpha")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "output-2026-11-29T00-00-00.000.log"), []byte("log=secret-1234\n"), 0600); err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(dir, "output.log")
	if err := os.WriteFile(active, []byte("active\n"), 0600); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/apps/alpha/logs"
	first := appFixtureDecode[appLogPage](t, appFixtureRequest(t, r, identity, http.MethodGet, path+"?limit=7", "", "", http.StatusOK))
	if first.Data != "log=***" || first.BytesRead != 7 || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second := appFixtureDecode[appLogPage](t, appFixtureRequest(t, r, identity, http.MethodGet, path+"?cursor="+url.QueryEscape(first.NextCursor), "", "", http.StatusOK))
	if second.Data != "********\nactive\n" || second.HasMore || second.NextCursor == "" {
		t.Fatalf("unexpected next page: %+v", second)
	}
	appFixtureRequest(t, r, identity, http.MethodGet, "/api/v1/apps/beta/logs", "", "", http.StatusForbidden)
	appFixtureRequest(t, r, identity, http.MethodGet, path+"?limit=999999", "", "", http.StatusBadRequest)
	if err := os.WriteFile(active, []byte("rotated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	appFixtureRequest(t, r, identity, http.MethodGet, path+"?cursor="+url.QueryEscape(second.NextCursor), "", "", http.StatusConflict)
	putAppAPIFixture(t, s, Program{Name: "ALPHA"})
	appFixtureRequest(t, r, identity, http.MethodGet, path, "", "", http.StatusConflict)
}

func TestAppAPILogPagesRedactEncodedValues(t *testing.T) {
	s, r := newAppAPIFixture(t)
	putAppAPIFixture(t, s, Program{Name: "alpha", Environ: []string{"TOKEN=令牌", "OTHER=值𠀀"}})
	identity := appFixtureKey("logs", []string{"logs:read"}, []string{"alpha"})
	// GBK output followed by synthetic secrets written in GBK and GB18030.
	log := []byte("\xd6\xd0 \xc1\xee\xc5\xc6 \xd6\xb5\x95\x32\x82\x36\n")
	if err := atomicSave(filepath.Join(defaultGopmDir, "log", "alpha", "output.log"), log); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/apps/alpha/logs"
	first := appFixtureDecode[appLogPage](t, appFixtureRequest(t, r, identity, http.MethodGet, path+"?limit=4", "", "", http.StatusOK))
	raw, err := base64.StdEncoding.DecodeString(first.DataBase64)
	if err != nil || string(raw) != "\xd6\xd0 *" || !first.HasMore || first.NextCursor == "" {
		t.Fatal("first page did not preserve the ordinary GBK bytes and mask the secret prefix")
	}
	second := appFixtureDecode[appLogPage](t, appFixtureRequest(t, r, identity, http.MethodGet, path+"?cursor="+url.QueryEscape(first.NextCursor), "", "", http.StatusOK))
	if second.Data != "*** ******\n" || second.DataBase64 != "" || second.HasMore {
		t.Fatal("second page did not mask the remaining encoded secret bytes")
	}
}

func TestAppAPILogStreamCancellation(t *testing.T) {
	s, r := newAppAPIFixture(t)
	putAppAPIFixture(t, s, Program{Name: "alpha"})
	identity := appFixtureKey("logs", []string{"logs:read"}, []string{"alpha"})
	if err := atomicSave(filepath.Join(defaultGopmDir, "log", "alpha", "output.log"), []byte("from fixture\n")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handlerDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		defer close(handlerDone)
		streamCtx, stop := context.WithCancel(request.Context())
		defer stop()
		stopAfterCancel := context.AfterFunc(ctx, stop)
		defer stopAfterCancel()
		r.ServeHTTP(w, request.WithContext(context.WithValue(streamCtx, controlContextKey{}, identity)))
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL+"/api/v1/apps/alpha/logs", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept", "text/event-stream")
	server.Client().Timeout = 3 * time.Second
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("SSE request returned %s %q", response.Status, response.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() && !strings.HasPrefix(scanner.Text(), "data: ") {
	}
	if !strings.Contains(scanner.Text(), "from fixture") {
		t.Fatalf("unexpected SSE message %q: %v", scanner.Text(), scanner.Err())
	}
	cancel()
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("log stream survived authorization context cancellation")
	}
}

func TestAppAPIFixtureProcess(t *testing.T) {
	for i, arg := range os.Args {
		if arg != "--" || i+1 >= len(os.Args) {
			continue
		}
		switch os.Args[i+1] {
		case "idle":
			time.Sleep(30 * time.Second)
		case "args":
			data, _ := json.Marshal(os.Args[i+2:])
			_, _ = os.Stdout.Write(data)
			os.Exit(0)
		case "large":
			_, _ = io.WriteString(os.Stdout, strings.Repeat("X", maxAppJobOutput+1024))
			os.Exit(7)
		}
	}
}
