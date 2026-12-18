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
	"time"

	"github.com/gocql/gocql"
)

const grantFaultRoot = "/tmp/strafe-grant-faults"

func seedGrantFaultJob(ctx context.Context, s *gocql.Session, task int) (scheduledJob, error) {
	id, err := gocql.RandomUUID()
	if err != nil {
		return scheduledJob{}, err
	}
	var source gocql.UUID
	if err := s.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&source); err != nil {
		return scheduledJob{}, err
	}
	j := scheduledJob{Task: task, Version: 1, Group: id.String(), Source: source.String(), Lower: math.MinInt64, Upper: math.MaxInt64, Target: 2}
	applied, err := s.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch,job_group,job_version,job_lower,job_upper,job_source,job_target) VALUES (?,0,0,?,?,'unassigned',1,?,?,?,?,?,?) IF NOT EXISTS", task, []byte{}, scheduledContract(j), j.Group, j.Version, j.Lower, j.Upper, j.Source, j.Target).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return j, err
	}
	if !applied {
		return j, errors.New("grant fault task already exists")
	}
	return readScheduledJob(ctx, s, task)
}
func grantFaultTask() (int, error) {
	task, err := strconv.Atoi(os.Getenv("REGIONAL_GRANT_FAULT_TASK"))
	if err != nil || task < 112 || task > 114 {
		return 0, errors.New("invalid grant fault child task")
	}
	return task, nil
}

type grantRecoveryResult struct {
	Task                   int   `json:"task"`
	FromUnconsumedGrant    bool  `json:"from_unconsumed_grant"`
	FromPendingPlan        bool  `json:"from_pending_plan"`
	FreshAuthorityRequired bool  `json:"fresh_authority_required_after_dead_claimant"`
	SlotsEmpty             bool  `json:"plan_and_grant_slots_empty"`
	Epoch                  int64 `json:"owner_epoch"`
}

