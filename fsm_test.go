package main

import (
	"context"
	"runtime"
	"testing"
	"time"
)

func TestStopCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture; Windows Job integration tests run separately")
	}
	p := NewProcess(Program{Name: "stop-compatibility", Command: "sleep 60 & wait", StopTimeout: 1})
	defer p.Close()
	p.startCommand()
	deadline := time.Now().Add(3 * time.Second)
	for p.PID() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if p.PID() == 0 {
		t.Fatal("command did not start")
	}
	p.stopCommand()
	if p.PID() != 0 || p.State() != Stopped {
		t.Fatalf("stop incomplete: pid=%d state=%s", p.PID(), p.State())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}
