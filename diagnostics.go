package main

import (
	"encoding/json"
	"net/http"
	"os"
	"runtime"
)

// hDiagnostics 仅允许已鉴权或回环访问，不暴露命令和环境变量。
func (s *Supervisor) hDiagnostics(w http.ResponseWriter, r *http.Request) {
	if !restartAuthorized(r) {
		http.Error(w, "diagnostics requires authentication or loopback access", 403)
		return
	}
	type instance struct {
		Name    string   `json:"name"`
		PID     int      `json:"pid"`
		State   FSMState `json:"state"`
		Desired bool     `json:"desired"`
	}
	instances := make([]instance, 0)
	for _, p := range s.procs() {
		instances = append(instances, instance{p.Name, p.PID(), p.State(), p.Desired()})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"workerPID": os.Getpid(), "generation": workerGuardianGeneration(), "goroutines": runtime.NumGoroutine(), "subscriptions": s.eventB.ListenerCount(), "droppedEvents": s.eventB.Dropped(), "draining": s.isDraining(), "ownershipReviewPending": s.ownershipReviewPending, "programs": instances})
}
