package gops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// Process retains the original process identity interface.
type Process struct {
	Process interface {
		Pid() int
		PPid() int
		Executable() string
	}
}

func (p Process) Pid() int           { return p.Process.Pid() }
func (p Process) PPid() int          { return p.Process.PPid() }
func (p Process) Executable() string { return p.Process.Executable() }

type identity struct {
	pid, ppid int
	name      string
}

func (p identity) Pid() int           { return p.pid }
func (p identity) PPid() int          { return p.ppid }
func (p identity) Executable() string { return p.name }

// Sampling is best effort and never waits for a CPU measurement interval.
const sampleTimeout = 750 * time.Millisecond

func NewProcess(pid int) (Process, error) {
	if pid <= 0 {
		return Process{}, errors.New("invalid process ID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), sampleTimeout)
	defer cancel()
	p, err := process.NewProcessWithContext(ctx, int32(pid))
	if err != nil {
		return Process{}, err
	}
	ppid, err := p.PpidWithContext(ctx)
	if err != nil {
		return Process{}, err
	}
	name, _ := p.NameWithContext(ctx)
	return Process{identity{pid, int(ppid), name}}, nil
}

type ProcInfo struct {
	Pid  int     `json:"pid"`
	Pids []int   `json:"pids"`
	Rss  int     `json:"rss"`
	PCpu float64 `json:"pcpu"`
}

func (pi *ProcInfo) Add(add ProcInfo) {
	pi.Rss += add.Rss
	pi.PCpu += add.PCpu
}

// ProcInfo reports RSS in bytes and CPU as a percentage (100 is one core).
func (p *Process) ProcInfo() (ProcInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sampleTimeout)
	defer cancel()
	return p.procInfo(ctx)
}

func (p *Process) procInfo(ctx context.Context) (pi ProcInfo, err error) {
	if p == nil || p.Process == nil {
		return pi, errors.New("missing process")
	}
	pi.Pid = p.Pid()
	proc, err := process.NewProcessWithContext(ctx, int32(p.Pid()))
	if err != nil {
		return pi, err
	}
	mem, err := proc.MemoryInfoWithContext(ctx)
	if err != nil {
		return pi, err
	}
	if mem.RSS > uint64(^uint(0)>>1) {
		return pi, fmt.Errorf("RSS overflows int: %d", mem.RSS)
	}
	pi.Rss = int(mem.RSS)
	pi.PCpu, err = proc.CPUPercentWithContext(ctx)
	return pi, err
}

func (p *Process) Children(recursive bool) []Process {
	ctx, cancel := context.WithTimeout(context.Background(), sampleTimeout)
	defer cancel()
	return p.children(ctx, recursive)
}

func (p *Process) children(ctx context.Context, recursive bool) (children []Process) {
	if p == nil || p.Process == nil {
		return nil
	}
	processes, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil
	}
	byParent := make(map[int][]Process)
	for _, proc := range processes {
		if ctx.Err() != nil {
			break
		}
		ppid, err := proc.PpidWithContext(ctx)
		if err != nil {
			continue
		}
		child := Process{identity{pid: int(proc.Pid), ppid: int(ppid)}}
		byParent[int(ppid)] = append(byParent[int(ppid)], child)
	}
	seen := map[int]bool{p.Pid(): true}
	var visit func(int)
	visit = func(pid int) {
		for _, child := range byParent[pid] {
			if ctx.Err() != nil {
				return
			}
			if seen[child.Pid()] {
				continue
			}
			seen[child.Pid()] = true
			if proc, err := process.NewProcessWithContext(ctx, int32(child.Pid())); err == nil {
				name, _ := proc.NameWithContext(ctx)
				child.Process = identity{child.Pid(), child.PPid(), name}
			}
			children = append(children, child)
			if recursive {
				visit(child.Pid())
			}
		}
	}
	visit(p.Pid())
	return children
}

// ChildrenProcInfo shares one deadline across enumeration and all children.
// Missing, exited, or inaccessible children are skipped.
func (p *Process) ChildrenProcInfo(recursive bool) (pi ProcInfo) {
	if p == nil || p.Process == nil {
		return pi
	}
	pi.Pid = p.Pid()
	ctx, cancel := context.WithTimeout(context.Background(), sampleTimeout)
	defer cancel()
	for _, child := range p.children(ctx, recursive) {
		if ctx.Err() != nil {
			break
		}
		info, err := child.procInfo(ctx)
		if err != nil {
			continue
		}
		pi.Add(info)
		pi.Pids = append(pi.Pids, child.Pid())
	}
	return pi
}
