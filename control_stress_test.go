package main

import (
	"encoding/json"
	"net/http"
	"runtime"
	"testing"
	"time"
)

func TestControlThousandStartStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture; native Windows stress required separately")
	}
	s, server := regressionServer(t)
	pg := Program{Name: "stress-isolated", Command: "exec sleep 60", StopTimeout: 1}
	data, _ := json.Marshal(pg)
	regressionRequest(t, server, http.MethodPut, "/api/programs/stress-isolated", data)
	p, _ := s.getProcess(pg.Name)
	// 故意填满一个无人消费订阅，整个压力过程必须继续完成。
	s.eventB.NewChanString("slow")
	baseline := runtime.NumGoroutine()
	for i := 0; i < 1000; i++ {
		result := regressionRequest(t, server, http.MethodPost, "/api/programs/stress-isolated/start", nil)
		if string(result) == "" {
			t.Fatal("empty start response")
		}
		deadline := time.Now().Add(3 * time.Second)
		for p.PID() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if p.PID() == 0 {
			t.Fatalf("cycle %d did not start: %s", i, p.State())
		}
		result = regressionRequest(t, server, http.MethodPost, "/api/programs/stress-isolated/stop", nil)
		var response map[string]interface{}
		if err := json.Unmarshal(result, &response); err != nil || response["status"] != float64(0) {
			t.Fatalf("cycle %d stop: %s %v", i, result, err)
		}
		if p.PID() != 0 || p.State() != Stopped {
			t.Fatalf("cycle %d retained instance: pid=%d state=%s", i, p.PID(), p.State())
		}
	}
	s.eventB.CloseWriter("slow")
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > baseline+12 && time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > baseline+12 {
		t.Fatalf("goroutines did not settle: before=%d after=%d", baseline, n)
	}
	if n := s.eventB.ListenerCount(); n != 0 {
		t.Fatalf("subscriptions retained: %d", n)
	}
}
