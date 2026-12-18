package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/gocql/gocql"
)

const schedulerRoot = "/tmp/strafe-scheduler"

func schedulerChild(parent context.Context, s *gocql.Session, crash bool) error {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	group := os.Getenv("REGIONAL_JOB_GROUP")
	var hook func(schedulerResult) error
	if crash {
		hook = func(result schedulerResult) error {
			body, err := json.Marshal(result)
			if err != nil {
				return err
			}
			if err := os.WriteFile(schedulerRoot+"/ready", body, 0600); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}
	result, err := runScheduledGroup(ctx, s, group, hook)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
func schedulerCommand(ctx context.Context, mode, group string) (*exec.Cmd, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, executable)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "REGIONAL_RANGE_FAULT=") || strings.HasPrefix(entry, "REGIONAL_JOB_GROUP=") || strings.HasPrefix(entry, "REGIONAL_PLAN_TASK=") {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "REGIONAL_RANGE_FAULT="+mode, "REGIONAL_JOB_GROUP="+group)
	cmd.Stderr = os.Stderr
	return cmd, nil
}
func schedulerRehearsal(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 120*time.Second)
	defer cancel()
	if err := os.Mkdir(schedulerRoot, 0700); err != nil {
		return err
	}
	if err := s.Query("CREATE TABLE " + scheduledEffects + " (scope text,operation text,value text,PRIMARY KEY(scope,operation))").WithContext(ctx).Exec(); err != nil {
		return err
	}
	id, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	group := id.String()
	var source gocql.UUID
	if err := s.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&source); err != nil {
		return err
	}
	var jobs []scheduledJob
	used := map[int]bool{}
	for _, b := range fixtureRanges() {
		task := 0
		for attempt := 0; attempt < 32; attempt++ {
			id, err := gocql.RandomUUID()
			if err != nil {
				return err
			}
			candidate := int(binary.BigEndian.Uint32(id[:4])&0x3fffffff) + 1000
			if !used[candidate] {
				used[candidate] = true
				task = candidate
				break
			}
		}
		if task == 0 {
			return errors.New("failed to allocate unique fixture task")
		}
		j := scheduledJob{Task: task, Version: 1, Group: group, Source: source.String(), Lower: b.Lower, Upper: b.Upper, Target: 2}
		applied, err := s.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch,job_group,job_version,job_lower,job_upper,job_source,job_target) VALUES (?,0,0,?,?,'unassigned',1,?,?,?,?,?,?) IF NOT EXISTS", task, []byte{}, scheduledContract(j), group, j.Version, j.Lower, j.Upper, j.Source, j.Target).WithContext(ctx).MapScanCAS(map[string]any{})
		if err != nil {
			return err
		}
		if !applied {
			return errors.New("random job id collided with existing row")
		}
		j, err = readScheduledJob(ctx, s, task)
		if err != nil {
			return err
		}
		jobs = append(jobs, j)
	}
	seedPause := errors.New("fixture leaves durable plan unresolved")
	for index, j := range jobs {
		if index == 0 {
			continue
		}
		snap := j.Row.Snapshot
		p := &ownedScanProgress{session: s, task: j.Task, contract: scheduledContract(j), owner: snap.Owner, epoch: snap.Epoch}
		read, apply := databaseScanIO(s, rangeQuery, []any{j.Lower, j.Upper}, scheduledEffects)
		r := &reconciler{contract: p.contract, read: read, apply: apply}
		if index == 3 {
			r.progress = &durableScanProgress{p}
			done := false
			for turn := 0; turn < 40; turn++ {
				pos, err := p.load(ctx)
				if err != nil {
					return err
				}
				if pos.Pass == 2 {
					done = true
					break
				}
				if _, err := r.step(ctx, nil); err != nil {
					return err
				}
			}
			if !done {
				return errors.New("seeded completed task exceeded budget")
			}
			continue
		}
		progress := &resolvingScanProgress{ownedScanProgress: p}
		progress.attemptSave = func(ctx context.Context, old, next scanPosition) error {
			id, err := gocql.RandomUUID()
			if err != nil {
				return err
			}
			plan := durablePlan{Version: 1, Task: j.Task, ID: id.String(), Transition: checkpointTransition(p, old, next)}
			if err := stagePlan(ctx, s, plan); err != nil {
				return err
			}
			if index == 2 {
				if err := commitPlan(ctx, s, plan); err != nil {
					return err
				}
			}
			return seedPause
		}
		r.progress = progress
		if _, err := r.step(ctx, nil); !errors.Is(err, seedPause) {
			return fmt.Errorf("seeded unresolved plan missing: %v", err)
		}
	}
	finishedBefore, err := readPlanRow(ctx, s, jobs[3].Task)
	if err != nil {
		return err
	}
	cmd, err := schedulerCommand(ctx, "scheduler-crash", group)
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
	if err := waitSignal(ctx, schedulerRoot+"/ready"); err != nil {
		return err
	}
	if err := cmd.Process.Kill(); err != nil {
		return err
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		return fmt.Errorf("scheduler did not die from SIGKILL: %v", err)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		return errors.New("scheduler exit not SIGKILL")
	}
	body, err := os.ReadFile(schedulerRoot + "/ready")
	if err != nil {
		return err
	}
	var first schedulerResult
	if err := json.Unmarshal(body, &first); err != nil {
		return err
	}
	if first.Discovered != 4 || first.PendingRecovered != 1 || first.CompletedRecovered != 1 || first.Pages != 1 {
		return errors.New("scheduler did not discover and recover mixed job states")
	}
	run := func() (schedulerResult, error) {
		cmd, err := schedulerCommand(ctx, "scheduler-resume", group)
		if err != nil {
			return schedulerResult{}, err
		}
		output, err := cmd.Output()
		if err != nil {
			return schedulerResult{}, fmt.Errorf("scheduler replacement failed: %w", err)
		}
		var result schedulerResult
		err = json.Unmarshal(output, &result)
		return result, err
	}
	resumed, err := run()
	if err != nil {
		return err
	}
	if resumed.Discovered != 4 || resumed.Finished != 4 || resumed.Pages == 0 {
		return errors.New("fresh scheduler did not resume discovered jobs")
	}
	final := map[int]ownedSnapshot{}
	for _, j := range jobs {
		row, err := readPlanRow(ctx, s, j.Task)
		if err != nil {
			return err
		}
		if row.Snapshot.Position.Pass != j.Target || anyPlan(row) {
			return errors.New("job unfinished or unresolved plan retained")
		}
		final[j.Task] = row.Snapshot
	}
	if !sameOwnedSnapshot(finishedBefore.Snapshot, final[jobs[3].Task]) {
		return errors.New("scheduler restarted an already-finished job")
	}
	noop, err := run()
	if err != nil {
		return err
	}
	if noop.Discovered != 4 || noop.Finished != 4 || noop.Pages != 0 || noop.NewEffects != 0 {
		return errors.New("completed campaign was restarted")
	}
	for _, j := range jobs {
		row, err := readPlanRow(ctx, s, j.Task)
		if err != nil {
			return err
		}
		if !sameOwnedSnapshot(final[j.Task], row.Snapshot) || anyPlan(row) {
			return errors.New("no-op scheduler changed completed progress")
		}
	}
	iter := s.Query("SELECT scope,operation,value FROM " + scheduledEffects).WithContext(ctx).Iter()
	var item scanRow
	count := 0
	for iter.Scan(&item.Scope, &item.Operation, &item.Value) {
		count++
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if count != 37 {
		return fmt.Errorf("scheduler expected 37 receipts, got %d", count)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"result": "PASS", "random_job_ids_discovered": 4, "scheduler_killed_with_sigkill": true, "replacement_received_only_group_id": true, "first_process": first, "resumed_process": resumed, "finished_campaign_restart": noop, "already_finished_job_unchanged": true, "final_receipts": count, "scope": "immutable fixture campaign metadata; explicit replacement startup, not autonomous failure detection"})
}
