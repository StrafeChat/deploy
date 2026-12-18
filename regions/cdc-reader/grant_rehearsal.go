package main

import (
	"bytes"
	"context"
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

const grantRoot = "/tmp/strafe-grant-scheduler"

type grantChildResult struct {
	Scheduler schedulerResult `json:"scheduler"`
	Refused   bool            `json:"refused"`
	Task      int             `json:"task"`
}

func grantSchedulerChild(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	group, role, round := os.Getenv("REGIONAL_JOB_GROUP"), os.Getenv("REGIONAL_GRANT_ROLE"), os.Getenv("REGIONAL_GRANT_ROUND")
	mode := os.Getenv("REGIONAL_RANGE_FAULT")
	if role != "a" && role != "b" {
		return errors.New("invalid grant child role")
	}
	if round != "1" && round != "2" && round != "3" && round != "4" && round != "final" {
		return errors.New("invalid grant child round")
	}
	prefix := grantRoot + "/" + round + "-" + role
	selected := 0
	claim := func(ctx context.Context, s *gocql.Session, j scheduledJob, owner string) (*ownedScanProgress, error) {
		selected = j.Task
		if round == "1" && mode == "grant-crash" {
			if err := os.WriteFile(prefix+"-observed", []byte("selected canonical job"), 0600); err != nil {
				return nil, err
			}
			if err := waitSignal(ctx, grantRoot+"/race-go"); err != nil {
				return nil, err
			}
		}
		return claimGrantedTask(ctx, s, j, owner)
	}
	var hook func(schedulerResult) error
	if mode == "grant-crash" {
		hook = func(result schedulerResult) error {
			body, err := json.Marshal(grantChildResult{Scheduler: result, Task: selected})
			if err != nil {
				return err
			}
			if err := os.WriteFile(prefix+"-ready", body, 0600); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}
	result, err := runScheduledGroupWithClaim(ctx, s, group, hook, claim)
	refused := errors.Is(err, errTakeoverNotAuthorized) || errors.Is(err, errScanOwner)
	if err != nil && !refused {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(grantChildResult{Scheduler: result, Refused: refused, Task: selected})
}
func grantCommand(ctx context.Context, mode, group, round, role string) (*exec.Cmd, error) {
	cmd, err := schedulerCommand(ctx, mode, group)
	if err != nil {
		return nil, err
	}
	filtered := cmd.Env[:0]
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "REGIONAL_GRANT_ROLE=") || strings.HasPrefix(entry, "REGIONAL_GRANT_ROUND=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	cmd.Env = append(filtered, "REGIONAL_GRANT_ROLE="+role, "REGIONAL_GRANT_ROUND="+round)
	return cmd, nil
}
func killGrantChild(cmd *exec.Cmd) error {
	if err := cmd.Process.Kill(); err != nil {
		return err
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		return fmt.Errorf("grant child not killed: %v", err)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		return errors.New("grant child exit not SIGKILL")
	}
	return nil
}
func grantRehearsal(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 150*time.Second)
	defer cancel()
	if err := os.Mkdir(grantRoot, 0700); err != nil {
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
	jobs := []scheduledJob{}
	for i, b := range fixtureRanges() {
		j := scheduledJob{Task: 108 + i, Version: 1, Group: group, Source: source.String(), Lower: b.Lower, Upper: b.Upper, Target: 2}
		applied, err := s.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch,job_group,job_version,job_lower,job_upper,job_source,job_target) VALUES (?,0,0,?,?,'unassigned',1,?,?,?,?,?,?) IF NOT EXISTS", j.Task, []byte{}, scheduledContract(j), group, j.Version, j.Lower, j.Upper, j.Source, j.Target).WithContext(ctx).MapScanCAS(map[string]any{})
		if err != nil {
			return err
		}
		if !applied {
			return errors.New("grant fixture task exists")
		}
		j, err = readScheduledJob(ctx, s, j.Task)
		if err != nil {
			return err
		}
		// No worker has started, so these initial grants have a known quiescent owner.
		if err := issueTakeoverGrant(ctx, s, j); err != nil {
			return err
		}
		j, err = readScheduledJob(ctx, s, j.Task)
		if err != nil {
			return err
		}
		jobs = append(jobs, j)
	}
	children := []*exec.Cmd{}
	defer func() {
		for _, cmd := range children {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}
	}()
	outputs := make([]bytes.Buffer, 2)
	for i, role := range []string{"a", "b"} {
		cmd, err := grantCommand(ctx, "grant-crash", group, "1", role)
		if err != nil {
			return err
		}
		cmd.Stdout = &outputs[i]
		if err := cmd.Start(); err != nil {
			return err
		}
		children = append(children, cmd)
	}
	for _, role := range []string{"a", "b"} {
		if err := waitSignal(ctx, grantRoot+"/1-"+role+"-observed"); err != nil {
			return err
		}
	}
	if err := os.WriteFile(grantRoot+"/race-go", []byte("compete for one observed grant"), 0600); err != nil {
		return err
	}
	winner := -1
	// Exactly one contender can reach its post-page barrier. The other must exit
	// refused. This is a controlled same-job startup race, not global leadership.
	for winner < 0 {
		for i, role := range []string{"a", "b"} {
			if _, err := os.Stat(grantRoot + "/1-" + role + "-ready"); err == nil {
				winner = i
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if winner < 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	loser := 1 - winner
	if err := children[loser].Wait(); err != nil {
		return err
	}
	var denied grantChildResult
	if err := json.Unmarshal(outputs[loser].Bytes(), &denied); err != nil {
		return err
	}
	if !denied.Refused || denied.Scheduler.Pages != 0 {
		return errors.New("startup contender did work without winning grant")
	}
	if err := killGrantChild(children[winner]); err != nil {
		return err
	}
	rounds := []grantChildResult{}
	firstRole := []string{"a", "b"}[winner]
	readBarrier := func(round, role string) error {
		body, err := os.ReadFile(grantRoot + "/" + round + "-" + role + "-ready")
		if err != nil {
			return err
		}
		var result grantChildResult
		if err := json.Unmarshal(body, &result); err != nil {
			return err
		}
		if result.Scheduler.Pages != 1 || result.Refused {
			return errors.New("crashed scheduler did not commit exactly one page")
		}
		rounds = append(rounds, result)
		return nil
	}
	if err := readBarrier("1", firstRole); err != nil {
		return err
	}
	for _, round := range []string{"2", "3", "4"} {
		cmd, err := grantCommand(ctx, "grant-crash", group, round, "a")
		if err != nil {
			return err
		}
		cmd.Stdout = os.Stderr
		if err := cmd.Start(); err != nil {
			return err
		}
		children = append(children, cmd)
		if err := waitSignal(ctx, grantRoot+"/"+round+"-a-ready"); err != nil {
			return err
		}
		if err := killGrantChild(cmd); err != nil {
			return err
		}
		if err := readBarrier(round, "a"); err != nil {
			return err
		}
	}
	seen := map[int]bool{}
	for _, result := range rounds {
		if seen[result.Task] {
			return errors.New("repeated crashes starved an unclaimed range")
		}
		seen[result.Task] = true
	}
	saved := map[int]durablePlanRow{}
	for _, j := range jobs {
		row, err := readPlanRow(ctx, s, j.Task)
		if err != nil {
			return err
		}
		if hasGrant(row) || anyPlan(row) || row.Snapshot.Epoch != 2 || row.Snapshot.Position.Revision != 2 {
			return errors.New("grant was not consumed once or page progress was lost")
		}
		saved[j.Task] = row
	}
	// A stale observed grant must not steal the now-owned task, even after restart.
	if _, err := claimGrantedTask(ctx, s, jobs[0], "unauthorized-restart"); !errors.Is(err, errScanOwner) {
		return fmt.Errorf("consumed grant replay not fenced: %v", err)
	}
	run := func() (grantChildResult, error) {
		cmd, err := grantCommand(ctx, "grant-resume", group, "final", "a")
		if err != nil {
			return grantChildResult{}, err
		}
		output, err := cmd.Output()
		if err != nil {
			return grantChildResult{}, err
		}
		var result grantChildResult
		err = json.Unmarshal(output, &result)
		return result, err
	}
	restart, err := run()
	if err != nil {
		return err
	}
	if !restart.Refused || restart.Scheduler.Pages != 0 {
		return errors.New("fresh startup stole work without new grant")
	}
	for _, j := range jobs {
		current, err := readPlanRow(ctx, s, j.Task)
		if err != nil {
			return err
		}
		if !samePlanRow(saved[j.Task], current) {
			return errors.New("unauthorized restart changed canonical task")
		}
		j, err = readScheduledJob(ctx, s, j.Task)
		if err != nil {
			return err
		}
		// All four old worker processes were joined after SIGKILL; grant renewal is
		// explicit here, never a consequence of a missed heartbeat or timeout.
		if err := issueTakeoverGrant(ctx, s, j); err != nil {
			return err
		}
	}
	resumed, err := run()
	if err != nil {
		return err
	}
	if resumed.Refused || resumed.Scheduler.Finished != 4 || resumed.Scheduler.Pages == 0 {
		return errors.New("freshly authorized scheduler did not finish")
	}
	final := map[int]durablePlanRow{}
	for _, j := range jobs {
		j, err = readScheduledJob(ctx, s, j.Task)
		if err != nil {
			return err
		}
		if anyPlan(j.Row) || hasGrant(j.Row) || j.Row.Snapshot.Position.Pass != 2 || j.Row.Snapshot.Epoch != 3 {
			return errors.New("authorized task did not finish exactly")
		}
		if !errors.Is(issueTakeoverGrant(ctx, s, j), errTakeoverNotAuthorized) {
			return errors.New("finished task accepted takeover grant")
		}
		final[j.Task] = j.Row
	}
	noop, err := run()
	if err != nil {
		return err
	}
	if noop.Refused || noop.Scheduler.Pages != 0 || noop.Scheduler.Finished != 4 {
		return errors.New("completed granted campaign restarted")
	}
	for _, j := range jobs {
		row, err := readPlanRow(ctx, s, j.Task)
		if err != nil {
			return err
		}
		if !samePlanRow(final[j.Task], row) {
			return errors.New("completed campaign changed state")
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"result": "PASS", "same_job_competing_start_has_one_winner": true, "losing_start_pages": denied.Scheduler.Pages,
		"owned_scheduler_sigkills": 4, "crash_rounds": rounds, "distinct_ranges_served_before_reclaim": len(seen),
		"consumed_grant_replay_fenced": true, "ungranted_restart_refused_without_progress": true,
		"renewal_only_after_old_processes_killed_and_joined": true, "authorized_resume": resumed.Scheduler,
		"completed_restart": noop.Scheduler, "finished_jobs_refuse_new_grants": true,
		"scope": "per-task one-use operator grants; controlled same-job competition and four acknowledged-page crashes; no autonomous failure detection, global leader or arbitrary-crash fairness certification",
	})
}
