package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestProductControlPlane(t *testing.T) {
	const (
		auth    = "/api/v1/auth/"
		apps    = "/api/v1/apps"
		alpha   = apps + "/alpha"
		beta    = apps + "/beta"
		config  = alpha + "/config"
		gateway = "/api/v1/nodes/missing/apps"
		marker  = "control-product-applied-output"
		timeout = 15 * time.Second
	)
	root := t.TempDir()
	binary := filepath.Join(root, "gopm")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build product binary: %v\n%s", err, output)
	}
	configPath := filepath.Join(root, "config.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  addr: '127.0.0.1:0'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.OpenFile(filepath.Join(root, "guardian.log"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd := exec.Command(binary, "--conf", configPath, "start-server", "-f")
	cmd.Dir = root
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GOPM_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GOPM_HOME_DIR="+root)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		// The fallback addresses the child we started, independently of HTTP.
		if runtime.GOOS == "windows" {
			_ = cmd.Process.Kill() // Closing guardian Job handles stops its workers.
		} else {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("guardian did not exit after fixture cleanup")
			}
		}
	})

	await := func(label string, check func() bool) {
		t.Helper()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		for !check() {
			select {
			case <-done:
				t.Fatalf("guardian exited while waiting for %s: %v", label, exitErr)
			case <-timer.C:
				t.Fatalf("timed out waiting for %s", label)
			case <-ticker.C:
			}
		}
	}
	// Let the product bind port zero itself so no other listener can take a
	// port between fixture setup and startup. Each generation announces its bind.
	listenLine := regexp.MustCompile(`server listen on (127\.0\.0\.1:[1-9][0-9]*)\r?\n`)
	workerURL := func(generation int) string {
		t.Helper()
		var base string
		await("worker HTTP listener", func() bool {
			data, err := os.ReadFile(logFile.Name())
			if err != nil {
				return false
			}
			matches := listenLine.FindAllSubmatch(data, -1)
			if len(matches) < generation {
				return false
			}
			base = "http://" + string(matches[generation-1][1])
			return true
		})
		return base
	}
	base := workerURL(1)
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, path string, headers http.Header, payload any, want int) (*http.Response, []byte) {
		t.Helper()
		var body []byte
		if payload != nil {
			var err error
			body, err = json.Marshal(payload)
			if err != nil {
				t.Fatal("could not encode request")
			}
		}
		req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal("could not build request")
		}
		if headers != nil {
			req.Header = headers.Clone()
		}
		if req.Header.Get("Origin") == "" {
			req.Header.Set("Origin", base)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, res.StatusCode, want)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
		if err != nil {
			t.Fatalf("%s %s: could not read response", method, path)
		}
		return res, data
	}
	const get, post, patch, remove = http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete
	getJSON := func(path string, headers http.Header) []byte {
		t.Helper()
		_, data := request(get, path, headers, nil, http.StatusOK)
		return data
	}
	type authState struct {
		Protected, Authenticated, Local, DefaultCredentials bool
		CSRF                                                string
	}
	status := productControlDecode[authState](t, getJSON(auth+"status", nil))
	if !status.Protected || status.Authenticated || status.Local || !status.DefaultCredentials {
		t.Fatal("new loopback instance should require login and report the default account")
	}
	forwarded := http.Header{"X-Forwarded-For": {"192.0.2.10"}}
	if state := productControlDecode[authState](t, getJSON(auth+"status", forwarded)); state.DefaultCredentials {
		t.Fatal("forwarded requests should not receive the default credential hint")
	}
	html := http.Header{"Accept": {"text/html"}}
	defaultLogin := controlCredentials{Username: defaultControlUsername, Password: defaultControlPassword}
	savedAuth, err := openControlAuth(filepath.Join(root, "security.json"), "", "", false)
	if err != nil || !savedAuth.disk.DefaultCredentials || !savedAuth.verifyPasswordLocked(defaultLogin.Username, defaultLogin.Password) {
		t.Fatal("the default account should survive reloading the security store")
	}
	_, refused := request(post, auth+"login", forwarded, defaultLogin, http.StatusForbidden)
	if strings.TrimSpace(string(refused)) != "default password requires local login" {
		t.Fatal("the login page needs a distinct reason when the default account requires local access")
	}
	mismatchedOrigin := http.Header{"Origin": {"https://other.example.test"}}
	_, refused = request(post, auth+"login", mismatchedOrigin, defaultLogin, http.StatusForbidden)
	if strings.TrimSpace(string(refused)) != "invalid request origin" {
		t.Fatal("the login page needs a distinct reason when the request origin is rejected")
	}
	request(post, auth+"login", nil, controlCredentials{Username: defaultControlUsername, Password: "invalid-fixture-password"}, http.StatusUnauthorized)
	credentials := map[string]string{"username": "fixture-admin", "password": "product-control-fixture-password"}
	sessionHeader := func(res *http.Response) http.Header {
		t.Helper()
		for _, cookie := range res.Cookies() {
			if cookie.Name == "gopm_session" && cookie.Value != "" && cookie.HttpOnly {
				header := http.Header{"Cookie": {(&http.Cookie{Name: cookie.Name, Value: cookie.Value}).String()}}
				state := productControlDecode[authState](t, getJSON(auth+"status", header))
				if !state.Protected || !state.Authenticated || state.Local || state.CSRF == "" {
					t.Fatal("administrator session was not established")
				}
				header.Set("X-CSRF-Token", state.CSRF)
				return header
			}
		}
		t.Fatal("administrator session cookie missing")
		return nil
	}
	adminSession := func() http.Header {
		t.Helper()
		res, _ := request(post, auth+"login", nil, credentials, http.StatusNoContent)
		return sessionHeader(res)
	}
	initial, _ := request(post, auth+"login", nil, defaultLogin, http.StatusNoContent)
	initialSession := sessionHeader(initial)
	forwardedSession := initialSession.Clone()
	forwardedSession.Set("X-Forwarded-For", "192.0.2.10")
	request(get, apps, forwardedSession, nil, http.StatusUnauthorized)
	changed, _ := request(post, auth+"password", initialSession, controlCredentials{
		Username: credentials["username"], Password: defaultControlPassword, NewPassword: credentials["password"],
	}, http.StatusNoContent)
	admin := sessionHeader(changed)
	request(get, apps, initialSession, nil, http.StatusUnauthorized)
	request(post, auth+"login", nil, defaultLogin, http.StatusUnauthorized)
	if state := productControlDecode[authState](t, getJSON(auth+"status", nil)); state.DefaultCredentials {
		t.Fatal("the default credential hint should disappear after changing the password")
	}
	request(post, auth+"login", forwarded, credentials, http.StatusNoContent)
	if err := recoverControlAccount(configPath, "fixture-admin", credentials["password"], false); err == nil {
		t.Fatal("offline recovery acquired the lock of a running instance")
	}
	res, _ := request(get, "/manage", html, nil, http.StatusSeeOther)
	if res.Header.Get("Location") != "/login" {
		t.Fatal("anonymous control page did not redirect to sign-in")
	}
	_, loginPage := request(get, "/login", html, nil, http.StatusOK)
	if !bytes.Contains(loginPage, []byte(`id="language-picker"`)) || !bytes.Contains(loginPage, []byte(`src="/res/locale.js"`)) {
		t.Fatal("login page is missing the language picker or its script")
	}
	_, localeScript := request(get, "/res/locale.js", nil, nil, http.StatusOK)
	if !bytes.Contains(localeScript, []byte(`'System language': '跟随系统'`)) {
		t.Fatal("language script is missing the Chinese translation")
	}
	request(get, "/manage", admin, nil, http.StatusOK)
	request(get, "/res/index.html", nil, nil, http.StatusUnauthorized)
	request(get, apps, nil, nil, http.StatusUnauthorized)
	request(get, gateway, nil, nil, http.StatusUnauthorized)
	_, gatewayBody := request(get, gateway, admin, nil, http.StatusNotFound)
	if productControlDecode[struct{ Error string }](t, gatewayBody).Error != "node not found" {
		t.Fatal("administrator request did not reach the node gateway")
	}

	dial := func(path string, headers http.Header, want int) *websocket.Conn {
		t.Helper()
		if headers == nil {
			headers = make(http.Header)
		}
		headers = headers.Clone()
		headers.Set("Origin", base)
		dialer := websocket.Dialer{HandshakeTimeout: 4 * time.Second}
		conn, res, err := dialer.Dial("ws"+strings.TrimPrefix(base, "http")+path, headers)
		if res == nil {
			t.Fatalf("WebSocket %s returned no HTTP response", path)
		}
		res.Body.Close()
		if res.StatusCode != want || (err == nil) != (want == http.StatusSwitchingProtocols) {
			if conn != nil {
				conn.Close()
			}
			t.Fatalf("WebSocket %s: HTTP %d, want %d", path, res.StatusCode, want)
		}
		return conn
	}
	dial("/ws/events", nil, http.StatusUnauthorized)
	dial("/ws/events", admin, http.StatusSwitchingProtocols).Close()

	fixtureCommand := func(output string) string {
		if runtime.GOOS == "windows" {
			return "echo " + output + "& ping.exe -n 91 127.0.0.1 >nul"
		}
		return "echo " + output + "; exec sleep 90"
	}
	create := func(id, name, command string, autostart bool) []byte {
		t.Helper()
		_, data := request(post, apps, admin, map[string]any{
			"appId": id, "displayName": name, "command": command, "directory": root,
			"startAuto": autostart, "stopTimeout": 1,
		}, http.StatusCreated)
		return data
	}
	checkConfig := func(data []byte, saved, running uint64, state, name string) {
		t.Helper()
		view := productControlDecode[struct {
			SavedVersion, RunningVersion uint64
			ApplyStatus                  string
			Config                       struct{ DisplayName string }
		}](t, data)
		if view.SavedVersion != saved || view.RunningVersion != running || view.ApplyStatus != state || view.Config.DisplayName != name {
			t.Fatalf("unexpected configuration: saved=%d running=%d, want %d/%d and %s configuration", view.SavedVersion, view.RunningVersion, saved, running, state)
		}
	}
	checkConfig(create("alpha", "Original", fixtureCommand("original-output"), false), 1, 1, "applied", "Original")
	create("beta", "Manual stop", fixtureCommand("manual-output"), true)

	_, data := request(post, "/api/v1/keys", admin, keyChange{
		Name: "alpha operator", Scopes: []string{"apps:read", "apps:configure", "apps:operate", "logs:read"},
		Apps: []string{"alpha"}, ExpiresAt: time.Now().Add(time.Hour),
	}, http.StatusCreated)
	issued := productControlDecode[struct {
		Key   keyView
		Token string
	}](t, data)
	if issued.Key.ID == "" || issued.Key.State != "active" || issued.Token == "" {
		t.Fatal("create key did not return an active key and one-time token")
	}
	keyPath := "/api/v1/keys/" + issued.Key.ID
	bearer := http.Header{"Authorization": {"Bearer " + issued.Token}}
	request(get, alpha, bearer, nil, http.StatusOK)
	visible := productControlDecode[[]appStatus](t, getJSON(apps, bearer))
	if len(visible) != 1 || visible[0].ID != "alpha" {
		t.Fatal("scoped key did not list exactly its assigned application")
	}
	request(get, beta+"/config", bearer, nil, http.StatusForbidden)
	request(post, beta+"/actions/start", bearer, nil, http.StatusForbidden)
	request(get, gateway, bearer, nil, http.StatusForbidden)
	dial("/ws/logs/beta", bearer, http.StatusForbidden)

	_, data = request(patch, config, bearer, map[string]any{
		"version": 1, "displayName": "Applied", "command": fixtureCommand(marker),
	}, http.StatusOK)
	checkConfig(data, 2, 1, "pending", "Applied")
	if current := productControlDecode[appStatus](t, getJSON(alpha, bearer)); current.Name != "Original" || current.AppliedVersion != 1 || current.SavedVersion != 2 {
		t.Fatal("saving a draft changed the effective application")
	}
	request(patch, config, bearer, map[string]any{"version": 1, "displayName": "Stale"}, http.StatusConflict)
	_, data = request(post, config+"/apply", bearer, map[string]int{"version": 2}, http.StatusOK)
	checkConfig(data, 2, 2, "applied", "Applied")

	action := func(path, name string, headers http.Header) string {
		t.Helper()
		res, data := request(post, path+"/actions/"+name, headers, nil, http.StatusAccepted)
		accepted := productControlDecode[appExecution](t, data)
		location := res.Header.Get("Location")
		if !appRecordID(accepted.ID) || location != "/api/v1/operations/"+accepted.ID || accepted.AppID != strings.TrimPrefix(path, apps+"/") || accepted.Action != name {
			t.Fatalf("%s did not return a valid operation for %s", name, path)
		}
		await(name+" operation for "+path, func() bool {
			operation := productControlDecode[appExecution](t, getJSON(location, headers))
			if operation.FinishedAt == nil {
				return false
			}
			if operation.ID != accepted.ID || operation.Status != "succeeded" {
				t.Fatalf("%s operation for %s did not succeed", name, path)
			}
			return true
		})
		return location
	}
	started := action(alpha, "start", bearer)
	action(beta, "start", admin)
	action(beta, "stop", admin)
	checkOutput := func(headers http.Header, count int) {
		t.Helper()
		await("managed output", func() bool {
			log := productControlDecode[appLogPage](t, getJSON(alpha+"/logs", headers))
			return strings.Count(log.Data, marker) >= count
		})
	}
	checkOutput(bearer, 1)
	action(alpha, "restart", bearer)
	checkOutput(bearer, 2)
	stream := dial("/ws/logs/alpha", bearer, http.StatusSwitchingProtocols)
	defer stream.Close()
	_, data = request(remove, keyPath, admin, nil, http.StatusOK)
	if productControlDecode[keyView](t, data).State != "revoked" {
		t.Fatal("deleted key did not report revocation")
	}
	if err := stream.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal("could not set WebSocket read deadline")
	}
	for {
		if _, _, err := stream.ReadMessage(); err != nil {
			var networkErr net.Error
			if errors.As(err, &networkErr) && networkErr.Timeout() {
				t.Fatal("revocation did not close the live log WebSocket")
			}
			break
		}
	}
	request(get, alpha, bearer, nil, http.StatusUnauthorized)

	type diagnostics struct {
		WorkerPID  int
		Generation uint64
	}
	before := productControlDecode[diagnostics](t, getJSON("/api/diagnostics", admin))
	if before.WorkerPID <= 0 || before.WorkerPID == cmd.Process.Pid || before.Generation == 0 {
		t.Fatal("server did not report a guardian-managed worker")
	}
	request(post, "/api/restart", nil, nil, http.StatusUnauthorized)
	request(post, "/api/restart", http.Header{"Cookie": admin.Values("Cookie")}, nil, http.StatusForbidden)
	_, data = request(post, "/api/v1/keys", admin, keyChange{Name: "instance operator", Scopes: []string{"instance:operate"}, ExpiresAt: time.Now().Add(time.Hour)}, http.StatusCreated)
	operator := productControlDecode[struct {
		Key   keyView
		Token string
	}](t, data)
	if operator.Key.State != "active" || operator.Token == "" {
		t.Fatal("expected an active instance operator key with a token")
	}
	operatorHeader := http.Header{"Authorization": {"Bearer " + operator.Token}}
	request(get, apps, operatorHeader, nil, http.StatusForbidden)
	request(get, "/api/v1/openapi", operatorHeader, nil, http.StatusOK)
	priorRestart := productControlDecode[RestartOperation](t, getJSON("/api/restart", operatorHeader))
	settingsVersion := func(headers http.Header) uint64 {
		return productControlDecode[struct{ Version uint64 }](t, getJSON("/api/v1/settings", headers)).Version
	}
	request(patch, "/api/v1/settings", admin, map[string]any{"version": settingsVersion(admin), "clientURL": base}, http.StatusOK)
	runCLI := func(args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		cli := exec.CommandContext(ctx, binary, append([]string{"--conf", configPath}, args...)...)
		cli.Env = append(append([]string{}, cmd.Env...), "GOPM_API_KEY="+operator.Token)
		if err := cli.Run(); err != nil {
			t.Fatalf("protected CLI command failed: %v", err)
		}
	}
	runCLI("shutdown", "-r")
	base = workerURL(2)
	request(get, alpha, nil, nil, http.StatusUnauthorized)
	request(get, alpha, bearer, nil, http.StatusUnauthorized)
	admin = adminSession()
	after := productControlDecode[diagnostics](t, getJSON("/api/diagnostics", admin))
	completed := productControlDecode[RestartOperation](t, getJSON("/api/restart", operatorHeader))
	if after.WorkerPID <= 0 || after.WorkerPID == before.WorkerPID || after.Generation != before.Generation+1 || completed.ID == "" || completed.ID == priorRestart.ID || completed.Phase != "ready" {
		t.Fatal("restart did not complete in the replacement worker generation")
	}
	keys := make(map[string]string)
	for _, key := range productControlDecode[[]keyView](t, getJSON("/api/v1/keys", admin)) {
		keys[key.ID] = key.State
	}
	if len(keys) != 2 || keys[issued.Key.ID] != "revoked" || keys[operator.Key.ID] != "active" {
		t.Fatal("key states did not persist across restart")
	}
	checkConfig(getJSON(config, admin), 2, 2, "applied", "Applied")
	checkOutput(admin, 3)
	for path, state := range map[string]string{alpha: "running", beta: "stopped"} {
		current := productControlDecode[appStatus](t, getJSON(path, admin))
		if current.Status != state || current.DesiredState != state {
			t.Fatalf("%s did not restore its %s desired state", path, state)
		}
	}
	if operation := productControlDecode[appExecution](t, getJSON(started, admin)); operation.Status != "succeeded" {
		t.Fatal("completed application operation did not persist across restart")
	}
	candidate, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := candidate.Addr().String()
	candidate.Close()
	request(patch, "/api/v1/settings", admin, map[string]any{"version": settingsVersion(admin), "address": address, "clientURL": "http://" + address}, http.StatusOK)
	_, data = request(post, "/api/v1/settings/listener/apply", admin, map[string]any{"version": settingsVersion(admin)}, http.StatusAccepted)
	handoff := productControlDecode[RestartOperation](t, data)
	base = workerURL(3)
	if base != "http://"+address {
		t.Fatal("guardian did not promote the staged address")
	}
	admin = adminSession()
	confirmed := productControlDecode[RestartOperation](t, getJSON("/api/restart", operatorHeader))
	if confirmed.Phase != "ready" || confirmed.ID != handoff.ID {
		t.Fatal("listener was not promoted by its own restart transaction")
	}
	settings := productControlDecode[struct {
		Address         string
		PendingListener *StagedListener
	}](t, getJSON("/api/v1/settings", admin))
	if settings.Address != address || settings.PendingListener != nil {
		t.Fatal("listener promotion was not committed")
	}
	request(post, "/api/shutdown", nil, nil, http.StatusUnauthorized)
	runCLI("shutdown")
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("guardian did not exit after authenticated shutdown")
	}
	data, err = os.ReadFile(configPath + ".guardian.json")
	if err != nil {
		t.Fatal(err)
	}
	ledger := productControlDecode[struct {
		Dirty      bool
		Generation uint64
		Owners     []json.RawMessage
	}](t, data)
	if exitErr != nil || ledger.Dirty || len(ledger.Owners) != 0 || ledger.Generation != after.Generation+1 {
		t.Fatalf("guardian shutdown: exit=%v, dirty=%t, owners=%d, generation=%d (want %d)",
			exitErr, ledger.Dirty, len(ledger.Owners), ledger.Generation, after.Generation+1)
	}
}

func productControlDecode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		// Responses may contain a one-time key or session CSRF token.
		t.Fatalf("could not decode %T response", value)
	}
	return value
}
