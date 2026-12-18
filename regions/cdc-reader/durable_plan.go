package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/gocql/gocql"
)

const planBudget = 64 * 1024

type durablePlan struct {
	Version, Task int
	ID            string
	Transition    scanTransition
}
type durablePlanRow struct {
	Snapshot               ownedSnapshot
	PendingID, CompletedID string
	Pending, Completed     []byte
	GrantID                string
	Grant                  []byte
}

func validatePlan(p durablePlan, task int, contract string) error {
	id, err := gocql.ParseUUID(p.ID)
	if err != nil || id == (gocql.UUID{}) || p.Version != 1 || p.Task != task || p.Transition.Before.Position.Contract != contract || !validTransition(p.Transition) {
		return errors.New("invalid durable transition plan")
	}
	return nil
}
func encodePlan(p durablePlan) ([]byte, error) {
	if err := validatePlan(p, p.Task, p.Transition.Before.Position.Contract); err != nil {
		return nil, err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if len(b) > planBudget {
		return nil, errors.New("transition plan exceeds byte budget")
	}
	return b, nil
}
func decodePlan(b []byte, task int, contract string) (durablePlan, error) {
	var p durablePlan
	if len(b) == 0 || len(b) > planBudget {
		return p, errors.New("missing or oversized transition plan")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, err
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return p, errors.New("trailing transition plan data")
	}
	return p, validatePlan(p, task, contract)
}
func readPlanRow(ctx context.Context, s *gocql.Session, task int) (durablePlanRow, error) {
	var r durablePlanRow
	err := s.Query("SELECT revision,pass,state,contract,owner,epoch,pending_id,pending_plan,completed_id,completed_plan,grant_id,grant_body FROM regional_fixture.range_progress WHERE task=?", task).Consistency(gocql.Serial).WithContext(ctx).Scan(&r.Snapshot.Position.Revision, &r.Snapshot.Position.Pass, &r.Snapshot.Position.State, &r.Snapshot.Position.Contract, &r.Snapshot.Owner, &r.Snapshot.Epoch, &r.PendingID, &r.Pending, &r.CompletedID, &r.Completed, &r.GrantID, &r.Grant)
	return r, err
}
func stagePlan(ctx context.Context, s *gocql.Session, p durablePlan) error {
	body, err := encodePlan(p)
	if err != nil {
		return err
	}
	b := p.Transition.Before
	applied, err := s.Query("UPDATE regional_fixture.range_progress SET pending_id=?,pending_plan=? WHERE task=? IF revision=? AND owner=? AND epoch=? AND contract=? AND pending_id=null AND completed_id=null AND grant_id=null", p.ID, body, p.Task, b.Position.Revision, b.Owner, b.Epoch, b.Position.Contract).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errScanOwner
	}
	return nil
}
func commitPlan(ctx context.Context, s *gocql.Session, p durablePlan) error {
	body, err := encodePlan(p)
	if err != nil {
		return err
	}
	b, a := p.Transition.Before, p.Transition.After
	// One row LWT atomically advances owner/cursor and transfers the durable plan
	// into a single completion slot. No cross-partition intent/write gap exists.
	applied, err := s.Query("UPDATE regional_fixture.range_progress SET owner=?,epoch=?,revision=?,pass=?,state=?,pending_id=null,pending_plan=null,completed_id=?,completed_plan=? WHERE task=? IF revision=? AND owner=? AND epoch=? AND contract=? AND pending_id=? AND pending_plan=? AND completed_id=null", a.Owner, a.Epoch, a.Position.Revision, a.Position.Pass, a.Position.State, p.ID, body, p.Task, b.Position.Revision, b.Owner, b.Epoch, b.Position.Contract, p.ID, body).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errScanOwner
	}
	return nil
}
func retirePlan(ctx context.Context, s *gocql.Session, p durablePlan) error {
	a := p.Transition.After
	applied, err := s.Query("UPDATE regional_fixture.range_progress SET completed_id=null,completed_plan=null WHERE task=? IF revision=? AND owner=? AND epoch=? AND contract=? AND completed_id=? AND pending_id=null", p.Task, a.Position.Revision, a.Owner, a.Epoch, a.Position.Contract, p.ID).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errScanOwner
	}
	return nil
}
func storedPlan(row durablePlanRow, task int, contract string) (durablePlan, bool, error) {
	if row.Snapshot.Position.Contract != contract {
		return durablePlan{}, false, errors.New("source query contract changed")
	}
	if row.GrantID != "" || len(row.Grant) > 0 {
		return durablePlan{}, false, errors.New("grant cannot coexist with recovery plan")
	}
	pending := row.PendingID != ""
	if pending && (row.CompletedID != "" || len(row.Completed) > 0) || !pending && len(row.Pending) > 0 {
		return durablePlan{}, false, errors.New("inconsistent durable plan slots")
	}
	id, body := row.CompletedID, row.Completed
	if pending {
		id, body = row.PendingID, row.Pending
	}
	if id == "" {
		return durablePlan{}, false, errors.New("no recoverable plan")
	}
	p, err := decodePlan(body, task, contract)
	if err != nil {
		return p, false, err
	}
	if p.ID != id {
		return p, false, errors.New("durable plan identity mismatch")
	}
	want := p.Transition.After
	if pending {
		want = p.Transition.Before
	}
	if !sameOwnedSnapshot(row.Snapshot, want) {
		return p, false, errScanOwner
	}
	return p, pending, nil
}
func recoverPlan(ctx context.Context, s *gocql.Session, task int, contract string) (durablePlan, bool, error) {
	row, err := readPlanRow(ctx, s, task)
	if err != nil {
		return durablePlan{}, false, err
	}
	return recoverObservedPlan(ctx, s, task, contract, row)
}

