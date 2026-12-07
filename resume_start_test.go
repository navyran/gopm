//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestProductResumeAfterFullShutdown 验证不同 guardian 冷启动仍保留手动启停意图，且不改程序配置。
func TestProductResumeAfterFullShutdown(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "gopm")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	config := filepath.Join(root, "config.yml")
	if err := os.WriteFile(config, []byte("server:\n  addr: '127.0.0.1:0'\n"+guardianFixtureAuth), 0600); err != nil {
		t.Fatal(err)
	}
	programs := []byte("- name: alpha\n  command: sleep 121\n  start_auto: false\n  start_retries: 0\n  stop_timeout: 1\n- name: beta\n  command: sleep 122\n  start_auto: true\n  start_retries: 0\n  stop_timeout: 1\n")
	programPath := filepath.Join(root, "programs.yml")
	if err := os.WriteFile(programPath, programs, 0600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	listenLine := regexp.MustCompile(`server listen on (127\.0\.0\.1:[1-9][0-9]*)`)
	start := func(resume bool) (*exec.Cmd, <-chan error, string) {
		t.Helper()
		args := []string{"--conf", config, "start-server", "-f"}
		if resume {
			args = append(args, "--resume")
		}
		cmd := exec.Command(binary, args...)
		for _, value := range os.Environ() {
			if !strings.HasPrefix(value, "GOPM_") {
				cmd.Env = append(cmd.Env, value)
			}
		}
		cmd.Env = append(cmd.Env, "GOPM_HOME_DIR="+root)
		logPath := filepath.Join(root, "initial.log")
		if resume {
			logPath = filepath.Join(root, "resume.log")
		}
		log, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait(); log.Close() }()
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
				select {
				case <-done:
				case <-time.After(20 * time.Second):
					_ = cmd.Process.Kill()
				}
			}
		})
		until := time.Now().Add(15 * time.Second)
		for time.Now().Before(until) {
			body, _ := os.ReadFile(logPath)
			if match := listenLine.FindSubmatch(body); len(match) == 2 {
				return cmd, done, "http://" + string(match[1])
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("worker did not announce a listener")
		return nil, nil, ""
	}
	call := func(base, method, path string) []byte {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, nil)
		authenticateGuardianFixture(req)
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode != 200 {
			t.Fatalf("%s: HTTP %d: %s", path, response.StatusCode, body)
		}
		return body
	}
	stop := func(base string, done <-chan error) {
		t.Helper()
		call(base, "POST", "/api/shutdown")
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("guardian did not shut down")
		}
	}
	first, firstDone, base := start(false)
	call(base, "POST", "/api/programs/beta/stop")
	call(base, "POST", "/api/programs/alpha/start")
	stop(base, firstDone)
	second, secondDone, resumed := start(true)
	if first.Process.Pid == second.Process.Pid {
		t.Fatal("test must cover a new guardian process")
	}
	var status []struct {
		Program struct {
			Name string `json:"name"`
		} `json:"program"`
		Status string `json:"status"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := json.Unmarshal(call(resumed, "GET", "/api/programs"), &status); err != nil {
			t.Fatal(err)
		}
		states := map[string]string{}
		for _, item := range status {
			states[item.Program.Name] = item.Status
		}
		if states["alpha"] == "running" && states["beta"] == "stopped" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resume ignored saved intent: %v", states)
		}
		time.Sleep(25 * time.Millisecond)
	}
	actual, err := os.ReadFile(programPath)
	if err != nil || !bytes.Equal(actual, programs) {
		t.Fatal("resume must not rewrite program configuration")
	}
	stop(resumed, secondDone)
}
