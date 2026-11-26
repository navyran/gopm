package gops

import (
	"os"
	"testing"
)

func TestProcInfo(t *testing.T) {
	p, err := NewProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	pi, err := p.ProcInfo()
	if err != nil {
		t.Fatal(err)
	}
	if pi.Pid != os.Getpid() || pi.Rss <= 0 || pi.PCpu < 0 {
		t.Fatalf("invalid process sample: %+v", pi)
	}
}

func TestInvalidProcess(t *testing.T) {
	if _, err := NewProcess(-1); err == nil {
		t.Fatal("accepted invalid PID")
	}
	var p Process
	if _, err := p.ProcInfo(); err == nil {
		t.Fatal("accepted missing process")
	}
	if children := p.Children(true); len(children) != 0 {
		t.Fatal(children)
	}
}
