package main

import (
	"bytes"
	"context"
	"errors"
	"math"

	"github.com/gocql/gocql"
)

var errTransitionUnobserved = errors.New("transition not observed; only exact original CAS may be retried")

type ownedSnapshot struct {
	Position scanPosition
	Owner    string
	Epoch    int64
}
type scanTransition struct{ Before, After ownedSnapshot }

func sameOwnedSnapshot(a, b ownedSnapshot) bool {
	return a.Owner == b.Owner && a.Epoch == b.Epoch && sameScanPosition(a.Position, b.Position)
}
func readOwnedSnapshot(ctx context.Context, session *gocql.Session, task int) (ownedSnapshot, error) {
	var s ownedSnapshot
	// QUORUM alone need not complete an outstanding Paxos operation. Resolution is
	// a SERIAL read of exactly one progress partition; no cached/ordinary fallback.
	err := session.Query("SELECT revision,pass,state,contract,owner,epoch FROM regional_fixture.range_progress WHERE task=?", task).Consistency(gocql.Serial).WithContext(ctx).Scan(&s.Position.Revision, &s.Position.Pass, &s.Position.State, &s.Position.Contract, &s.Owner, &s.Epoch)
	return s, err
}
func validTransition(t scanTransition) bool {
	b, a := t.Before, t.After
	if b.Owner == "" || a.Owner == "" || b.Epoch < 1 || b.Epoch == math.MaxInt64 || b.Position.Revision < 0 || b.Position.Revision == math.MaxInt64 || b.Position.Pass < 0 || b.Position.Pass == math.MaxInt64 || b.Position.Contract == "" || a.Position.Contract != b.Position.Contract || a.Position.Revision != b.Position.Revision+1 {
		return false
	}
	if a.Owner != b.Owner {
		return a.Epoch == b.Epoch+1 && a.Position.Pass == b.Position.Pass && bytes.Equal(a.Position.State, b.Position.State)
	}
	return a.Epoch == b.Epoch && ((a.Position.Pass == b.Position.Pass && len(a.Position.State) > 0 && !bytes.Equal(a.Position.State, b.Position.State)) || (a.Position.Pass == b.Position.Pass+1 && len(a.Position.State) == 0))
}

// An unreadable or conflicting outcome never authorizes continuation. Seeing the
// old state does NOT mean rollback: a delayed original request could still arrive.
func applyScanTransition(ctx context.Context, t scanTransition, attempt func(context.Context) error, serialRead func(context.Context) (ownedSnapshot, error)) error {
	if !validTransition(t) {
		return errors.New("invalid scan transition")
	}
	err := attempt(ctx)
	if err == nil {
		return nil
	}
	if !availabilityError(err) && !errors.Is(err, errScanOwner) {
		return err
	}
	actual, readErr := serialRead(ctx)
	if readErr != nil {
		return readErr
	}
	if sameOwnedSnapshot(actual, t.After) {
		return nil
	}
	if sameOwnedSnapshot(actual, t.Before) {
		return errTransitionUnobserved
	}
	return errScanOwner
}
func checkpointTransition(p *ownedScanProgress, old, next scanPosition) scanTransition {
	return scanTransition{ownedSnapshot{old, p.owner, p.epoch}, ownedSnapshot{next, p.owner, p.epoch}}
}
func handoffTransition(p *ownedScanProgress, old scanPosition, newOwner string) scanTransition {
	next := old
	next.Revision++
	return scanTransition{ownedSnapshot{old, p.owner, p.epoch}, ownedSnapshot{next, newOwner, p.epoch + 1}}
}

type resolvingScanProgress struct {
	*ownedScanProgress
	attemptSave func(context.Context, scanPosition, scanPosition) error
}

func (p *resolvingScanProgress) save(ctx context.Context, old, next scanPosition) error {
	return applyScanTransition(ctx, checkpointTransition(p.ownedScanProgress, old, next), func(ctx context.Context) error { return p.attemptSave(ctx, old, next) }, func(ctx context.Context) (ownedSnapshot, error) { return readOwnedSnapshot(ctx, p.session, p.task) })
}
func resolvedHandoff(ctx context.Context, p *ownedScanProgress, old scanPosition, newOwner string, attempt func(context.Context) error) (*ownedScanProgress, error) {
	if err := applyScanTransition(ctx, handoffTransition(p, old, newOwner), attempt, func(ctx context.Context) (ownedSnapshot, error) { return readOwnedSnapshot(ctx, p.session, p.task) }); err != nil {
		return nil, err
	}
	return &ownedScanProgress{session: p.session, task: p.task, contract: p.contract, owner: newOwner, epoch: p.epoch + 1}, nil
}
