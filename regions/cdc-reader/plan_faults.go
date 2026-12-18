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
	"time"

	"github.com/gocql/gocql"
)

const planFaultRoot = "/tmp/strafe-plan-faults"
const planFaultContract = "plan-fault-v1|ownership-only|protocol=4"

type planRaceResult struct {
	Won    bool `json:"won"`
	Fenced bool `json:"fenced"`
}

func samePlanRow(a, b durablePlanRow) bool {
	return sameOwnedSnapshot(a.Snapshot, b.Snapshot) && a.PendingID == b.PendingID && a.CompletedID == b.CompletedID && bytes.Equal(a.Pending, b.Pending) && bytes.Equal(a.Completed, b.Completed) && a.GrantID == b.GrantID && bytes.Equal(a.Grant, b.Grant)
}
func seedPlanFaultTask(ctx context.Context, s *gocql.Session, task int) (durablePlanRow, error) {
	applied, err := s.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch) VALUES (?,0,0,?,?,'initial-worker',1) IF NOT EXISTS", task, []byte{}, planFaultContract).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return durablePlanRow{}, err
	}
	if !applied {
		return durablePlanRow{}, errors.New("plan fault task already exists")
	}
	return readPlanRow(ctx, s, task)
}

// Each contender opens its own session in main. Barriers ensure both have read
// the same canonical state before either submits its one conditional operation.
func planRaceChild(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	phase, role := os.Getenv("REGIONAL_PLAN_PHASE"), os.Getenv("REGIONAL_PLAN_ROLE")
	if (phase != "stage" && phase != "commit" && phase != "retire" && phase != "recover") || (role != "a" && role != "b") {
		return errors.New("invalid plan race child")
	}
	row, err := readPlanRow(ctx, s, 107)
	if err != nil {
		return err
	}
	var p durablePlan
	switch phase {
	case "stage":
		if anyPlan(row) {
			return errors.New("stage race needs empty plan slots")
		}
		p, err = newHandoffPlan(107, row.Snapshot, "contender-"+role)
	default:
		var pending bool
		p, pending, err = storedPlan(row, 107, planFaultContract)
		if err == nil && pending != (phase == "commit" || phase == "recover") {
			return errors.New("race plan in wrong slot")
		}
	}
	if err != nil {
		return err
	}
	prefix := planFaultRoot + "/" + phase
	if err := os.WriteFile(prefix+"-"+role+"-ready", []byte("canonical state read"), 0600); err != nil {
		return err
	}
	if err := waitSignal(ctx, prefix+"-go"); err != nil {
		return err
	}
	switch phase {
	case "stage":
		err = stagePlan(ctx, s, p)
	case "commit":
		err = commitPlan(ctx, s, p)
	case "retire":
		err = retirePlan(ctx, s, p)
	case "recover":
		_, _, err = recoverObservedPlan(ctx, s, 107, planFaultContract, row)
	}
	if err != nil && !errors.Is(err, errScanOwner) {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(planRaceResult{Won: err == nil, Fenced: errors.Is(err, errScanOwner)})
}
func runPlanRace(ctx context.Context, phase string) ([]planRaceResult, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	commands := make([]*exec.Cmd, 0, 2)
	outputs := make([]bytes.Buffer, 2)
	defer func() {
		for _, cmd := range commands {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}
	}()
	for i, role := range []string{"a", "b"} {
		cmd := exec.CommandContext(ctx, executable)
		for _, entry := range os.Environ() {
			if strings.HasPrefix(entry, "REGIONAL_RANGE_FAULT=") || strings.HasPrefix(entry, "REGIONAL_PLAN_PHASE=") || strings.HasPrefix(entry, "REGIONAL_PLAN_ROLE=") {
				continue
			}
			cmd.Env = append(cmd.Env, entry)
		}
		cmd.Env = append(cmd.Env, "REGIONAL_RANGE_FAULT=plan-race-child", "REGIONAL_PLAN_PHASE="+phase, "REGIONAL_PLAN_ROLE="+role)
		cmd.Stdout = &outputs[i]
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		commands = append(commands, cmd)
	}
	for _, role := range []string{"a", "b"} {
		if err := waitSignal(ctx, planFaultRoot+"/"+phase+"-"+role+"-ready"); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(planFaultRoot+"/"+phase+"-go", []byte("submit exact conditional operation"), 0600); err != nil {
		return nil, err
	}
	results := make([]planRaceResult, 2)
	wins, fenced := 0, 0
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			return nil, fmt.Errorf("%s contender: %w", phase, err)
		}
		if err := json.Unmarshal(outputs[i].Bytes(), &results[i]); err != nil {
			return nil, err
		}
		if results[i].Won {
			wins++
		}
		if results[i].Fenced {
			fenced++
		}
	}
	if wins != 1 || fenced != 1 {
		return nil, fmt.Errorf("%s race: winners=%d fenced=%d", phase, wins, fenced)
	}
	return results, nil
}

