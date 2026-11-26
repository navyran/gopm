package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPartialReloadRefusesStaleRecovery(t *testing.T) {
	s, _ := regressionServer(t)
	first := Program{Name: "first", Command: "old-first"}
	second := Program{Name: "second", Command: "old-second"}
	for _, pg := range []Program{first, second} {
		if err := s.addOrUpdateProgram(pg); err != nil {
			t.Fatal(err)
		}
	}
	first.Command = "new-first"
	second.Command = "new-second"
	if err := s.savePrograms([]Program{first, second}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.hookDesired = map[string]bool{second.Name: false}
	s.mu.Unlock()
	if err := s.reloadDB(); err == nil {
		t.Fatal("conflicting reload accepted")
	}
	s.mu.RLock()
	updated := s.pgMap[first.Name].Command == first.Command
	s.mu.RUnlock()
	if !updated {
		t.Fatal("fixture did not reach partial reload")
	}
	t.Setenv("GOPM_RECOVERY", "1")
	if restored, err := s.restoreIntent(); err == nil || restored {
		t.Fatalf("partial reload accepted stale recovery: %v %v", restored, err)
	}
	for _, p := range s.procs() {
		if p.Desired() || p.PID() != 0 {
			t.Fatal("partial reload launched stale intent")
		}
	}
}

func TestReloadRefreshesRecoveryHash(t *testing.T) {
	s, server := regressionServer(t)
	pg := Program{Name: "reload-identity", Command: "old-never-launched"}
	if err := s.addOrUpdateProgram(pg); err != nil {
		t.Fatal(err)
	}
	pg.Command = "new-never-launched"
	if err := s.savePrograms([]Program{pg}); err != nil {
		t.Fatal(err)
	}
	data := regressionRequest(t, server, "POST", "/api/reload", nil)
	var reply JSONResponse
	if err := json.Unmarshal(data, &reply); err != nil || reply.Status != 0 {
		t.Fatalf("reload failed: %s %v", data, err)
	}
	data, err := os.ReadFile(filepath.Join(s.ConfigDir, "runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	var snap runtimeSnapshot
	if err = json.Unmarshal(data, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.ConfigHash != s.configurationHash() {
		t.Fatal("successful reload left stale snapshot identity")
	}
	t.Setenv("GOPM_RECOVERY", "1")
	if restored, err := s.restoreIntent(); err != nil || !restored {
		t.Fatalf("reload recovery refused: %v %v", restored, err)
	}
}

func TestConfigurationHashPersistence(t *testing.T) {
	s, _ := regressionServer(t)
	pg := Program{Name: "roundtrip", Command: "never-launched"}
	if err := s.addOrUpdateProgram(pg); err != nil {
		t.Fatal(err)
	}
	before := s.configurationHash()
	if err := s.loadDB(); err != nil {
		t.Fatal(err)
	}
	if after := s.configurationHash(); after != before {
		t.Fatalf("configuration hash changed on YAML roundtrip: %s != %s", before, after)
	}
	s.mu.Lock()
	changed := s.pgMap[pg.Name]
	changed.WebHook.Command = "changed-hook"
	s.pgMap[pg.Name] = changed
	s.mu.Unlock()
	if s.configurationHash() == before {
		t.Fatal("webhook change excluded from configuration identity")
	}
}

func TestControlDeadlineIsBounded(t *testing.T) {
	s, _ := regressionServer(t)
	s.opMu.Lock()
	finish := s.boundedControl(time.Now().Add(100 * time.Millisecond))
	defer finish()
	defer s.opMu.Unlock()
	if err := s.controlProbe(context.Background()); err != nil {
		t.Fatalf("active bounded stop treated as deadlock: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	for i := 0; i < 3; i++ {
		if err := s.controlProbe(context.Background()); err == nil {
			t.Fatal("stalled control operation remained healthy after its deadline")
		}
	}
}
func TestRecoveryRefusesStaleProgramIdentity(t *testing.T) {
	s, _ := regressionServer(t)
	if err := s.addOrUpdateProgram(Program{Name: "same-name", Command: "old-placeholder"}); err != nil {
		t.Fatal(err)
	}
	if err := s.saveIntentOverrides(map[string]bool{"same-name": true}); err != nil {
		t.Fatal(err)
	}
	// 模拟 programs.yml 已提交但 runtime.json 尚未提交时崩溃，并以同名新命令恢复。
	replacement := Program{Name: "same-name", Command: "must-never-be-started"}
	s.mu.Lock()
	old := s.procMap[replacement.Name]
	s.pgMap[replacement.Name] = replacement
	s.procMap[replacement.Name] = s.newProcess(replacement)
	s.mu.Unlock()
	old.Close()
	t.Setenv("GOPM_RECOVERY", "1")
	restored, err := s.restoreIntent()
	if err == nil || restored {
		t.Fatalf("stale intent accepted: restored=%v err=%v", restored, err)
	}
	p, _ := s.getProcess(replacement.Name)
	if p.Desired() || p.PID() != 0 {
		t.Fatal("replacement command launched from stale intent")
	}
}
func TestRestartCleanupFailureRetainsDesiredSnapshot(t *testing.T) {
	s, _ := regressionServer(t)
	pg := Program{Name: "intended", Command: "never-launched"}
	if err := s.addOrUpdateProgram(pg); err != nil {
		t.Fatal(err)
	}
	if err := s.saveIntentOverrides(map[string]bool{pg.Name: true}); err != nil {
		t.Fatal(err)
	}
	s.failCleanup(context.DeadlineExceeded)
	data, err := os.ReadFile(filepath.Join(s.ConfigDir, "runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state runtimeSnapshot
	if err = json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if !state.Desired[pg.Name] || state.Operation.Phase != "restart_failed" {
		t.Fatalf("lost failed transaction evidence: %s", data)
	}
	t.Setenv("GOPM_RECOVERY", "1")
	if restored, err := s.restoreIntent(); restored || err == nil {
		t.Fatal("cleanup failure permitted next generation")
	}
}
