package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/gocql/gocql"
)

const faultTask = 100
const faultRoot = "/tmp/strafe-range-fault"

func faultProgress(ctx context.Context, session *gocql.Session, owner string, epoch int64) (*ownedScanProgress, error) {
	var contract string
	if err := session.Query("SELECT contract FROM regional_fixture.range_progress WHERE task=?", faultTask).WithContext(ctx).Scan(&contract); err != nil {
		return nil, err
	}
	return &ownedScanProgress{session: session, task: faultTask, contract: contract, owner: owner, epoch: epoch}, nil
}
func faultWorker(session *gocql.Session, p *ownedScanProgress) *reconciler {
	read, apply := databaseScanIO(session, rangeQuery, []any{int64(math.MinInt64), int64(math.MaxInt64)}, "regional_fixture.range_fault_effects")
	return &reconciler{progress: p, contract: p.contract, read: read, apply: apply}
}
func faultCrashChild(ctx context.Context, session *gocql.Session) error {
	p, err := faultProgress(ctx, session, "crash-worker", 1)
	if err != nil {
		return err
	}
	_, err = faultWorker(session, p).step(ctx, func() error {
		if err := os.WriteFile(faultRoot+"/child-effects-ready", []byte("receipts acknowledged; checkpoint not attempted"), 0600); err != nil {
			return err
		}
		// Only the parent owns this child process and kills it after seeing the barrier.
		<-ctx.Done()
		return ctx.Err()
	})
	return err
}

type rangeFaultEvidence struct {
	ChildKilled             bool  `json:"owned_worker_killed_with_sigkill"`
	CrashPositionUnchanged  bool  `json:"crash_before_checkpoint_kept_position"`
	ReplayNewEffects        int   `json:"post_crash_page_new_effects"`
	SourceRefused           bool  `json:"source_page_refused_without_quorum"`
	ProgressReadRefused     bool  `json:"progress_read_refused_without_quorum"`
	ProgressSaveRefused     bool  `json:"checkpoint_refused_without_quorum"`
	HandoffRefused          bool  `json:"handoff_refused_without_quorum"`
	SerialResolutionRefused bool  `json:"serial_resolution_refused_without_quorum"`
	OutageStateUnchanged    bool  `json:"restored_owner_epoch_and_position_unchanged"`
	DeadIdentityRefused     bool  `json:"dead_worker_identity_refused_after_recovery"`
	FinalRows               int   `json:"final_receipts"`
	FinalPasses             int64 `json:"completed_passes"`
	FinalEpoch              int64 `json:"final_owner_epoch"`
	SecondPassNewEffects    int   `json:"second_pass_new_effects"`
}

