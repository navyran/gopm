package main

import (
	"context"

	"github.com/navyran/gopm/internal/guardian"
	"github.com/navyran/gopm/internal/managedcmd"
)

func guardianEnabled() bool { return guardian.Enabled() }

// runGuardianWithRecovery 由显式 --resume 启用快照恢复，普通启动仍沿用 start_auto。
func runGuardianWithRecovery(configPath string, resume bool) error {
	if resume {
		return guardian.Resume(context.Background(), configPath, guardian.DefaultPolicy())
	}
	return guardian.Run(context.Background(), configPath, guardian.DefaultPolicy())
}
func workerPrepareRestart() error {
	return guardian.Request("/prepare-restart", guardian.Ownership{}, "")
}
func workerRequestRestartOperation(operationID string) error {
	return guardian.Request("/restart", guardian.Ownership{}, operationID)
}
func workerRequestShutdown() error      { return guardian.Request("/shutdown", guardian.Ownership{}, "") }
func workerReportServing() error        { return guardian.Request("/serving", guardian.Ownership{}, "") }
func workerGuardianGeneration() uint64  { return guardian.Generation() }
func workerGuardianOperationID() string { return guardian.OperationID() }
func workerRecoveryID() string          { return guardian.RecoveryID() }

// Install the ownership gates before serving requests or starting programs.
func workerInstallGuardianHooks() {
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
}

// The probe uses the Supervisor's actual control lock and lifecycle path.
func workerStartGuardian(controlProbe func(context.Context) error) (func(), error) {
	return guardian.StartWorker(controlProbe)
}