func grantFaultChild(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	task, err := grantFaultTask()
	if err != nil {
		return err
	}
	j, err := readScheduledJob(ctx, s, task)
	if err != nil {
		return err
	}
	var source gocql.UUID
	if err := s.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&source); err != nil {
		return err
	}
	if err := validateScheduledGroup([]scheduledJob{j}, j.Group, source.String()); err != nil {
		return err
	}
	mode := os.Getenv("REGIONAL_RANGE_FAULT")
	if mode != "grant-fault-recover" {
		switch mode {
		case "grant-fault-issue":
			err = issueTakeoverGrant(ctx, s, j)
		case "grant-fault-consume":
			id, e := gocql.RandomUUID()
			if e != nil {
				return e
			}
			_, err = stageGrantedHandoff(ctx, s, j, id.String())
		default:
			return errors.New("unknown grant fault mode")
		}
		if err != nil {
			return err
		}
		// No grant, owner, cursor or plan is exported through the barrier file.
		if err := os.WriteFile(fmt.Sprintf("%s/%d-ready", grantFaultRoot, task), []byte("conditional write acknowledged"), 0600); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	result := grantRecoveryResult{Task: task}
	if hasGrant(j.Row) {
		if task != 112 {
			return errors.New("consumed fault task unexpectedly retained grant")
		}
		id, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		p, err := claimGrantedTask(ctx, s, j, id.String())
		if err != nil {
			return err
		}
		if p.epoch != 2 {
			return errors.New("unconsumed grant advanced more than once")
		}
		result.FromUnconsumedGrant = true
	} else {
		if task == 112 {
			return errors.New("issuer crash lost unconsumed grant")
		}
		stored, pending, err := storedPlan(j.Row, task, scheduledContract(j))
		if err != nil {
			return err
		}
		if !pending {
			return errors.New("consumer crash did not leave pending plan")
		}
		recovered, wasPending, err := recoverPlan(ctx, s, task, scheduledContract(j))
		if err != nil {
			return err
		}
		if !wasPending || recovered.ID != stored.ID {
			return errors.New("recovery did not apply exact consumed-grant plan")
		}
		after, err := readScheduledJob(ctx, s, task)
		if err != nil {
			return err
		}
		id, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		if _, err := claimGrantedTask(ctx, s, after, id.String()); !errors.Is(err, errTakeoverNotAuthorized) {
			return fmt.Errorf("recovery adopted dead claimant without authority: %v", err)
		}
		unchanged, err := readPlanRow(ctx, s, task)
		if err != nil {
			return err
		}
		if !samePlanRow(after.Row, unchanged) || !sameOwnedSnapshot(unchanged.Snapshot, stored.Transition.After) {
			return errors.New("unauthorized adoption changed progress")
		}
		result.FromPendingPlan = true
		result.FreshAuthorityRequired = true
	}
	final, err := readPlanRow(ctx, s, task)
	if err != nil {
		return err
	}
	if hasGrant(final) || anyPlan(final) || final.Snapshot.Epoch != 2 || final.Snapshot.Position.Revision != 1 || final.Snapshot.Position.Pass != 0 || len(final.Snapshot.Position.State) != 0 {
		return errors.New("grant recovery changed source progress or retained authority")
	}
	result.SlotsEmpty = true
	result.Epoch = final.Snapshot.Epoch
	return json.NewEncoder(os.Stdout).Encode(result)
}
func grantFaultCommand(ctx context.Context, mode string, task int) (*exec.Cmd, error) {
	cmd, err := schedulerCommand(ctx, mode, "")
	if err != nil {
		return nil, err
	}
	filtered := cmd.Env[:0]
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "REGIONAL_GRANT_FAULT_TASK=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	cmd.Env = append(filtered, fmt.Sprintf("REGIONAL_GRANT_FAULT_TASK=%d", task))
	return cmd, nil
}
func freshGrantRecovery(ctx context.Context, task int) (grantRecoveryResult, error) {
	cmd, err := grantFaultCommand(ctx, "grant-fault-recover", task)
	if err != nil {
		return grantRecoveryResult{}, err
	}
	body, err := cmd.Output()
	if err != nil {
		return grantRecoveryResult{}, err
	}
	var result grantRecoveryResult
	err = json.Unmarshal(body, &result)
	return result, err
}
func grantFaultRehearsal(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 150*time.Second)
	defer cancel()
	if err := os.Mkdir(grantFaultRoot, 0700); err != nil {
		return err
	}
	recoveries := []grantRecoveryResult{}
	for _, task := range []int{112, 113} {
		j, err := seedGrantFaultJob(ctx, s, task)
		if err != nil {
			return err
		}
		mode := "grant-fault-issue"
		if task == 113 {
			// The initial owner never ran; this grant is explicitly authorized by fixture setup.
			if err := issueTakeoverGrant(ctx, s, j); err != nil {
				return err
			}
			mode = "grant-fault-consume"
		}
		cmd, err := grantFaultCommand(ctx, mode, task)
		if err != nil {
			return err
		}
		cmd.Stdout = os.Stderr
		if err := cmd.Start(); err != nil {
			return err
		}
		if err := func() error {
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			if err := waitSignal(ctx, fmt.Sprintf("%s/%d-ready", grantFaultRoot, task)); err != nil {
				return err
			}
			return killGrantChild(cmd)
		}(); err != nil {
			return err
		}
		result, err := freshGrantRecovery(ctx, task)
		if err != nil {
			return err
		}
		recoveries = append(recoveries, result)
	}
	// Already-cancelled requests exercise the actual issue/consume functions.
	// Canonical state is reread rather than inferring rollback from cancellation.
	j, err := seedGrantFaultJob(ctx, s, 114)
	if err != nil {
		return err
	}
	before := j.Row
	cancelled, cancelAttempt := context.WithCancel(ctx)
	cancelAttempt()
	if err := issueTakeoverGrant(cancelled, s, j); !errors.Is(err, context.Canceled) {
		return fmt.Errorf("cancelled grant issue: %v", err)
	}
	unchanged, err := readPlanRow(ctx, s, 114)
	if err != nil {
		return err
	}
	if !samePlanRow(before, unchanged) {
		return errors.New("cancelled issue attempt changed authority")
	}
	suppressReply := func(attempt func() error) error {
		if err := attempt(); err != nil {
			return err
		}
		return gocql.ErrTimeoutNoResponse
	}
	if err := suppressReply(func() error { return issueTakeoverGrant(ctx, s, j) }); !errors.Is(err, gocql.ErrTimeoutNoResponse) {
		return fmt.Errorf("issue reply suppression failed: %v", err)
	}
	// A stale creator cannot replace the now-durable grant with a fresh random id.
	if err := issueTakeoverGrant(ctx, s, j); !errors.Is(err, errScanOwner) {
		return fmt.Errorf("uncertain issuer replaced grant: %v", err)
	}
	granted, err := readScheduledJob(ctx, s, 114)
	if err != nil {
		return err
	}
	if _, err := observedGrant(granted); err != nil {
		return err
	}
	if !sameOwnedSnapshot(before.Snapshot, granted.Row.Snapshot) {
		return errors.New("grant issuance changed owner or cursor")
	}
	if _, err := stageGrantedHandoff(cancelled, s, granted, "cancelled-consumer"); !errors.Is(err, context.Canceled) {
		return fmt.Errorf("cancelled grant consumption: %v", err)
	}
	unchanged, err = readPlanRow(ctx, s, 114)
	if err != nil {
		return err
	}
	if !samePlanRow(granted.Row, unchanged) {
		return errors.New("cancelled consumption attempt changed authority")
	}
	identity, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	if err := suppressReply(func() error { _, err := stageGrantedHandoff(ctx, s, granted, identity.String()); return err }); !errors.Is(err, gocql.ErrTimeoutNoResponse) {
		return fmt.Errorf("consume reply suppression failed: %v", err)
	}
	if _, err := stageGrantedHandoff(ctx, s, granted, "stale-second-consumer"); !errors.Is(err, errScanOwner) {
		return fmt.Errorf("uncertain consumer reused grant: %v", err)
	}
	result, err := freshGrantRecovery(ctx, 114)
	if err != nil {
		return err
	}
	recoveries = append(recoveries, result)
	// Both consumer identities are dead (113's process was killed, 114 never ran a
	// worker); recovery itself never adopted them. Renewal is a separate explicit act.
	for _, task := range []int{113, 114} {
		job, err := readScheduledJob(ctx, s, task)
		if err != nil {
			return err
		}
		if err := issueTakeoverGrant(ctx, s, job); err != nil {
			return err
		}
		job, err = readScheduledJob(ctx, s, task)
		if err != nil {
			return err
		}
		id, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		p, err := claimGrantedTask(ctx, s, job, id.String())
		if err != nil {
			return err
		}
		row, err := readPlanRow(ctx, s, task)
		if err != nil {
			return err
		}
		if p.epoch != 3 || row.Snapshot.Position.Revision != 2 || hasGrant(row) || anyPlan(row) {
			return errors.New("explicit post-recovery renewal did not advance once")
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"result": "PASS", "owned_issuer_and_consumer_sigkills": 2, "fresh_recovery_processes": 3, "recoveries": recoveries,
		"children_received_only_task_ids": true, "cancelled_issue_and_consume_preserve_authority": true,
		"issue_and_consume_acknowledgements_suppressed": true, "uncertain_issuer_cannot_replace_grant": true, "uncertain_consumer_cannot_reuse_grant": true,
		"recovering_dead_claim_does_not_authorize_adoption": true, "explicit_renewal_after_recovery_advances_once": true,
		"scope": "acknowledged issue/consume crash barriers and adapter reply suppression; no real wire/Paxos interruption or remote quiescence proof",
	})
}

