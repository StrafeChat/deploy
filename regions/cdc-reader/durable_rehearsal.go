package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gocql/gocql"
)

const durableRoot = "/tmp/strafe-durable-plans"

func durableTask() (int, error) {
	task, err := strconv.Atoi(os.Getenv("REGIONAL_PLAN_TASK"))
	if err != nil || task < 102 || task > 104 {
		return 0, errors.New("invalid durable fixture task")
	}
	return task, nil
}
func durableControllerChild(ctx context.Context, s *gocql.Session) error {
	task, err := durableTask()
	if err != nil {
		return err
	}
	contract, table, err := durableFixtureContract(ctx, s, task)
	if err != nil {
		return err
	}
	row, err := readPlanRow(ctx, s, task)
	if err != nil {
		return err
	}
	p := &ownedScanProgress{session: s, task: task, contract: contract, owner: row.Snapshot.Owner, epoch: row.Snapshot.Epoch}
	stop := func() error {
		if err := os.WriteFile(fmt.Sprintf("%s/%d/ready", durableRoot, task), []byte("durable plan persisted"), 0600); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if task == 102 {
		id, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		plan := durablePlan{Version: 1, Task: task, ID: id.String(), Transition: handoffTransition(p, row.Snapshot.Position, "durable-b")}
		if err := stagePlan(ctx, s, plan); err != nil {
			return err
		}
		return stop()
	}
	read, apply := databaseScanIO(s, rangeQuery, []any{int64(math.MinInt64), int64(math.MaxInt64)}, table)
	receipts := 0
	writeReceipt := apply
	apply = func(ctx context.Context, row scanRow) (bool, error) {
		applied, err := writeReceipt(ctx, row)
		if applied && err == nil {
			receipts++
		}
		return applied, err
	}
	progress := &resolvingScanProgress{ownedScanProgress: p}
	progress.attemptSave = func(ctx context.Context, old, next scanPosition) error {
		if receipts == 0 {
			return errors.New("checkpoint crash requires acknowledged source receipts")
		}
		id, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		plan := durablePlan{Version: 1, Task: task, ID: id.String(), Transition: checkpointTransition(p, old, next)}
		if err := stagePlan(ctx, s, plan); err != nil {
			return err
		}
		if task == 103 {
			if err := commitPlan(ctx, s, plan); err != nil {
				return err
			}
		}
		return stop()
	}
	_, err = (&reconciler{progress: progress, contract: contract, read: read, apply: apply}).step(ctx, nil)
	return err
}

type durableCaseResult struct {
	Task                 int   `json:"task"`
	PendingApplied       bool  `json:"pending_plan_applied"`
	CompletedRecognized  bool  `json:"completed_plan_recognized"`
	StalePlanRefused     bool  `json:"retired_plan_cannot_reapply_or_restage"`
	SlotsRetired         bool  `json:"plan_slots_empty_after_recovery"`
	Receipts             int   `json:"receipts"`
	Passes               int64 `json:"completed_passes"`
	Epoch                int64 `json:"owner_epoch"`
	SecondPassNewEffects int   `json:"second_pass_new_effects"`
}

func durableRecoveryChild(ctx context.Context, s *gocql.Session) error {
	task, err := durableTask()
	if err != nil {
		return err
	}
	// No transition/owner/cursor arrives through env or an inherited session.
	contract, table, err := durableFixtureContract(ctx, s, task)
	if err != nil {
		return err
	}
	plan, pending, err := recoverPlan(ctx, s, task, contract)
	if err != nil {
		return err
	}
	result := durableCaseResult{Task: task, PendingApplied: pending, CompletedRecognized: !pending}
	if err := commitPlan(ctx, s, plan); !errors.Is(err, errScanOwner) {
		return fmt.Errorf("retired plan reapplied: %v", err)
	}
	if err := stagePlan(ctx, s, plan); !errors.Is(err, errScanOwner) {
		return fmt.Errorf("old plan restaged: %v", err)
	}
	result.StalePlanRefused = true
	row, err := readPlanRow(ctx, s, task)
	if err != nil {
		return err
	}
	if row.PendingID != "" || row.CompletedID != "" || len(row.Pending) != 0 || len(row.Completed) != 0 {
		return errors.New("acknowledged plan not retired")
	}
	p := &ownedScanProgress{session: s, task: task, contract: contract, owner: row.Snapshot.Owner, epoch: row.Snapshot.Epoch}
	read, apply := databaseScanIO(s, rangeQuery, []any{int64(math.MinInt64), int64(math.MaxInt64)}, table)
	r := &reconciler{progress: &durableScanProgress{p}, contract: contract, read: read, apply: apply}
	for target := int64(1); target <= 2; target++ {
		completed := false
		for i := 0; i < 40; i++ {
			pos, err := p.load(ctx)
			if err != nil {
				return err
			}
			if pos.Pass >= target {
				completed = true
				break
			}
			page, err := r.step(ctx, nil)
			if err != nil {
				return err
			}
			if target == 2 {
				result.SecondPassNewEffects += page.Applied
			}
		}
		if !completed {
			return errors.New("durable recovery exceeded page budget")
		}
	}
	iter := s.Query("SELECT scope,operation,value FROM " + table).WithContext(ctx).Iter()
	var item scanRow
	for iter.Scan(&item.Scope, &item.Operation, &item.Value) {
		result.Receipts++
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if result.Receipts != 37 || result.SecondPassNewEffects != 0 {
		return errors.New("durable recovery did not converge")
	}
	final, err := readPlanRow(ctx, s, task)
	if err != nil {
		return err
	}
	result.SlotsRetired = final.PendingID == "" && final.CompletedID == "" && len(final.Pending) == 0 && len(final.Completed) == 0
	if !result.SlotsRetired {
		return errors.New("plan metadata retained after acknowledgement")
	}
	result.Passes = final.Snapshot.Position.Pass
	result.Epoch = final.Snapshot.Epoch
	return json.NewEncoder(os.Stdout).Encode(result)
}
func durableCommand(ctx context.Context, mode string, task int) (*exec.Cmd, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, executable)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "REGIONAL_RANGE_FAULT=") || strings.HasPrefix(entry, "REGIONAL_PLAN_TASK=") {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "REGIONAL_RANGE_FAULT="+mode, fmt.Sprintf("REGIONAL_PLAN_TASK=%d", task))
	cmd.Stderr = os.Stderr
	return cmd, nil
}
func killDurableController(ctx context.Context, task int) error {
	cmd, err := durableCommand(ctx, "durable-crash", task)
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if err := waitSignal(ctx, fmt.Sprintf("%s/%d/ready", durableRoot, task)); err != nil {
		return err
	}
	if err := cmd.Process.Kill(); err != nil {
		return err
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		return fmt.Errorf("controller did not die from SIGKILL: %v", err)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		return errors.New("controller exit not SIGKILL")
	}
	return nil
}
func durableRehearsal(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 120*time.Second)
	defer cancel()
	if err := os.Mkdir(durableRoot, 0700); err != nil {
		return err
	}
	var results []durableCaseResult
	for _, task := range []int{102, 103, 104} {
		if err := os.Mkdir(fmt.Sprintf("%s/%d", durableRoot, task), 0700); err != nil {
			return err
		}
		contract, table, err := durableFixtureContract(ctx, s, task)
		if err != nil {
			return err
		}
		if err := s.Query("CREATE TABLE " + table + " (scope text,operation text,value text,PRIMARY KEY(scope,operation))").WithContext(ctx).Exec(); err != nil {
			return err
		}
		applied, err := s.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch) VALUES (?,0,0,?,?,'durable-a',1) IF NOT EXISTS", task, []byte{}, contract).WithContext(ctx).MapScanCAS(map[string]any{})
		if err != nil {
			return err
		}
		if !applied {
			return errors.New("durable task already exists")
		}
		if err := killDurableController(ctx, task); err != nil {
			return err
		}
		// Fresh executable + fresh database session recovers only from durable state.
		cmd, err := durableCommand(ctx, "durable-recover", task)
		if err != nil {
			return err
		}
		output, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("durable replacement failed: %w", err)
		}
		var result durableCaseResult
		if err := json.Unmarshal(output, &result); err != nil {
			return err
		}
		if result.Task != task || result.Passes != 2 || result.Receipts != 37 || !result.StalePlanRefused || !result.SlotsRetired {
			return errors.New("durable replacement result invalid")
		}
		if task == 103 && !result.CompletedRecognized || task != 103 && !result.PendingApplied {
			return errors.New("replacement misclassified durable transition")
		}
		if task == 102 && result.Epoch != 2 || task != 102 && result.Epoch != 1 {
			return errors.New("recovery incremented owner epoch twice")
		}
		results = append(results, result)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"result": "PASS", "killed_controllers": 3, "fresh_recovery_processes": 3, "durable_plans": results, "scope": "synthetic same-row staged/completed plans; explicit controller SIGKILL at acknowledged barriers"})
}
