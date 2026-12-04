//go:build darwin || linux || windows

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/navyran/gopm/internal/managedcmd"
	"github.com/shirou/gopsutil/v4/process"
)

func newHostAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	auth, err := openControlAuth(filepath.Join(t.TempDir(), "security.json"), "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	router := mux.NewRouter()
	registerHostAPI(router)
	return &authFixture{t: t, Handler: auth.wrap(router)}
}

func TestHostInventory(t *testing.T) {
	f := newHostAuthFixture(t)
	const processes = "/api/v1/host/processes"
	const ports = "/api/v1/host/ports"
	expectAuthStatus(t, f.call(http.MethodGet, processes, nil, ""), http.StatusForbidden)
	f.setup()
	session := f.cookie
	f.cookie = nil
	expectAuthStatus(t, f.call(http.MethodGet, ports, nil, ""), http.StatusUnauthorized)
	f.cookie = session

	response := f.call(http.MethodGet, processes, nil, "")
	expectAuthStatus(t, response, http.StatusOK)
	var snapshot struct{ Processes []hostProcess }
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range snapshot.Processes {
		if row.PID == int32(os.Getpid()) {
			found = true
			if !row.Managed || row.CanStop || row.Name == "" || row.StartedAt <= 0 {
				t.Fatalf("expected a protected and identifiable gopm process, got %+v", row)
			}
		}
	}
	if !found {
		t.Fatal("gopm PID missing from process inventory")
	}

	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	want := map[string]uint32{"tcp": uint32(tcp.Addr().(*net.TCPAddr).Port), "udp": uint32(udp.LocalAddr().(*net.UDPAddr).Port)}
	response = f.call(http.MethodGet, ports, nil, "")
	expectAuthStatus(t, response, http.StatusOK)
	var sockets struct{ Ports []hostPort }
	if err := json.Unmarshal(response.Body.Bytes(), &sockets); err != nil {
		t.Fatal(err)
	}
	for _, row := range sockets.Ports {
		if row.Port != want[row.Protocol] {
			continue
		}
		if row.PID == int32(os.Getpid()) && row.Family == "ipv4" && row.Address == "127.0.0.1" && row.Name != "" {
			delete(want, row.Protocol)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing socket owners for %v", want)
	}
}

func TestHostProcessStopUsesSnapshotAndProtectsManagedProcesses(t *testing.T) {
	f := newHostAuthFixture(t)
	f.setup()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestHostProcessFixture$"}
	managed := managedcmd.CommandArgv(binary, args...)
	managed.Env = append(os.Environ(), "GOPM_HOST_PROCESS_FIXTURE=1")
	if err := managed.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = managed.Stop(0) })

	stop := func(pid int, startedAt int64, status int) {
		t.Helper()
		path := fmt.Sprintf("/api/v1/host/processes/%d/stop", pid)
		expectAuthStatus(t, f.call(http.MethodPost, path, map[string]int64{"startedAt": startedAt}, ""), status)
	}
	stop(os.Getpid(), 1, http.StatusConflict)
	stop(os.Getppid(), 1, http.StatusConflict)
	stop(managed.PID(), 1, http.StatusConflict)

	child := exec.Command(binary, args...)
	child.Env = append(os.Environ(), "GOPM_HOST_PROCESS_FIXTURE=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	wait := make(chan error, 1)
	go func() { wait <- child.Wait() }()
	t.Cleanup(func() { _ = child.Process.Kill() })
	p := &process.Process{Pid: int32(child.Process.Pid)}
	startedAt, err := p.CreateTime()
	if err != nil || startedAt <= 0 {
		t.Fatalf("read child start time: %d, %v", startedAt, err)
	}
	csrf := f.csrf
	f.csrf = ""
	stop(child.Process.Pid, startedAt, http.StatusForbidden)
	f.csrf = csrf
	stop(child.Process.Pid, startedAt+1, http.StatusConflict)
	stop(child.Process.Pid, startedAt, http.StatusNoContent)
	select {
	case err := <-wait:
		if err == nil {
			t.Fatal("fixture exited on its own")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("external process did not exit after the stop request")
	}
	stop(child.Process.Pid, startedAt, http.StatusConflict)
}

func TestHostProcessFixture(t *testing.T) {
	if os.Getenv("GOPM_HOST_PROCESS_FIXTURE") != "1" {
		return
	}
	<-time.After(time.Minute)
	_, _ = io.WriteString(os.Stderr, "fixture process was not stopped\n")
}