// Added to the existing real quorum outage so grant-specific conditional writes
// are exercised without adding another database stop/start cycle.
type grantOutageProbe struct{ issue, consume scheduledJob }

func prepareGrantOutage(ctx context.Context, s *gocql.Session) (grantOutageProbe, error) {
	var probe grantOutageProbe
	var err error
	probe.issue, err = seedGrantFaultJob(ctx, s, 116)
	if err != nil {
		return probe, err
	}
	probe.consume, err = seedGrantFaultJob(ctx, s, 117)
	if err != nil {
		return probe, err
	}
	if err := issueTakeoverGrant(ctx, s, probe.consume); err != nil {
		return probe, err
	}
	probe.consume, err = readScheduledJob(ctx, s, 117)
	return probe, err
}
func (p grantOutageProbe) refuse(ctx context.Context, s *gocql.Session) error {
	if err := issueTakeoverGrant(ctx, s, p.issue); !availabilityError(err) {
		return fmt.Errorf("grant issue without quorum: %v", err)
	}
	if _, err := stageGrantedHandoff(ctx, s, p.consume, "outage-consumer"); !availabilityError(err) {
		return fmt.Errorf("grant consume without quorum: %v", err)
	}
	return nil
}
func (p grantOutageProbe) restore(ctx context.Context, s *gocql.Session) error {
	for _, job := range []scheduledJob{p.issue, p.consume} {
		row, err := readPlanRow(ctx, s, job.Task)
		if err != nil {
			return err
		}
		if !samePlanRow(job.Row, row) {
			return errors.New("grant outage changed canonical authority or progress")
		}
	}
	if err := issueTakeoverGrant(ctx, s, p.issue); err != nil {
		return err
	}
	for _, task := range []int{116, 117} {
		job, err := readScheduledJob(ctx, s, task)
		if err != nil {
			return err
		}
		id, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		owner, err := claimGrantedTask(ctx, s, job, id.String())
		if err != nil {
			return err
		}
		row, err := readPlanRow(ctx, s, task)
		if err != nil {
			return err
		}
		if owner.epoch != 2 || row.Snapshot.Position.Revision != 1 || hasGrant(row) || anyPlan(row) {
			return errors.New("post-outage grant claim not exact")
		}
	}
	return nil
}