func sameScanPosition(a, b scanPosition) bool {
	return a.Revision == b.Revision && a.Pass == b.Pass && a.Contract == b.Contract && bytes.Equal(a.State, b.State)
}
func rangeFaultController(parent context.Context, session *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 180*time.Second)
	defer cancel()
	// The containing Docker container is unique to this disposable rehearsal.
	if err := os.Mkdir(faultRoot, 0700); err != nil {
		return err
	}
	if err := session.Query("CREATE TABLE regional_fixture.range_fault_effects (scope text,operation text,value text,PRIMARY KEY(scope,operation))").WithContext(ctx).Exec(); err != nil {
		return err
	}
	// This task is separate from the completed fairness fixture. Contract binds its
	// query/bounds/schema/protocol; receipt table is part of the fault-task version.
	var tableID gocql.UUID
	if err := session.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&tableID); err != nil {
		return err
	}
	contract := fmt.Sprintf("fault-v1|protocol=4|page=%d|%s|%s|%d|%d", scanPageSize, tableID, rangeQuery, int64(math.MinInt64), int64(math.MaxInt64))
	applied, err := session.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch) VALUES (?,0,0,?,?,'crash-worker',1) IF NOT EXISTS", faultTask, []byte{}, contract).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("fault task already exists")
	}
	old, err := faultProgress(ctx, session, "crash-worker", 1)
	if err != nil {
		return err
	}
	initial, err := old.load(ctx)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	child := exec.CommandContext(ctx, executable)
	for _, entry := range os.Environ() {
		if len(entry) >= len("REGIONAL_RANGE_FAULT=") && entry[:len("REGIONAL_RANGE_FAULT=")] == "REGIONAL_RANGE_FAULT=" {
			continue
		}
		child.Env = append(child.Env, entry)
	}
	child.Env = append(child.Env, "REGIONAL_RANGE_FAULT=crash-worker")
	child.Stdout = os.Stderr
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		return err
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	if err := waitSignal(ctx, faultRoot+"/child-effects-ready"); err != nil {
		return err
	}
	if err := child.Process.Kill(); err != nil {
		return err
	}
	waitErr := child.Wait()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		return fmt.Errorf("child did not die from SIGKILL: %v", waitErr)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		return errors.New("child exit was not SIGKILL")
	}
	e := &rangeFaultEvidence{ChildKilled: true}
	afterCrash, err := old.load(ctx)
	if err != nil {
		return err
	}
	if !sameScanPosition(initial, afterCrash) {
		return errors.New("killed child advanced progress")
	}
	e.CrashPositionUnchanged = true
	recovered, err := old.takeover(ctx, afterCrash, "recovery-worker")
	if err != nil {
		return err
	}
	replay, err := faultWorker(session, recovered).step(ctx, nil)
	if err != nil {
		return err
	}
	e.ReplayNewEffects = replay.Applied
	if replay.Rows == 0 || replay.Applied != 0 {
		return errors.New("killed child's page did not replay without new receipts")
	}
	beforeOutage, err := recovered.load(ctx)
	if err != nil {
		return err
	}
	if len(beforeOutage.State) == 0 || beforeOutage.Pass != 0 {
		return errors.New("fault fixture needs saved partial-pass progress")
	}
	if err := os.WriteFile(faultRoot+"/quorum-ready", []byte("crash recovered; partial pass saved"), 0600); err != nil {
		return err
	}
	if err := waitSignal(ctx, faultRoot+"/quorum-down"); err != nil {
		return err
	}
	requireUnavailable := func(label string, err error) error {
		if !availabilityError(err) {
			return fmt.Errorf("%s expected database availability failure, got %v", label, err)
		}
		return nil
	}
	_, err = faultWorker(session, recovered).read(ctx, beforeOutage.State)
	if err := requireUnavailable("source", err); err != nil {
		return err
	}
	e.SourceRefused = true
	_, err = recovered.load(ctx)
	if err := requireUnavailable("progress read", err); err != nil {
		return err
	}
	e.ProgressReadRefused = true
	attempted := scanPosition{Revision: beforeOutage.Revision + 1, Pass: beforeOutage.Pass + 1, Contract: contract}
	err = recovered.save(ctx, beforeOutage, attempted)
	if err := requireUnavailable("checkpoint", err); err != nil {
		return err
	}
	e.ProgressSaveRefused = true
	_, err = recovered.takeover(ctx, beforeOutage, "outage-worker")
	if err := requireUnavailable("handoff", err); err != nil {
		return err
	}
	e.HandoffRefused = true
	_, err = readOwnedSnapshot(ctx, session, faultTask)
	if err := requireUnavailable("SERIAL outcome resolution", err); err != nil {
		return err
	}
	e.SerialResolutionRefused = true
	if err := os.WriteFile(faultRoot+"/quorum-checked", []byte("source/load/save/handoff unavailable"), 0600); err != nil {
		return err
	}
	if err := waitSignal(ctx, faultRoot+"/quorum-restored"); err != nil {
		return err
	}
	// Errors are not assumed to mean rollback. Reread authoritative owner/epoch and
	// every cursor field after restoration before allowing any continuation.
	restored, err := recovered.load(ctx)
	if err != nil {
		return err
	}
	if !sameScanPosition(beforeOutage, restored) {
		return errors.New("owner/position changed during refused outage operations")
	}
	e.OutageStateUnchanged = true
	resumed, err := recovered.takeover(ctx, restored, "post-outage-worker")
	if err != nil {
		return err
	}
	r := faultWorker(session, resumed)
	for target := int64(1); target <= 2; target++ {
		completed := false
		for i := 0; i < 40; i++ {
			pos, err := resumed.load(ctx)
			if err != nil {
				return err
			}
			if pos.Pass >= target {
				completed = true
				break
			}
			step, err := r.step(ctx, nil)
			if err != nil {
				return err
			}
			if target == 2 {
				e.SecondPassNewEffects += step.Applied
			}
		}
		if !completed {
			return errors.New("fault recovery exceeded page budget")
		}
	}
	if e.SecondPassNewEffects != 0 {
		return errors.New("fault second pass created new receipts")
	}
	if _, err = old.load(ctx); !errors.Is(err, errScanOwner) {
		return fmt.Errorf("dead worker's identity not refused: %v", err)
	}
	if err = old.save(ctx, initial, initial); !errors.Is(err, errScanOwner) {
		return fmt.Errorf("dead worker's progress not refused: %v", err)
	}
	e.DeadIdentityRefused = true
	iter := session.Query("SELECT scope,operation,value FROM regional_fixture.range_fault_effects").WithContext(ctx).Iter()
	var row scanRow
	for iter.Scan(&row.Scope, &row.Operation, &row.Value) {
		e.FinalRows++
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if e.FinalRows != 37 {
		return fmt.Errorf("fault recovery expected 37 receipts, got %d", e.FinalRows)
	}
	final, err := resumed.load(ctx)
	if err != nil {
		return err
	}
	e.FinalPasses = final.Pass
	e.FinalEpoch = resumed.epoch
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"result": "PASS", "range_faults": e, "scope": "owned child SIGKILL and controlled total data-quorum loss; synthetic immutable receipts only"})
}
