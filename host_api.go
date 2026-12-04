package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/navyran/gopm/internal/managedcmd"
	"github.com/shirou/gopsutil/v4/common"
	"github.com/shirou/gopsutil/v4/process"
)

type hostProcess struct {
	PID         int32  `json:"pid"`
	ParentPID   int32  `json:"parentPid,omitempty"`
	Name        string `json:"name,omitempty"`
	StartedAt   int64  `json:"startedAt,omitempty"`
	MemoryBytes uint64 `json:"memoryBytes,omitempty"`
	Managed     bool   `json:"managed"`
	CanStop     bool   `json:"canStop"`
}

type hostPort struct {
	Protocol string `json:"protocol"`
	Family   string `json:"family"`
	Address  string `json:"address"`
	Port     uint32 `json:"port"`
	PID      int32  `json:"pid"`
	Name     string `json:"name,omitempty"`
}

var (
	errHostProcessChanged  = errors.New("process exited or changed")
	errHostProcessManaged  = errors.New("process is managed by gopm or protected")
	errHostStopUnsupported = errors.New("process stop is unavailable on this host")
)

func registerHostAPI(router *mux.Router) {
	router.HandleFunc("/api/v1/host/processes", hostSnapshot(serveHostProcesses)).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/host/ports", hostSnapshot(serveHostPorts)).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/host/processes/{pid}/stop", hostAdmin(serveHostProcessStop)).Methods(http.MethodPost)
}

func hostAdmin(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity := controlIdentity(r)
		if !identity.Admin || identity.Kind != "session" {
			http.Error(w, "administrator session required", http.StatusForbidden)
			return
		}
		handler(w, r)
	}
}

func hostSnapshot(handler http.HandlerFunc) http.HandlerFunc {
	busy := make(chan struct{}, 1)
	return hostAdmin(func(w http.ResponseWriter, r *http.Request) {
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			http.Error(w, "host inventory is already being collected", http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		handler(w, r.WithContext(ctx))
	})
}

func hostManagedPID(pid int32) (bool, error) {
	if int(pid) == os.Getpid() || int(pid) == os.Getppid() {
		return true, nil
	}
	return managedcmd.OwnsPID(int(pid))
}

func hostProcessContext(ctx context.Context) context.Context {
	// PIDs in the inventory and in a stop request must use the same PID namespace.
	return context.WithValue(ctx, common.EnvKey, common.EnvMap{common.HostProcEnvKey: "/proc"})
}

func serveHostProcesses(w http.ResponseWriter, r *http.Request) {
	ctx := hostProcessContext(r.Context())
	pids, err := process.PidsWithContext(ctx)
	if err != nil {
		http.Error(w, "process inventory unavailable", http.StatusServiceUnavailable)
		return
	}
	sort.Slice(pids, func(i, j int) bool { return pids[i] < pids[j] })
	rows := make([]hostProcess, 0, len(pids))
	partial := false
	for _, pid := range pids {
		if ctx.Err() != nil {
			partial = true
			break
		}
		if pid <= 0 {
			continue
		}
		p := &process.Process{Pid: pid}
		row := hostProcess{PID: pid}
		row.StartedAt, _ = p.CreateTimeWithContext(ctx)
		row.Name = hostProcessName(ctx, pid)
		parentPID, _ := p.PpidWithContext(ctx)
		row.ParentPID = max(0, parentPID)
		if memory, err := p.MemoryInfoWithContext(ctx); err == nil && memory != nil {
			row.MemoryBytes = memory.RSS
		}
		managed, ownerErr := hostManagedPID(pid)
		row.Managed = managed
		row.CanStop = pid > 1 && row.StartedAt > 0 && !managed && ownerErr == nil
		if row.Name == "" || row.StartedAt <= 0 {
			partial = true
		}
		rows = append(rows, row)
	}
	controlJSON(w, http.StatusOK, struct {
		Processes []hostProcess `json:"processes"`
		Partial   bool          `json:"partial"`
	}{rows, partial})
}

func serveHostPorts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ports, partial, err := hostListeningPorts(ctx)
	if err != nil {
		http.Error(w, "listening socket inventory unavailable", http.StatusServiceUnavailable)
		return
	}
	if ports == nil {
		ports = []hostPort{}
	}
	names := make(map[int32]string)
	for i := range ports {
		row := &ports[i]
		if row.PID <= 0 || ctx.Err() != nil {
			partial = true
			continue
		}
		name, cached := names[row.PID]
		if !cached {
			name = hostProcessName(ctx, row.PID)
			names[row.PID] = name
		}
		row.Name = name
		partial = partial || name == ""
	}
	sort.Slice(ports, func(i, j int) bool {
		a, b := ports[i], ports[j]
		if a.Port != b.Port {
			return a.Port < b.Port
		}
		if a.Protocol != b.Protocol {
			return a.Protocol < b.Protocol
		}
		if a.Family != b.Family {
			return a.Family < b.Family
		}
		if a.Address != b.Address {
			return a.Address < b.Address
		}
		return a.PID < b.PID
	})
	controlJSON(w, http.StatusOK, struct {
		Ports   []hostPort `json:"ports"`
		Partial bool       `json:"partial"`
	}{ports, partial})
}

func serveHostProcessStop(w http.ResponseWriter, r *http.Request) {
	if !time.Now().Before(controlIdentity(r).RecentUntil) {
		http.Error(w, "recent administrator sign-in required", http.StatusForbidden)
		return
	}
	pid, err := strconv.ParseInt(mux.Vars(r)["pid"], 10, 32)
	if err != nil || pid <= 1 {
		http.Error(w, "invalid process ID", http.StatusBadRequest)
		return
	}
	var input struct {
		StartedAt int64 `json:"startedAt"`
	}
	if !decodeControlJSON(w, r, &input) {
		return
	}
	if input.StartedAt <= 0 {
		http.Error(w, "process start time required", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	switch err := stopHostProcess(ctx, int32(pid), input.StartedAt); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errHostProcessChanged), errors.Is(err, errHostProcessManaged):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, os.ErrPermission):
		http.Error(w, "operating system denied permission to stop process", http.StatusForbidden)
	default:
		http.Error(w, "process stop unavailable", http.StatusServiceUnavailable)
	}
}

func checkHostStop(pid int32) error {
	managed, err := hostManagedPID(pid)
	if managed {
		return errHostProcessManaged
	}
	return err
}

func checkHostStartTime(ctx context.Context, pid int32, expected int64) error {
	p := &process.Process{Pid: pid}
	startedAt, err := p.CreateTimeWithContext(hostProcessContext(ctx))
	if err != nil {
		return err
	}
	if startedAt <= 0 || startedAt != expected {
		return errHostProcessChanged
	}
	return ctx.Err()
}
