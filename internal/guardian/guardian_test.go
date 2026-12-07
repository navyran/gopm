package guardian

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var registerOwnedFixture = func(owner Ownership) error {
	return Request("/register", owner, "")
}

func TestMain(m *testing.M) {
	if os.Getenv("GOPM_TEST_OWNED") == "1" {
		for {
			time.Sleep(time.Hour)
		}
	}
	if Enabled() {
		mode := os.Getenv("GOPM_TEST_MODE")
		if dir := os.Getenv("GOPM_TEST_GENERATION_DIR"); dir != "" {
			marker := filepath.Join(dir, fmt.Sprintf("worker-%d", Generation()))
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(79)
			}
		}
		want := "0"
		if Generation() > 1 {
			want = "1"
		}
		if os.Getenv("GOPM_RECOVERY") != want {
			os.Exit(77)
		}
		if e := Request("/start", Ownership{}, ""); e != nil {
			os.Exit(78)
		}
		if Generation() == 1 && mode == "unready" {
			select {} // Never reached the management listener.
		}
		if mode == "unprobed" {
			if Generation() != 1 || Request("/serving", Ownership{}, "") != nil {
				os.Exit(80)
			}
			time.Sleep(1500 * time.Millisecond) // Longer than the startup grace and failure threshold.
			if Request("/shutdown", Ownership{}, "") != nil {
				os.Exit(81)
			}
			select {}
		}
		stop, e := StartWorker(func(context.Context) error {
			if mode == "health" && Generation() == 1 {
				return errors.New("stalled control path")
			}
			return nil
		})
		if e != nil {
			os.Exit(71)
		}
		defer stop()
		if Generation() == 1 && (mode == "owned" || mode == "cleanup-failure") {
			exe, _ := os.Executable()
			c := exec.Command(exe)
			c.Env = append(os.Environ(), "GOPM_TEST_OWNED=1")
			owner, err := startWorker(c)
			if err != nil {
				os.Exit(74)
			}
			if err = registerOwnedFixture(owner); err != nil {
				killOwner(owner)
				c.Wait()
				os.Exit(75)
			}
			if err = resumeWorker(c, owner); err != nil {
				killOwner(owner)
				c.Wait()
				os.Exit(76)
			}
		}
		time.Sleep(100 * time.Millisecond)
		if Generation() == 1 && mode == "crash" {
			os.Exit(76)
		}
		if Generation() == 1 && mode != "health" {
			if e = Request("/prepare-restart", Ownership{}, ""); e == nil {
				e = Request("/restart", Ownership{}, "test-operation")
			}
		} else if Generation() > 1 {
			if mode != "health" && mode != "unready" && OperationID() != "test-operation" {
				os.Exit(72)
			}
			e = Request("/shutdown", Ownership{}, "")
		}
		if e != nil {
			os.Exit(73)
		}
		select {}
	}
	os.Exit(m.Run())
}
func testPolicy() Policy {
	return Policy{Interval: 30 * time.Millisecond, Timeout: 500 * time.Millisecond, StartupGrace: time.Second, CleanupTimeout: 2 * time.Second, Backoff: time.Millisecond, Window: time.Minute, Failures: 2, MaxRestarts: 3}
}
func TestWorkerReplacement(t *testing.T) {
	for _, mode := range []string{"restart", "health", "owned", "unready", "unprobed"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("GOPM_TEST_MODE", mode)
			conf := filepath.Join(t.TempDir(), "config.yml")
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			policy := testPolicy()
			if mode == "restart" {
				policy.MaxRestarts = 0 // Manual restart remains available without automatic retry capacity.
			}
			if e := Run(ctx, conf, policy); e != nil {
				t.Fatal(e)
			}
			b, e := os.ReadFile(conf + ".guardian.json")
			if e != nil {
				t.Fatal(e)
			}
			var s State
			if e = json.Unmarshal(b, &s); e != nil {
				t.Fatal(e)
			}
			wantGeneration := uint64(2)
			if mode == "unprobed" {
				wantGeneration = 1
			}
			if s.Generation != wantGeneration || s.Dirty || len(s.Owners) != 0 {
				t.Fatalf("incorrect final ledger: %+v", s)
			}
		})
	}
}
func TestInstanceLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	unlock, e := instanceLock(path)
	if e != nil {
		t.Fatal(e)
	}
	defer unlock()
	if u, e := instanceLock(path); e == nil {
		u()
		t.Fatal("second instance acquired lock")
	}
}
func TestAuthenticationAndFreeze(t *testing.T) {
	s := &server{frozen: true, owners: map[int]Ownership{}}
	h := authorized("secret", http.HandlerFunc(s.handle))
	r := httptest.NewRequest("POST", "/start", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	r = httptest.NewRequest("POST", "/start", nil)
	r.Header.Set("Authorization", "Bearer secret")
	r.Body = http.NoBody
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
	r = httptest.NewRequest("POST", "/start", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 409 {
		t.Fatal(w.Code)
	}
}
func TestPersistentBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf")
	p := testPolicy()
	p.MaxRestarts = 1
	b, _ := json.Marshal(State{Restarts: []time.Time{time.Now()}})
	if e := os.WriteFile(path+".guardian.json", b, 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("GOPM_TEST_MODE", "crash")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if e := Run(ctx, path, p); e == nil || e.Error() != "guardian: restart budget exhausted" {
		t.Fatalf("guardian run returned %v, want exhausted replacement budget", e)
	}
	b, err := os.ReadFile(path + ".guardian.json")
	if err != nil {
		t.Fatal(err)
	}
	var state State
	if err := json.Unmarshal(b, &state); err != nil || state.Generation != 1 || state.Dirty {
		t.Fatalf("expected one worker to run and clean up: %+v (%v)", state, err)
	}
}
