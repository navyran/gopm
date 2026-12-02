package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gopkg.in/yaml.v2"
)

// These tests deliberately do not run in parallel: init has already read
// GOPM_HOME_DIR, so the handler factory must see an explicitly isolated root.
func regressionServer(t *testing.T) (*Supervisor, *httptest.Server) {
	t.Helper()
	oldRoot := defaultGopmDir
	defaultGopmDir = t.TempDir()
	oldConfig := liveConfiguration.Load()
	config := runtimeConfigSnapshot()
	config.Notifications = Notifications{}
	publishRuntimeConfig(config)
	t.Cleanup(func() {
		defaultGopmDir = oldRoot
		liveConfiguration.Store(oldConfig)
	})
	s, h, err := newSupervisorHandler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	server.Client().Timeout = 3 * time.Second
	t.Cleanup(func() {
		server.Close()
		for _, p := range s.procs() {
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		}
		s.eventB.CloseWriters()
		if s.hookCancel != nil {
			s.hookCancel()
		}
	})
	return s, server
}

func regressionRequest(t *testing.T, server *httptest.Server, method, path string, body []byte) []byte {
	t.Helper()
	req, err := http.NewRequest(method, server.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, data)
	}
	return data
}

func TestAPIContractPUTPersistsAndLegacyFields(t *testing.T) {
	s, server := regressionServer(t)
	payload := []byte(`{"name":"isolated","command":"never-executed-placeholder","directory":"/","environ":["ONLY_TEST=1"],"startAuto":false,"startRetries":2,"startSeconds":4,"stopTimeout":1,"user":""}`)
	var response map[string]interface{}
	if err := json.Unmarshal(regressionRequest(t, server, "PUT", "/api/programs/isolated", payload), &response); err != nil {
		t.Fatal(err)
	}
	if response["status"] != float64(0) || response["description"] != "program updated" {
		t.Fatalf("PUT response changed: %#v", response)
	}
	// Read immediately after the HTTP response; no eventual/polling allowance.
	data, err := os.ReadFile(s.programPath())
	if err != nil {
		t.Fatal(err)
	}
	var persisted []Program
	if err = yaml.Unmarshal(data, &persisted); err != nil {
		t.Fatal(err)
	}
	var want Program
	if err = json.Unmarshal(payload, &want); err != nil {
		t.Fatal(err)
	}
	if len(persisted) != 1 || !reflect.DeepEqual(persisted[0], want) {
		t.Fatalf("PUT returned before exact configuration was saved: %#v", persisted)
	}
	for _, key := range []string{"name:", "command:", "directory:", "environ:", "start_auto:", "start_retries:", "start_seconds:", "stop_timeout:"} {
		if !bytes.Contains(data, []byte(key)) {
			t.Errorf("YAML missing legacy field %q: %s", key, data)
		}
	}
	var list []map[string]json.RawMessage
	if err = json.Unmarshal(regressionRequest(t, server, "GET", "/api/programs", nil), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("program list: %s", list)
	}
	var pg map[string]json.RawMessage
	if err = json.Unmarshal(list[0]["program"], &pg); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"name", "command", "directory", "environ", "startAuto", "startRetries", "startSeconds", "stopTimeout", "user"} {
		if _, ok := pg[key]; !ok {
			t.Errorf("JSON missing legacy field %q", key)
		}
	}
	for _, key := range []string{"Notifications", "notifications", "WebHook", "webhook"} {
		if _, ok := pg[key]; ok {
			t.Errorf("JSON leaked hidden field %q", key)
		}
	}
	var get struct {
		Status int             `json:"status"`
		Value  json.RawMessage `json:"value"`
	}
	if err = json.Unmarshal(regressionRequest(t, server, "GET", "/api/programs/isolated", nil), &get); err != nil {
		t.Fatal(err)
	}
	if get.Status != 0 || !bytes.Contains(get.Value, []byte(`"program"`)) {
		t.Fatalf("GET envelope changed: %+v", get)
	}
	var status struct {
		Status int    `json:"status"`
		Value  string `json:"value"`
	}
	if err = json.Unmarshal(regressionRequest(t, server, "GET", "/api/status", nil), &status); err != nil {
		t.Fatal(err)
	}
	if status.Status != 0 || status.Value != "server is running" {
		t.Fatalf("status route changed: %+v", status)
	}
}

