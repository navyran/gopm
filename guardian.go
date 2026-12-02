package main

import (
	"context"
	"github.com/navyran/gopm/internal/guardian"
	"github.com/navyran/gopm/internal/managedcmd"
)

func guardianEnabled() bool { return guardian.Enabled() }
func runGuardian(configPath string) error {
	return runGuardianWithRecovery(configPath, false)
}

// runGuardianWithRecovery 由显式 --resume 启用快照恢复，普通启动仍沿用 start_auto。
func runGuardianWithRecovery(configPath string, resume bool) error {
	if resume {
		return guardian.Resume(context.Background(), configPath, guardian.DefaultPolicy())
	}
	return guardian.Run(context.Background(), configPath, guardian.DefaultPolicy())
}
func workerRequestRestart() error { return workerRequestRestartOperation("") }
func workerRequestRestartOperation(operationID string) error {
	return guardian.Request("/restart", guardian.Ownership{}, operationID)
}
func workerRequestShutdown() error      { return guardian.Request("/shutdown", guardian.Ownership{}, "") }
func workerGuardianGeneration() uint64  { return guardian.Generation() }
func workerGuardianOperationID() string { return guardian.OperationID() }

// workerStartGuardian must be called before any AutoStart or webhook execution.
// A controlProbe must use the Supervisor's actual control lock/lifecycle path.
func workerStartGuardian(controlProbe func(context.Context) error) (func(), error) {
	if guardianEnabled() {
		managedcmd.SetOwnershipHooks(managedcmd.OwnershipHooks{
			BeforeStart: func() error { return guardian.Request("/start", guardian.Ownership{}, "") },
			Register: func(o managedcmd.Ownership) error {
				return guardian.Request("/register", guardian.Ownership{PID: o.PID, GroupID: o.GroupID, JobHandle: o.JobHandle}, "")
			},
			Released: func(o managedcmd.Ownership) {
				_ = guardian.Request("/release", guardian.Ownership{PID: o.PID, GroupID: o.GroupID, JobHandle: o.JobHandle}, "")
			},
		})
	}
	return guardian.StartWorker(controlProbe)
}
