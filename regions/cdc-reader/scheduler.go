package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/gocql/gocql"
)

const scheduledEffects = "regional_fixture.scheduler_effects"
const discoveryQuery = "SELECT task,job_group FROM regional_fixture.range_progress"

type scheduledJob struct {
	Task, Version        int
	Group, Source        string
	Lower, Upper, Target int64
	Row                  durablePlanRow
}

func scheduledContract(j scheduledJob) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("scheduler-v1|%d|%s|%s|%d|%d|%d|%s|protocol=4|page=%d|%s", j.Task, j.Group, j.Source, j.Lower, j.Upper, j.Target, scheduledEffects, scanPageSize, rangeQuery))))
}
func readScheduledJob(ctx context.Context, s *gocql.Session, task int) (scheduledJob, error) {
	j := scheduledJob{Task: task}
	r := &j.Row
	err := s.Query("SELECT job_group,job_version,job_lower,job_upper,job_source,job_target,revision,pass,state,contract,owner,epoch,pending_id,pending_plan,completed_id,completed_plan,grant_id,grant_body FROM regional_fixture.range_progress WHERE task=?", task).Consistency(gocql.Serial).WithContext(ctx).Scan(&j.Group, &j.Version, &j.Lower, &j.Upper, &j.Source, &j.Target, &r.Snapshot.Position.Revision, &r.Snapshot.Position.Pass, &r.Snapshot.Position.State, &r.Snapshot.Position.Contract, &r.Snapshot.Owner, &r.Snapshot.Epoch, &r.PendingID, &r.Pending, &r.CompletedID, &r.Completed, &r.GrantID, &r.Grant)
	return j, err
}
func validateScheduledGroup(jobs []scheduledJob, group, source string) error {
	if len(jobs) == 0 || len(jobs) > 16 {
		return errors.New("missing or oversized scheduled group")
	}
	id, err := gocql.ParseUUID(group)
	if err != nil || id == (gocql.UUID{}) {
		return errors.New("invalid job group identity")
	}
	ordered := append([]scheduledJob{}, jobs...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Lower < ordered[j].Lower })
	seen := map[int]bool{}
	for i, j := range ordered {
		if j.Task <= 0 || seen[j.Task] || j.Group != group || j.Source != source || j.Version != 1 || j.Lower > j.Upper || j.Target < 1 || j.Target > 8 || j.Target != ordered[0].Target {
			return errors.New("invalid or incompatible job metadata")
		}
		seen[j.Task] = true
		if j.Row.Snapshot.Position.Contract != scheduledContract(j) || j.Row.Snapshot.Position.Revision < 0 || j.Row.Snapshot.Position.Pass < 0 || j.Row.Snapshot.Position.Pass > j.Target || j.Row.Snapshot.Owner == "" || j.Row.Snapshot.Epoch < 1 {
			return errors.New("job metadata does not match durable progress")
		}
		if hasGrant(j.Row) {
			if _, err := observedGrant(j); err != nil {
				return err
			}
		}
		if i == 0 && j.Lower != math.MinInt64 || i == len(ordered)-1 && j.Upper != math.MaxInt64 {
			return errors.New("scheduled group omits ring endpoints")
		}
		if i > 0 && (ordered[i-1].Upper == math.MaxInt64 || ordered[i-1].Upper+1 != j.Lower) {
			return errors.New("scheduled ranges overlap or leave a gap")
		}
	}
	return nil
}
func discoverScheduledJobs(ctx context.Context, s *gocql.Session, group, source string) ([]scheduledJob, error) {
	var state []byte
	var ids []int
	seen := map[int]bool{}
	rows := 0
	complete := false
	for page := 0; page < 128; page++ {
		iter := s.Query(discoveryQuery).WithContext(ctx).PageSize(3).PageState(state).Iter()
		next := bytes.Clone(iter.PageState())
		var task int
		var foundGroup string
		for iter.Scan(&task, &foundGroup) {
			rows++
			if rows > 128 {
				_ = iter.Close()
				return nil, errors.New("job discovery row budget exceeded")
			}
			if foundGroup == group {
				if seen[task] {
					_ = iter.Close()
					return nil, errors.New("duplicate discovered job")
				}
				seen[task] = true
				ids = append(ids, task)
			}
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
		if len(next) == 0 {
			complete = true
			break
		}
		if bytes.Equal(next, state) {
			return nil, errors.New("job discovery cursor did not advance")
		}
		state = next
	}
	if !complete {
		return nil, errors.New("job discovery page budget exceeded")
	}
	// Discovery is not a snapshot. Immutable configuration is revalidated with each
	// task's authoritative SERIAL read, before recovery or source effects begin.
	jobs := make([]scheduledJob, 0, len(ids))
	for _, task := range ids {
		j, err := readScheduledJob(ctx, s, task)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	if err := validateScheduledGroup(jobs, group, source); err != nil {
		return nil, err
	}
	return jobs, nil
}
func anyPlan(r durablePlanRow) bool {
	return r.PendingID != "" || r.CompletedID != "" || len(r.Pending) > 0 || len(r.Completed) > 0
}
func nextScheduledJob(jobs []scheduledJob) (int, bool) {
	chosen := -1
	for i, j := range jobs {
		if j.Row.Snapshot.Position.Pass >= j.Target {
			continue
		}
		if chosen < 0 || j.Row.Snapshot.Position.Revision < jobs[chosen].Row.Snapshot.Position.Revision || j.Row.Snapshot.Position.Revision == jobs[chosen].Row.Snapshot.Position.Revision && j.Task < jobs[chosen].Task {
			chosen = i
		}
	}
	return chosen, chosen >= 0
}

type schedulerResult struct {
	Discovered         int `json:"discovered_jobs"`
	PendingRecovered   int `json:"pending_plans_recovered"`
	CompletedRecovered int `json:"completed_plans_recognized"`
	Pages              int `json:"pages_committed"`
	NewEffects         int `json:"new_receipts"`
	Finished           int `json:"finished_jobs"`
}

type scheduledClaim func(context.Context, *gocql.Session, scheduledJob, string) (*ownedScanProgress, error)

// The original discovery fixture explicitly quiesces all old workers. New grant
// tests use the same scheduling engine with narrower, persisted per-task authority.
func runScheduledGroup(ctx context.Context, s *gocql.Session, group string, afterPage func(schedulerResult) error) (schedulerResult, error) {
	return runScheduledGroupWithClaim(ctx, s, group, afterPage, claimQuiescedFixtureTask)
}
func claimQuiescedFixtureTask(ctx context.Context, s *gocql.Session, j scheduledJob, owner string) (*ownedScanProgress, error) {
	snap := j.Row.Snapshot
	p := &ownedScanProgress{session: s, task: j.Task, contract: scheduledContract(j), owner: snap.Owner, epoch: snap.Epoch}
	id, err := gocql.RandomUUID()
	if err != nil {
		return nil, err
	}
	plan := durablePlan{Version: 1, Task: j.Task, ID: id.String(), Transition: handoffTransition(p, snap.Position, owner)}
	if err := stagePlan(ctx, s, plan); err != nil {
		return nil, err
	}
	if err := commitPlan(ctx, s, plan); err != nil {
		return nil, err
	}
	if _, _, err := recoverPlan(ctx, s, j.Task, p.contract); err != nil {
		return nil, err
	}
	p.owner = owner
	p.epoch++
	return p, nil
}
func runScheduledGroupWithClaim(ctx context.Context, s *gocql.Session, group string, afterPage func(schedulerResult) error, claim scheduledClaim) (schedulerResult, error) {
	var result schedulerResult
	var sourceID gocql.UUID
	if err := s.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&sourceID); err != nil {
		return result, err
	}
	identity, err := gocql.RandomUUID()
	if err != nil {
		return result, err
	}
	owner := identity.String()
	claimed := map[int]bool{}
	for turn := 0; turn < 128; turn++ {
		jobs, err := discoverScheduledJobs(ctx, s, group, sourceID.String())
		if err != nil {
			return result, err
		}
		result.Discovered = len(jobs)
		for i, j := range jobs {
			if claimed[j.Task] && j.Row.Snapshot.Owner != owner {
				return result, errScanOwner
			}
			if anyPlan(j.Row) {
				_, pending, err := recoverPlan(ctx, s, j.Task, scheduledContract(j))
				if err != nil {
					return result, err
				}
				if pending {
					result.PendingRecovered++
				} else {
					result.CompletedRecovered++
				}
				jobs[i], err = readScheduledJob(ctx, s, j.Task)
				if err != nil {
					return result, err
				}
			}
		}
		if err := validateScheduledGroup(jobs, group, sourceID.String()); err != nil {
			return result, err
		}
		index, found := nextScheduledJob(jobs)
		if !found {
			result.Finished = len(jobs)
			return result, nil
		}
		j := jobs[index]
		snap := j.Row.Snapshot
		p := &ownedScanProgress{session: s, task: j.Task, contract: scheduledContract(j), owner: snap.Owner, epoch: snap.Epoch}
		// Startup is an explicit operator-controlled recovery invocation. Claim once;
		// losing that identity later stops instead of endlessly stealing ownership.
		if snap.Owner != owner {
			if claimed[j.Task] {
				return result, errScanOwner
			}
			p, err = claim(ctx, s, j, owner)
			if err != nil {
				return result, err
			}
		}
		claimed[j.Task] = true
		read, apply := databaseScanIO(s, rangeQuery, []any{j.Lower, j.Upper}, scheduledEffects)
		r := &reconciler{progress: &durableScanProgress{p}, contract: p.contract, read: read, apply: apply}
		page, err := r.step(ctx, nil)
		if err != nil {
			return result, err
		}
		result.Pages++
		result.NewEffects += page.Applied
		if afterPage != nil {
			if err := afterPage(result); err != nil {
				return result, err
			}
		}
	}
	return result, errors.New("scheduled group exceeded page-turn budget")
}