// A previously read row authorizes only its exact conditional transition. A
// competing recovery may invalidate it; conflicts stop without adopting new work.
func recoverObservedPlan(ctx context.Context, s *gocql.Session, task int, contract string, row durablePlanRow) (durablePlan, bool, error) {
	p, pending, err := storedPlan(row, task, contract)
	if err != nil {
		return p, false, err
	}
	if pending {
		if err := commitPlan(ctx, s, p); err != nil {
			return p, false, err
		}
	}
	// Reread exact completion before retirement. On error, retain the plan for a
	// later recovery attempt; never reset ownership or erase an uncertain record.
	done, err := readPlanRow(ctx, s, task)
	if err != nil {
		return p, false, err
	}
	completed, isPending, err := storedPlan(done, task, contract)
	if err != nil {
		return p, false, err
	}
	if isPending || completed.ID != p.ID {
		return p, false, errScanOwner
	}
	if err := retirePlan(ctx, s, p); err != nil {
		return p, false, err
	}
	return p, pending, nil
}

type durableScanProgress struct{ *ownedScanProgress }

func (p *durableScanProgress) save(ctx context.Context, old, next scanPosition) error {
	id, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	plan := durablePlan{Version: 1, Task: p.task, ID: id.String(), Transition: checkpointTransition(p.ownedScanProgress, old, next)}
	if err := stagePlan(ctx, p.session, plan); err != nil {
		return err
	}
	if err := commitPlan(ctx, p.session, plan); err != nil {
		return err
	}
	_, _, err = recoverPlan(ctx, p.session, p.task, p.contract)
	return err
}
func durableFixtureContract(ctx context.Context, s *gocql.Session, task int) (string, string, error) {
	if task < 102 || task > 104 {
		return "", "", errors.New("unknown durable fixture task")
	}
	var id gocql.UUID
	if err := s.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&id); err != nil {
		return "", "", err
	}
	table := fmt.Sprintf("regional_fixture.durable_effects_%d", task)
	return fmt.Sprintf("durable-v1|protocol=4|page=%d|%s|%s|full-int64|%s", scanPageSize, id, rangeQuery, table), table, nil
}

func newHandoffPlan(task int, before ownedSnapshot, owner string) (durablePlan, error) {
	id, err := gocql.RandomUUID()
	if err != nil {
		return durablePlan{}, err
	}
	p := &ownedScanProgress{task: task, owner: before.Owner, epoch: before.Epoch, contract: before.Position.Contract}
	return durablePlan{Version: 1, Task: task, ID: id.String(), Transition: handoffTransition(p, before.Position, owner)}, nil
}
