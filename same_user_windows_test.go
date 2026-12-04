//go:build windows

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"slices"
	"testing"
)

// TestWindowsCurrentAccountConfigAndActions 验证同账号配置可保存、可启停，同时不宣称支持切换 Windows 身份。
func TestWindowsCurrentAccountConfigAndActions(t *testing.T) {
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	pg := Program{Name: "same-windows-account", Command: "ping -n 30 127.0.0.1 >nul", Dir: t.TempDir(), User: account.Username}
	if err := validateAppConfig(pg); err != nil {
		t.Fatalf("current Windows account configuration rejected: %v", err)
	}
	s, _ := newAppAPIFixture(t)
	putAppAPIFixture(t, s, pg)
	p, ok := s.getProcess(pg.Name)
	if !ok {
		t.Fatal("fixture process missing")
	}
	r := httptest.NewRequest("GET", "/api/v1/apps", nil)
	r = r.WithContext(context.WithValue(r.Context(), controlContextKey{}, controlPrincipal{Admin: true}))
	status := (&appAPI{s: s}).status(r, p)
	if status.Capabilities.UserSwitching {
		t.Fatal("current-account support must not advertise user switching")
	}
	for _, action := range []string{"start", "stop", "restart"} {
		if !slices.Contains(status.Capabilities.Actions, action) {
			t.Fatalf("current-account application lacks %s action: %v", action, status.Capabilities.Actions)
		}
	}
}

func TestWindowsJobExecutionIdentity(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	otherSID := "S-1-5-18" // LocalSystem
	if current.Uid == otherSID {
		otherSID = "S-1-5-19" // LocalService
	}
	for _, tc := range []struct {
		name     string
		username string
		sid      string
		accepted bool
	}{
		{name: "inherit", accepted: true},
		{name: "current-account", username: current.Username, accepted: true},
		{name: "different-account", sid: otherSID},
		{name: "unknown-account", username: "gopm-no-such-account-7fca4d6e"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			username := tc.username
			if tc.sid != "" {
				account, err := user.LookupId(tc.sid)
				if err != nil {
					t.Skipf("cannot resolve Windows account %s: %v", tc.sid, err)
				}
				username = account.Username
			}
			s, r := newAppAPIFixture(t)
			preset := JobSpec{
				ID: "check-identity", Enabled: true, Executable: exe, Directory: t.TempDir(),
				Args: []string{"-test.run=^TestAppAPIFixtureProcess$", "--", "args", "identity-ok"},
			}
			putAppAPIFixture(t, s, Program{Name: "alpha", User: username, Jobs: []JobSpec{preset}})
			caller := appFixtureKey("owner", []string{"apps:read", "jobs:run"}, []string{"alpha"})
			const appPath = "/api/v1/apps/alpha"
			status := appFixtureDecode[appStatus](t, appFixtureRequest(t, r, caller, http.MethodGet, appPath, "", "", http.StatusOK))
			const body = `{"presetId":"check-identity","parameters":{}}`

			if !tc.accepted {
				if len(status.Capabilities.Jobs) != 0 {
					t.Fatalf("unexpected job presets: %+v", status.Capabilities.Jobs)
				}
				res := appFixtureRequest(t, r, caller, http.MethodPost, appPath+"/jobs", "", body, http.StatusConflict)
				if result := appFixtureDecode[map[string]string](t, res); result["error"] != "configured execution identity is unavailable" || res.Header().Get("Location") != "" {
					t.Fatalf("unexpected job rejection: %s", res.Body)
				}
				return
			}

			if jobs := status.Capabilities.Jobs; len(jobs) != 1 || jobs[0].ID != preset.ID {
				t.Fatalf("expected %q in available job presets: %+v", preset.ID, jobs)
			}
			res := appFixtureRequest(t, r, caller, http.MethodPost, appPath+"/jobs", "", body, http.StatusAccepted)
			job := appFixtureAwait(t, r, caller, res.Header().Get("Location"))
			if job.Status != "succeeded" || job.ExitCode == nil || *job.ExitCode != 0 {
				t.Fatalf("unexpected job result: %+v", job)
			}
		})
	}
}