func TestAPIContractWebsocketRedactsAcrossWrites(t *testing.T) {
	s, server := regressionServer(t)
	pg := Program{Name: "split-log", Command: "never-executed-placeholder", Environ: []string{"TOKEN=fixture-secret"}}
	if err := s.addOrUpdateProgram(pg); err != nil {
		t.Fatal(err)
	}
	p, _ := s.getProcess(pg.Name)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws/logs/"+pg.Name, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	waitRegression(t, func() bool { return p.Output.ListenerCount() == 1 }, "log subscription not registered")
	for _, part := range []struct{ input, output string }{{"before fixture-", "before ********"}, {"secret after\n", "****** after\n"}} {
		if _, err := p.Output.Write([]byte(part.input)); err != nil {
			t.Fatal(err)
		}
		if _, data, err := conn.ReadMessage(); err != nil || string(data) != part.output {
			t.Fatalf("did not redact split WebSocket message: %v", err)
		}
	}
}

func TestAPIContractWebsocketLogBinaryFrames(t *testing.T) {
	s, server := regressionServer(t)
	pg := Program{Name: "encoded-log", Command: "never-executed-placeholder", Environ: []string{"TOKEN=fixture-secret", "SYNTHETIC=令牌"}}
	if err := s.addOrUpdateProgram(pg); err != nil {
		t.Fatal(err)
	}
	p, _ := s.getProcess(pg.Name)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws/logs/"+pg.Name+"?format=binary", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	waitRegression(t, func() bool { return p.Output.ListenerCount() == 1 }, "binary log subscription not registered")
	for _, part := range []struct{ input, output string }{
		{"\xd6", "\xd6"},
		{"\xd0\xce\xc4 fixture-", "\xd0\xce\xc4 ********"},
		{"secret\n", "******\n"},
		{"log=\xc1", "log=*"},
		{"\xee\xc5\xc6\n", "***\n"},
	} {
		if _, err := p.Output.Write([]byte(part.input)); err != nil {
			t.Fatal(err)
		}
		if kind, data, err := conn.ReadMessage(); err != nil || kind != websocket.BinaryMessage || string(data) != part.output {
			t.Fatalf("wrong binary log frame: kind=%d data=%x err=%v", kind, data, err)
		}
	}
}

func TestAPIContractWebsocketChurnAndSlowConsumer(t *testing.T) {
	s, server := regressionServer(t)
	pg := Program{Name: "ws-isolated", Command: "never-executed-placeholder", StopTimeout: 1}
	if err := s.addOrUpdateProgram(pg); err != nil {
		t.Fatal(err)
	}
	p, _ := s.getProcess(pg.Name)
	for _, fixture := range []struct {
		path        string
		broadcaster *WriteBroadcaster
	}{{"/ws/events", s.eventB}, {"/ws/logs/" + pg.Name, p.Output.WriteBroadcaster}} {
		t.Run(fixture.path, func(t *testing.T) {
			baseline := runtime.NumGoroutine()
			url := "ws" + strings.TrimPrefix(server.URL, "http") + fixture.path
			for i := 0; i < 1000; i++ {
				conn, _, err := websocket.DefaultDialer.Dial(url, nil)
				if err != nil {
					t.Fatalf("dial %d: %v", i, err)
				}
				waitRegression(t, func() bool { return fixture.broadcaster.ListenerCount() == 1 }, fmt.Sprintf("subscription %d not registered", i))
				conn.Close()
				waitRegression(t, func() bool { return fixture.broadcaster.ListenerCount() == 0 }, fmt.Sprintf("subscription %d leaked", i))
			}
			slow, _, err := websocket.DefaultDialer.Dial(url, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer slow.Close()
			waitRegression(t, func() bool { return fixture.broadcaster.ListenerCount() == 1 }, "slow subscription not registered")
			done := make(chan struct{})
			go func() {
				defer close(done)
				chunk := bytes.Repeat([]byte("x"), 64*1024)
				for i := 0; i < 1000; i++ {
					fixture.broadcaster.Write(chunk)
				}
			}()
			waitRegression(t, func() bool { return fixture.broadcaster.Dropped() > 0 }, "slow client never saturated its bounded queue")
			regressionRequest(t, server, "GET", "/api/programs", nil)
			// Stop is safe for a registered but never-started program, and must not
			// depend on whether the WebSocket client reads its messages.
			var stop map[string]interface{}
			if err := json.Unmarshal(regressionRequest(t, server, "POST", "/api/programs/"+pg.Name+"/stop", nil), &stop); err != nil {
				t.Fatal(err)
			}
			if stop["status"] != float64(0) || stop["name"] != pg.Name {
				t.Fatalf("stop response changed: %#v", stop)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("slow WebSocket blocked broadcaster")
			}
			slow.Close()
			waitRegression(t, func() bool { return fixture.broadcaster.ListenerCount() == 0 }, "slow WebSocket subscription leaked")
			waitRegression(t, func() bool { return runtime.NumGoroutine() <= baseline+4 }, "WebSocket churn leaked goroutines")
		})
	}
	if _, err := os.Stat(filepath.Join(s.ConfigDir, "runtime.json")); err != nil {
		t.Fatalf("stop did not persist runtime intent: %v", err)
	}
}
