package main

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

func TestAppAPIJobArgvOwnershipAndDurability(t *testing.T) {
	s, r := newAppAPIFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	preset := JobSpec{ID: "check-args", Enabled: true, Executable: exe, Directory: dir,
		Args:       []string{"-test.run=^TestAppAPIFixtureProcess$", "--", "args"},
		Parameters: []JobParameterSpec{{Name: "text", Type: "string"}, {Name: "number", Type: "integer"}, {Name: "flag", Type: "boolean"}}}
	putAppAPIFixture(t, s, Program{Name: "alpha", Jobs: []JobSpec{preset}})
	owner := appFixtureKey("owner", []string{"jobs:run", "apps:read"}, []string{"alpha"})
	other := appFixtureKey("other", []string{"jobs:run"}, []string{"alpha"})
	admin := controlPrincipal{ID: "admin", Admin: true, Kind: "session"}
	path := "/api/v1/apps/alpha/jobs"
	result := appFixtureDecode[appStatus](t, appFixtureRequest(t, r, owner, http.MethodGet, "/api/v1/apps/alpha", "", "", http.StatusOK))
	if len(result.Capabilities.Jobs) != 1 || result.Capabilities.Jobs[0].ID != preset.ID || len(result.Capabilities.Jobs[0].Parameters) != 3 {
		t.Fatalf("unexpected capabilities: %+v", result.Capabilities)
	}
	for _, payload := range []string{
		`{"presetId":"check-args","parameters":{"text":"a","number":"1","flag":true}}`,
		`{"presetId":"check-args","parameters":{"text":"a","number":1,"flag":"true"}}`,
		`{"presetId":"check-args","parameters":{"text":"-x","number":1,"flag":true}}`,
		`{"presetId":"check-args","parameters":{"text":"a","number":1,"flag":true},"command":"arbitrary"}`,
		`{"presetId":"check-args","parameters":{"text":"a","number":1,"option":true}}`,
	} {
		appFixtureRequest(t, r, owner, http.MethodPost, path, "", payload, http.StatusBadRequest)
	}
	literal := `literal ; $GOPM_HOME_DIR & "quotes"`
	payload, err := json.Marshal(map[string]any{"presetId": preset.ID, "parameters": map[string]any{"text": literal, "number": -7, "flag": true}})
	if err != nil {
		t.Fatal(err)
	}
	submission := appFixtureRequest(t, r, owner, http.MethodPost, path, "dedupe", string(payload), http.StatusAccepted)
	location := submission.Header().Get("Location")
	if replay := appFixtureRequest(t, r, owner, http.MethodPost, path, "dedupe", string(payload), http.StatusAccepted); replay.Header().Get("Location") != location {
		t.Fatalf("retry returned another job: %s", replay.Body)
	}
	appFixtureRequest(t, r, owner, http.MethodPost, path, "dedupe", `{"presetId":"check-args","parameters":{"text":"another","number":-7,"flag":true}}`, http.StatusConflict)
	job := appFixtureAwait(t, r, owner, location)
	if job.Status != "succeeded" || job.ExitCode == nil || *job.ExitCode != 0 || job.OutputURL != location+"/output" || job.DurationMS == nil {
		t.Fatalf("unexpected job result: %+v", job)
	}
	verifyOutput := func(router *mux.Router, identity controlPrincipal) {
		res := appFixtureRequest(t, router, identity, http.MethodGet, job.OutputURL, "", "", http.StatusOK)
		actual := appFixtureDecode[[]string](t, res)
		if !slices.Equal(actual, []string{literal, "-7", "true"}) {
			t.Fatalf("received arguments %q", actual)
		}
	}
	verifyOutput(r, owner)
	appFixtureRequest(t, r, other, http.MethodGet, location, "", "", http.StatusForbidden)
	appFixtureRequest(t, r, other, http.MethodPost, location+"/cancel", "", "", http.StatusForbidden)
	appFixtureRequest(t, r, other, http.MethodGet, job.OutputURL, "", "", http.StatusForbidden)
	appFixtureRequest(t, r, admin, http.MethodGet, location, "", "", http.StatusOK)
	verifyOutput(r, admin)

	recovered := mux.NewRouter()
	if err := registerAppAPI(recovered, s); err != nil {
		t.Fatal(err)
	}
	verifyOutput(recovered, owner)
	if replay := appFixtureRequest(t, recovered, owner, http.MethodPost, path, "dedupe", string(payload), http.StatusAccepted); replay.Header().Get("Location") != location {
		t.Fatalf("retry after recovery returned another job: %s", replay.Body)
	}
}

func TestAppAPIJobCancelTimeoutAndOutputLimit(t *testing.T) {
	s, r := newAppAPIFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	preset := func(id, mode string, timeout int) JobSpec {
		return JobSpec{ID: id, Enabled: true, Executable: exe, Directory: t.TempDir(), TimeoutSeconds: timeout,
			Args: []string{"-test.run=^TestAppAPIFixtureProcess$", "--", mode}}
	}
	putAppAPIFixture(t, s, Program{Name: "alpha", Jobs: []JobSpec{preset("cancel", "idle", 30), preset("timeout", "idle", 1), preset("large", "large", 30)}})
	identity := appFixtureKey("owner", []string{"jobs:run"}, []string{"alpha"})
	submit := func(id string) string {
		res := appFixtureRequest(t, r, identity, http.MethodPost, "/api/v1/apps/alpha/jobs", "", `{"presetId":"`+id+`"}`, http.StatusAccepted)
		return res.Header().Get("Location")
	}
	cancel := submit("cancel")
	timeout := submit("timeout")
	large := submit("large")
	appFixtureRequest(t, r, identity, http.MethodPost, cancel+"/cancel", "", "", http.StatusAccepted)
	canceled := appFixtureAwait(t, r, identity, cancel)
	if canceled.Status != "canceled" || !canceled.CancelRequested {
		t.Fatalf("cancel reported %+v", canceled)
	}
	appFixtureRequest(t, r, identity, http.MethodPost, cancel+"/cancel", "", "{}", http.StatusOK)
	exceeded := appFixtureAwait(t, r, identity, timeout)
	if exceeded.Status != "timed_out" || exceeded.Error == "" {
		t.Fatalf("timeout reported %+v", exceeded)
	}
	limited := appFixtureAwait(t, r, identity, large)
	if limited.Status != "failed" || limited.ExitCode == nil || *limited.ExitCode != 7 || !limited.OutputTruncated {
		t.Fatalf("large output reported %+v", limited)
	}
	output := appFixtureRequest(t, r, identity, http.MethodGet, limited.OutputURL, "", "", http.StatusOK)
	if output.Body.String() != strings.Repeat("X", maxAppJobOutput) {
		t.Fatalf("unexpected bounded output size %d", output.Body.Len())
	}
}
