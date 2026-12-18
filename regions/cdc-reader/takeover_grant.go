package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/gocql/gocql"
)

var errTakeoverNotAuthorized = errors.New("takeover requires a fresh exact-state grant")

type takeoverGrant struct {
	Version, Task int
	ID            string
	Before        ownedSnapshot
}

func hasGrant(r durablePlanRow) bool { return r.GrantID != "" || len(r.Grant) > 0 }
func validateGrant(g takeoverGrant, task int, contract string) error {
	id, err := gocql.ParseUUID(g.ID)
	if err != nil || id == (gocql.UUID{}) || g.Version != 1 || g.Task <= 0 || g.Task != task || g.Before.Position.Contract != contract {
		return errors.New("invalid takeover grant")
	}
	p := &ownedScanProgress{owner: g.Before.Owner, epoch: g.Before.Epoch}
	if !validTransition(handoffTransition(p, g.Before.Position, g.ID)) {
		return errors.New("grant cannot authorize a valid handoff")
	}
	return nil
}
func encodeGrant(g takeoverGrant) ([]byte, error) {
	if err := validateGrant(g, g.Task, g.Before.Position.Contract); err != nil {
		return nil, err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	if len(b) > planBudget {
		return nil, errors.New("takeover grant exceeds byte budget")
	}
	return b, nil
}
func observedGrant(j scheduledJob) (takeoverGrant, error) {
	var g takeoverGrant
	if !hasGrant(j.Row) {
		return g, errTakeoverNotAuthorized
	}
	if len(j.Row.Grant) == 0 || len(j.Row.Grant) > planBudget || anyPlan(j.Row) {
		return g, errors.New("inconsistent takeover authority slots")
	}
	d := json.NewDecoder(bytes.NewReader(j.Row.Grant))
	d.DisallowUnknownFields()
	if err := d.Decode(&g); err != nil {
		return g, err
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return g, errors.New("trailing takeover grant data")
	}
	if err := validateGrant(g, j.Task, scheduledContract(j)); err != nil {
		return g, err
	}
	if g.ID != j.Row.GrantID || !sameOwnedSnapshot(g.Before, j.Row.Snapshot) {
		return g, errScanOwner
	}
	return g, nil
}

// The caller must already have quiesced the previous worker. This is an explicit
// fixture/operator authorization operation, never triggered by clocks or failure
// timeouts. Only stable unfinished progress with empty plan/grant slots qualifies.
func issueTakeoverGrant(ctx context.Context, s *gocql.Session, j scheduledJob) error {
	if j.Row.Snapshot.Position.Contract != scheduledContract(j) || j.Row.Snapshot.Position.Pass >= j.Target || anyPlan(j.Row) || hasGrant(j.Row) {
		return errTakeoverNotAuthorized
	}
	id, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	g := takeoverGrant{Version: 1, Task: j.Task, ID: id.String(), Before: j.Row.Snapshot}
	body, err := encodeGrant(g)
	if err != nil {
		return err
	}
	b := g.Before
	applied, err := s.Query("UPDATE regional_fixture.range_progress SET grant_id=?,grant_body=? WHERE task=? IF revision=? AND owner=? AND epoch=? AND contract=? AND pending_id=null AND completed_id=null AND grant_id=null", g.ID, body, j.Task, b.Position.Revision, b.Owner, b.Epoch, b.Position.Contract).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errScanOwner
	}
	return nil
}
func stageGrantedHandoff(ctx context.Context, s *gocql.Session, j scheduledJob, owner string) (durablePlan, error) {
	g, err := observedGrant(j)
	if err != nil {
		return durablePlan{}, err
	}
	p, err := newHandoffPlan(j.Task, g.Before, owner)
	if err != nil {
		return p, err
	}
	body, err := encodePlan(p)
	if err != nil {
		return p, err
	}
	b := g.Before
	// Consume authority and persist the recoverable attempt in ONE row LWT. A
	// failure after consumption retains the exact plan, never a reusable grant.
	applied, err := s.Query("UPDATE regional_fixture.range_progress SET pending_id=?,pending_plan=?,grant_id=null,grant_body=null WHERE task=? IF revision=? AND owner=? AND epoch=? AND contract=? AND pending_id=null AND completed_id=null AND grant_id=? AND grant_body=?", p.ID, body, j.Task, b.Position.Revision, b.Owner, b.Epoch, b.Position.Contract, g.ID, j.Row.Grant).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return p, err
	}
	if !applied {
		return p, errScanOwner
	}
	return p, nil
}
func claimGrantedTask(ctx context.Context, s *gocql.Session, j scheduledJob, owner string) (*ownedScanProgress, error) {
	p, err := stageGrantedHandoff(ctx, s, j, owner)
	if err != nil {
		return nil, err
	}
	if err := commitPlan(ctx, s, p); err != nil {
		return nil, err
	}
	if _, _, err := recoverPlan(ctx, s, j.Task, scheduledContract(j)); err != nil {
		return nil, err
	}
	return &ownedScanProgress{session: s, task: j.Task, contract: scheduledContract(j), owner: p.Transition.After.Owner, epoch: p.Transition.After.Epoch}, nil
}
