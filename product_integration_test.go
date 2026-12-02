//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Guardian fixtures also exercise explicit legacy Basic authentication.
const guardianFixtureAuth = "  httpauth:\n    enabled: true\n    compatibility: true\n    username: guardian-fixture\n    password: test-guardian-only\n"

func authenticateGuardianFixture(r *http.Request) {
	r.SetBasicAuth("guardian-fixture", "test-guardian-only")
}

// TestProductGuardianLifecycle 运行真正的二进制、HTTP、guardian 和进程组。
func TestProductGuardianLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture; Windows Job tests run in managedcmd and guardian packages")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "gopm")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	config := filepath.Join(dir, "conf", "config.yml")
	if err := atomicSave(config, []byte("server:\n  addr: "+addr+"\n"+guardianFixtureAuth+"client:\n  server_url: http://"+addr+"\n")); err != nil {
		t.Fatal(err)
	}
	logfile, err := os.Create(filepath.Join(dir, "product.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logfile.Close()
	cmd := exec.Command(binary, "--conf", config, "start-server", "-f")
	cmd.Env = append(os.Environ(), "GOPM_HOME_DIR="+dir)
	cmd.Stdout = logfile
	cmd.Stderr = logfile
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	client := &http.Client{Timeout: 3 * time.Second}
	base := "http://" + addr
	request := func(method, path string, body []byte) ([]byte, int, error) {
		req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		authenticateGuardianFixture(req)
		response, err := client.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		return data, response.StatusCode, err
	}
	t.Cleanup(func() {
		request("POST", "/api/shutdown", nil)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				cmd.Process.Kill()
				<-done
			}
		}
		if t.Failed() {
			if log, err := os.ReadFile(logfile.Name()); err == nil {
				t.Logf("product log:\n%s", log)
			}
		}
	})
	waitFor := func(label string, timeout time.Duration, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		diagnostic, code, _ := request("GET", "/api/restart", nil)
		t.Logf("restart progress HTTP %d: %s", code, diagnostic)
		for _, path := range []string{filepath.Join(dir, "conf", "runtime.json"), config + ".guardian.json"} {
			if state, err := os.ReadFile(path); err == nil {
				t.Logf("%s: %s", filepath.Base(path), state)
			}
		}
		t.Fatalf("timed out waiting for %s", label)
	}
	var diag struct {
		WorkerPID  int    `json:"workerPID"`
		Generation uint64 `json:"generation"`
	}
	readDiag := func() bool {
		data, status, err := request("GET", "/api/diagnostics", nil)
		return err == nil && status == 200 && json.Unmarshal(data, &diag) == nil && diag.WorkerPID > 0
	}
	waitFor("worker ready", 10*time.Second, readDiag)
	firstWorker := diag.WorkerPID
	firstGeneration := diag.Generation
	for _, name := range []string{"kept", "manual"} {
		pg := Program{Name: name, Command: "trap '' TERM; echo $$ >> " + strconv.Quote(filepath.Join(dir, name+".pids")) + "; exec sleep 300", Dir: dir, StartAuto: true, StopTimeout: 1}
		body, _ := json.Marshal(pg)
		data, status, err := request("PUT", "/api/programs/"+name, body)
		if err != nil || status != 200 || !bytes.Contains(data, []byte(`"status":0`)) {
			t.Fatalf("PUT %s: %s %d %v", name, data, status, err)
		}
		data, status, err = request("POST", "/api/programs/"+name+"/start", nil)
		if err != nil || status != 200 || !bytes.Contains(data, []byte(`"status":0`)) {
			t.Fatalf("start: %s %d %v", data, status, err)
		}
	}
	readPID := func(name string) int {
		data, _ := os.ReadFile(filepath.Join(dir, name+".pids"))
		fields := strings.Fields(string(data))
		if len(fields) == 0 {
			return 0
		}
		pid, _ := strconv.Atoi(fields[len(fields)-1])
		return pid
	}
	waitFor("both managed processes", 5*time.Second, func() bool { return readPID("kept") > 0 && readPID("manual") > 0 })
	oldPID := readPID("kept")
	data, status, err := request("POST", "/api/programs/manual/stop", nil)
	if err != nil || status != 200 || !bytes.Contains(data, []byte(`"status":0`)) {
		t.Fatalf("manual stop: %s %d %v", data, status, err)
	}
	// 并发请求都必须得到同一个 operationId；阻塞于 TERM 的进程让事务保持可观察。
	var wg sync.WaitGroup
	ids := make(chan string, 8)
	failures := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, status, err := request("POST", "/api/restart", nil)
			var operation RestartOperation
			if err != nil || status != 202 || json.Unmarshal(data, &operation) != nil || operation.ID == "" {
				failures <- fmt.Sprintf("%s %d %v", data, status, err)
				return
			}
			ids <- operation.ID
		}()
	}
	wg.Wait()
	close(ids)
	close(failures)
	for failure := range failures {
		t.Errorf("restart: %s", failure)
	}
	operationID := ""
	for id := range ids {
		if operationID == "" {
			operationID = id
		}
		if id != operationID {
			t.Errorf("different restart operations: %s and %s", operationID, id)
		}
	}
	waitFor("replacement worker", 15*time.Second, func() bool { return readDiag() && diag.WorkerPID != firstWorker && diag.Generation > firstGeneration })
	waitFor("restored running intention", 5*time.Second, func() bool { pid := readPID("kept"); return pid > 0 && pid != oldPID && syscall.Kill(pid, 0) == nil })
	if err := syscall.Kill(oldPID, 0); err != syscall.ESRCH {
		t.Errorf("old owned process remains: pid=%d err=%v", oldPID, err)
	}
	data, _, _ = request("GET", "/api/programs/manual", nil)
	if !bytes.Contains(data, []byte(`"status":"stopped"`)) {
		t.Fatalf("manual stop not preserved: %s", data)
	}
	data, _, _ = request("GET", "/api/restart", nil)
	var operation RestartOperation
	json.Unmarshal(data, &operation)
	if operation.ID != operationID || operation.Phase != "ready" {
		t.Errorf("operation did not complete: %s", data)
	}
	// 杀死真实 worker，guardian 必须清理旧容器后再恢复。
	secondWorker := diag.WorkerPID
	secondPID := readPID("kept")
	if err := syscall.Kill(secondWorker, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor("crash recovery worker", 15*time.Second, func() bool { return readDiag() && diag.WorkerPID != secondWorker })
	waitFor("crash recovery program", 5*time.Second, func() bool { pid := readPID("kept"); return pid > 0 && pid != secondPID && syscall.Kill(pid, 0) == nil })
	if err := syscall.Kill(secondPID, 0); err != syscall.ESRCH {
		t.Errorf("old program survived worker crash: %d %v", secondPID, err)
	}
	data, _, _ = request("GET", "/api/programs/manual", nil)
	if !bytes.Contains(data, []byte(`"status":"stopped"`)) {
		t.Fatalf("crash revived manual stop: %s", data)
	}
	// 超过启动宽限后，10秒合法停止不能被连续健康失败截断。
	marker := filepath.Join(dir, "long-stop-ready")
	pg := Program{Name: "long-stop", Command: "trap '' TERM; echo ready > " + strconv.Quote(marker) + "; while :; do sleep 1; done", Dir: dir, StopTimeout: 10}
	body, _ := json.Marshal(pg)
	data, _, err = request("PUT", "/api/programs/long-stop", body)
	if err != nil || !bytes.Contains(data, []byte(`"status":0`)) {
		t.Fatalf("long stop PUT: %s %v", data, err)
	}
	request("POST", "/api/programs/long-stop/start", nil)
	waitFor("long stop fixture", 5*time.Second, func() bool { _, err := os.Stat(marker); return err == nil })
	// 以当前代启动后的时间为准，确保 guardian 已结束30秒宽限。
	endWarmup := time.Now().Add(31 * time.Second)
	for time.Now().Before(endWarmup) {
		time.Sleep(100 * time.Millisecond)
	}
	if !readDiag() {
		t.Fatal("worker unavailable after warmup")
	}
	stableWorker, stableGeneration, stablePID := diag.WorkerPID, diag.Generation, readPID("kept")
	stopRequest, err := http.NewRequest("POST", base+"/api/programs/long-stop/stop", nil)
	if err != nil {
		t.Fatal(err)
	}
	authenticateGuardianFixture(stopRequest)
	stopClient := &http.Client{Timeout: 20 * time.Second}
	stopStarted := time.Now()
	response, err := stopClient.Do(stopRequest)
	if err != nil {
		t.Fatalf("legitimate long stop interrupted: %v", err)
	}
	data, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || !bytes.Contains(data, []byte(`"status":0`)) {
		t.Fatalf("long stop failed: %s", data)
	}
	if time.Since(stopStarted) < 9*time.Second {
		t.Fatalf("fixture did not exercise long stop: %s", time.Since(stopStarted))
	}
	if !readDiag() || diag.WorkerPID != stableWorker || diag.Generation != stableGeneration || readPID("kept") != stablePID {
		t.Fatal("legitimate long stop replaced worker or unrelated program")
	}
}
