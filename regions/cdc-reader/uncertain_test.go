package main

import (
	"context"
	"errors"
	"testing"

	"github.com/gocql/gocql"
)

func exampleTransition() scanTransition {
	return scanTransition{
		Before: ownedSnapshot{Position: scanPosition{Revision: 4, Pass: 0, State: []byte("old"), Contract: "q1"}, Owner: "a", Epoch: 1},
		After:  ownedSnapshot{Position: scanPosition{Revision: 5, Pass: 0, State: []byte("next"), Contract: "q1"}, Owner: "a", Epoch: 1},
	}
}
func TestUncertainTransitionStopsUnlessExactResultIsDurable(t *testing.T) {
	tr := exampleTransition()
	readFailure := errors.New("serial authority unavailable")
	differentOwner := tr.After
	differentOwner.Owner = "winner"
	differentEpoch := tr.After
	differentEpoch.Epoch++
	advanced := tr.After
	advanced.Position.Revision++
	differentCursor := tr.After
	differentCursor.Position.State = []byte("other-page")
	differentContract := tr.After
	differentContract.Position.Contract = "q2"
	for _, tc := range []struct {
		name          string
		actual        ownedSnapshot
		readErr, want error
	}{
		{name: "reply lost after commit", actual: tr.After},
		{name: "request not yet observed", actual: tr.Before, want: errTransitionUnobserved},
		{name: "different owner won", actual: differentOwner, want: errScanOwner},
		{name: "epoch superseded", actual: differentEpoch, want: errScanOwner},
		{name: "newer checkpoint exists", actual: advanced, want: errScanOwner},
		{name: "different cursor committed", actual: differentCursor, want: errScanOwner},
		{name: "query contract changed", actual: differentContract, want: errScanOwner},
		{name: "serial read failure has no old-state fallback", actual: tr.Before, readErr: readFailure, want: readFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts, reads := 0, 0
			err := applyScanTransition(context.Background(), tr, func(context.Context) error { attempts++; return gocql.ErrTimeoutNoResponse }, func(context.Context) (ownedSnapshot, error) { reads++; return tc.actual, tc.readErr })
			if !errors.Is(err, tc.want) || attempts != 1 || reads != 1 {
				t.Fatalf("err=%v attempts=%d reads=%d", err, attempts, reads)
			}
		})
	}
}
func TestDelayedOriginalCanCommitAfterUnobservedResolution(t *testing.T) {
	tr := exampleTransition()
	durable := tr.Before
	writes := 0
	read := func(context.Context) (ownedSnapshot, error) { return durable, nil }
	err := applyScanTransition(context.Background(), tr, func(context.Context) error { return gocql.ErrTimeoutNoResponse }, read)
	if !errors.Is(err, errTransitionUnobserved) {
		t.Fatal("old state was treated as committed")
	}
	// A request delayed before reaching Scylla arrives after that SERIAL read.
	durable = tr.After
	writes++
	err = applyScanTransition(context.Background(), tr, func(context.Context) error {
		if !sameOwnedSnapshot(durable, tr.Before) {
			return errScanOwner
		}
		durable = tr.After
		writes++
		return nil
	}, read)
	if err != nil || writes != 1 || !sameOwnedSnapshot(durable, tr.After) {
		t.Fatalf("late original caused duplicate transition: %v writes=%d", err, writes)
	}
}
func TestTransitionRejectsInvalidPlanAndPermanentErrorWithoutResolution(t *testing.T) {
	tr := exampleTransition()
	tr.After.Position.Revision = tr.Before.Position.Revision
	called := false
	if err := applyScanTransition(context.Background(), tr, func(context.Context) error { called = true; return nil }, nil); err == nil || called {
		t.Fatal("invalid plan submitted")
	}
	permanent := errors.New("invalid query")
	if err := applyScanTransition(context.Background(), exampleTransition(), func(context.Context) error { return permanent }, func(context.Context) (ownedSnapshot, error) {
		t.Fatal("permanent error triggered resolution")
		return ownedSnapshot{}, nil
	}); !errors.Is(err, permanent) {
		t.Fatal(err)
	}
}