func planFaultRehearsal(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 240*time.Second)
	defer cancel()
	if err := os.Mkdir(planFaultRoot, 0700); err != nil {
		return err
	}
	raceBefore, err := seedPlanFaultTask(ctx, s, 107)
	if err != nil {
		return err
	}
	races := map[string][]planRaceResult{}
	var winner durablePlan
	for _, phase := range []string{"stage", "commit", "retire"} {
		results, err := runPlanRace(ctx, phase)
		if err != nil {
			return err
		}
		races[phase] = results
		row, err := readPlanRow(ctx, s, 107)
		if err != nil {
			return err
		}
		switch phase {
		case "stage":
			var pending bool
			winner, pending, err = storedPlan(row, 107, planFaultContract)
			if err != nil {
				return err
			}
			if !pending || !sameOwnedSnapshot(row.Snapshot, raceBefore.Snapshot) {
				return errors.New("stage race changed progress or lost winning plan")
			}
		case "commit":
			p, pending, err := storedPlan(row, 107, planFaultContract)
			if err != nil {
				return err
			}
			if pending || p.ID != winner.ID || !sameOwnedSnapshot(row.Snapshot, winner.Transition.After) {
				return errors.New("commit race changed plan or advanced twice")
			}
		case "retire":
			if anyPlan(row) || !sameOwnedSnapshot(row.Snapshot, winner.Transition.After) {
				return errors.New("retirement race lost progress or retained plan")
			}
		}
	}
	// Both processes now run the entire recovery path from the same pending row.
	recoveryPlan, err := newHandoffPlan(107, winner.Transition.After, "whole-recovery-winner")
	if err != nil {
		return err
	}
	if err := stagePlan(ctx, s, recoveryPlan); err != nil {
		return err
	}
	races["recover"], err = runPlanRace(ctx, "recover")
	if err != nil {
		return err
	}
	recoveryRow, err := readPlanRow(ctx, s, 107)
	if err != nil {
		return err
	}
	if anyPlan(recoveryRow) || !sameOwnedSnapshot(recoveryRow.Snapshot, recoveryPlan.Transition.After) {
		return errors.New("competing recovery advanced twice or retained plan")
	}
	// A timed-out caller must stop even when a real write has already succeeded.
	// This adapter injection models a lost reply, not an actual wire/Paxos fault.
	adapterBefore, err := readPlanRow(ctx, s, 107)
	if err != nil {
		return err
	}
	adapterPlan, err := newHandoffPlan(107, adapterBefore.Snapshot, "after-stage-reply-loss")
	if err != nil {
		return err
	}
	suppressReply := func(attempt func() error) error {
		if err := attempt(); err != nil {
			return err
		}
		return gocql.ErrTimeoutNoResponse
	}
	if err := suppressReply(func() error { return stagePlan(ctx, s, adapterPlan) }); !errors.Is(err, gocql.ErrTimeoutNoResponse) {
		return fmt.Errorf("stage reply suppression failed: %v", err)
	}
	recovered, pending, err := recoverPlan(ctx, s, 107, planFaultContract)
	if err != nil {
		return err
	}
	if !pending || recovered.ID != adapterPlan.ID {
		return errors.New("lost stage reply did not retain exact recoverable plan")
	}
	retirementPlan, err := newHandoffPlan(107, adapterPlan.Transition.After, "after-retire-reply-loss")
	if err != nil {
		return err
	}
	if err := stagePlan(ctx, s, retirementPlan); err != nil {
		return err
	}
	if err := commitPlan(ctx, s, retirementPlan); err != nil {
		return err
	}
	if err := suppressReply(func() error { return retirePlan(ctx, s, retirementPlan) }); !errors.Is(err, gocql.ErrTimeoutNoResponse) {
		return fmt.Errorf("retirement reply suppression failed: %v", err)
	}
	retired, err := readPlanRow(ctx, s, 107)
	if err != nil {
		return err
	}
	if anyPlan(retired) || !sameOwnedSnapshot(retired.Snapshot, retirementPlan.Transition.After) {
		return errors.New("lost retirement reply obscured canonical progress")
	}
	if !errors.Is(stagePlan(ctx, s, retirementPlan), errScanOwner) || !errors.Is(commitPlan(ctx, s, retirementPlan), errScanOwner) || !errors.Is(retirePlan(ctx, s, retirementPlan), errScanOwner) {
		return errors.New("stale retired plan replay was accepted")
	}

	// Distinct rows isolate unavailable staging from unavailable retirement.
	stageBefore, err := seedPlanFaultTask(ctx, s, 105)
	if err != nil {
		return err
	}
	stage, err := newHandoffPlan(105, stageBefore.Snapshot, "after-stage-outage")
	if err != nil {
		return err
	}
	retireBefore, err := seedPlanFaultTask(ctx, s, 106)
	if err != nil {
		return err
	}
	retirement, err := newHandoffPlan(106, retireBefore.Snapshot, "after-retire-outage")
	if err != nil {
		return err
	}
	if err := stagePlan(ctx, s, retirement); err != nil {
		return err
	}
	if err := commitPlan(ctx, s, retirement); err != nil {
		return err
	}
	completedBefore, err := readPlanRow(ctx, s, 106)
	if err != nil {
		return err
	}
	grantProbe, err := prepareGrantOutage(ctx, s)
	if err != nil {
		return err
	}
	if err := os.WriteFile(planFaultRoot+"/quorum-ready", []byte("stage empty; retirement completion durable"), 0600); err != nil {
		return err
	}
	if err := waitSignal(ctx, planFaultRoot+"/quorum-down"); err != nil {
		return err
	}
	for _, attempt := range []struct {
		name string
		run  func() error
	}{
		{"stage", func() error { return stagePlan(ctx, s, stage) }},
		{"retire", func() error { return retirePlan(ctx, s, retirement) }},
		{"SERIAL resolution", func() error { _, err := readPlanRow(ctx, s, 106); return err }},
	} {
		if err := attempt.run(); !availabilityError(err) {
			return fmt.Errorf("%s without quorum: expected availability error, got %v", attempt.name, err)
		}
	}
	if err := grantProbe.refuse(ctx, s); err != nil {
		return err
	}
	if err := os.WriteFile(planFaultRoot+"/quorum-checked", []byte("stage/retire/SERIAL unavailable"), 0600); err != nil {
		return err
	}
	if err := waitSignal(ctx, planFaultRoot+"/quorum-restored"); err != nil {
		return err
	}
	stageAfter, err := readPlanRow(ctx, s, 105)
	if err != nil {
		return err
	}
	completedAfter, err := readPlanRow(ctx, s, 106)
	if err != nil {
		return err
	}
	// Observe authoritative state after restoration; never infer rollback from an error.
	if !samePlanRow(stageBefore, stageAfter) || !samePlanRow(completedBefore, completedAfter) {
		return errors.New("restored plan slots or progress differ from pre-outage state")
	}
	if err := stagePlan(ctx, s, stage); err != nil {
		return err
	}
	if _, _, err := recoverPlan(ctx, s, 105, planFaultContract); err != nil {
		return err
	}
	if _, pending, err := recoverPlan(ctx, s, 106, planFaultContract); err != nil || pending {
		return fmt.Errorf("retained completion recovery failed: pending=%t error=%v", pending, err)
	}
	for _, p := range []durablePlan{stage, retirement} {
		row, err := readPlanRow(ctx, s, p.Task)
		if err != nil {
			return err
		}
		if anyPlan(row) || !sameOwnedSnapshot(row.Snapshot, p.Transition.After) {
			return errors.New("post-outage recovery lost exact progress")
		}
	}
	if err := grantProbe.restore(ctx, s); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"result": "PASS",
		"grant_issue_and_consume_refused_without_quorum":       true,
		"restored_grant_authority_unchanged_then_claimed_once": true,
		"independent_process_races":                            races, "race_progress_advanced_once": true,
		"stage_reply_suppressed_then_exact_plan_recovered": true, "retire_reply_suppressed_then_empty_slots_and_exact_progress_observed": true, "retired_plan_replay_fenced": true,
		"stage_refused_without_quorum": true, "retire_refused_without_quorum": true, "serial_resolution_refused_without_quorum": true,
		"restored_progress_and_plan_slots_unchanged": true, "post_outage_recovery_exact_and_slots_empty": true,
		"scope": "single conditional-operation races, adapter-suppressed replies, actual quorum unavailability; no autonomous takeover or wire/Paxos interruption certification",
	})
}
