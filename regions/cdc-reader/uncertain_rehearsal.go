package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/gocql/gocql"
)

// This injector discards a real database acknowledgement at the adapter boundary.
// It does not claim TCP loss, a mid-Paxos crash or a dropped server response.
func discardAcknowledgement(err error) error {
	if err != nil {
		return err
	}
	return gocql.ErrTimeoutNoResponse
}
func uncertainRehearsal(parent context.Context, session *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	const task = 101
	if err := session.Query("CREATE TABLE regional_fixture.uncertain_effects (scope text,operation text,value text,PRIMARY KEY(scope,operation))").WithContext(ctx).Exec(); err != nil {
		return err
	}
	var id gocql.UUID
	if err := session.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&id); err != nil {
		return err
	}
	contract := fmt.Sprintf("uncertain-v1|protocol=4|page=%d|%s|%s|%d|%d", scanPageSize, id, rangeQuery, int64(math.MinInt64), int64(math.MaxInt64))
	applied, err := session.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch) VALUES (?,0,0,?,?,'uncertain-a',1) IF NOT EXISTS", task, []byte{}, contract).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("uncertain task already exists")
	}
	old := &ownedScanProgress{session: session, task: task, contract: contract, owner: "uncertain-a", epoch: 1}
	initial, err := old.load(ctx)
	if err != nil {
		return err
	}
	p, err := resolvedHandoff(ctx, old, initial, "uncertain-b", func(ctx context.Context) error {
		_, err := old.takeover(ctx, initial, "uncertain-b")
		return discardAcknowledgement(err)
	})
	if err != nil {
		return err
	}
	read, apply := databaseScanIO(session, rangeQuery, []any{int64(math.MinInt64), int64(math.MaxInt64)}, "regional_fixture.uncertain_effects")
	progress := &resolvingScanProgress{ownedScanProgress: p}
	progress.attemptSave = func(ctx context.Context, old, next scanPosition) error {
		return discardAcknowledgement(p.save(ctx, old, next))
	}
	r := &reconciler{progress: progress, contract: contract, read: read, apply: apply}
	beforeCheckpoint, err := p.load(ctx)
	if err != nil {
		return err
	}
	first, err := r.step(ctx, nil)
	if err != nil {
		return err
	}
	if first.Applied == 0 {
		return errors.New("no receipt page to test lost checkpoint reply")
	}
	afterCheckpoint, err := readOwnedSnapshot(ctx, session, task)
	if err != nil {
		return err
	}
	if afterCheckpoint.Epoch != 2 || afterCheckpoint.Position.Revision != 2 {
		return errors.New("lost reply caused extra epoch/revision")
	}
	// Retrying precisely the already-applied CAS returns a conflict; SERIAL state
	// must recognize its exact result without another revision or owner increment.
	err = applyScanTransition(ctx, checkpointTransition(p, beforeCheckpoint, afterCheckpoint.Position), func(ctx context.Context) error { return p.save(ctx, beforeCheckpoint, afterCheckpoint.Position) }, func(ctx context.Context) (ownedSnapshot, error) { return readOwnedSnapshot(ctx, session, task) })
	if err != nil {
		return err
	}
	unchanged, err := readOwnedSnapshot(ctx, session, task)
	if err != nil {
		return err
	}
	if !sameOwnedSnapshot(afterCheckpoint, unchanged) {
		return errors.New("duplicate checkpoint retry changed state")
	}
	// Simulate a failure before submitting the next checkpoint, after page receipts.
	// The resolver must stop at the old position, not infer success or roll back.
	progress.attemptSave = func(context.Context, scanPosition, scanPosition) error { return gocql.ErrTimeoutNoResponse }
	partial, err := r.step(ctx, nil)
	if !errors.Is(err, errTransitionUnobserved) || partial.Applied == 0 {
		return fmt.Errorf("unobserved checkpoint did not stop continuation: %v", err)
	}
	stillOld, err := readOwnedSnapshot(ctx, session, task)
	if err != nil {
		return err
	}
	if !sameOwnedSnapshot(unchanged, stillOld) {
		return errors.New("unobserved checkpoint changed progress")
	}
	progress.attemptSave = p.save
	replay, err := r.step(ctx, nil)
	if err != nil {
		return err
	}
	if replay.Applied != 0 {
		return errors.New("unobserved checkpoint retry duplicated receipts")
	}
	// A different transition wins. The uncertain requester cannot adopt that owner.
	observed, err := p.load(ctx)
	if err != nil {
		return err
	}
	var winner *ownedScanProgress
	_, err = resolvedHandoff(ctx, p, observed, "uncertain-requester", func(ctx context.Context) error {
		var err error
		winner, err = p.takeover(ctx, observed, "competing-winner")
		return discardAcknowledgement(err)
	})
	if !errors.Is(err, errScanOwner) || winner == nil {
		return fmt.Errorf("competing owner was not fenced: %v", err)
	}
	progress = &resolvingScanProgress{ownedScanProgress: winner, attemptSave: winner.save}
	r.progress = progress
	secondEffects := 0
	for target := int64(1); target <= 2; target++ {
		complete := false
		for i := 0; i < 40; i++ {
			pos, err := winner.load(ctx)
			if err != nil {
				return err
			}
			if pos.Pass >= target {
				complete = true
				break
			}
			result, err := r.step(ctx, nil)
			if err != nil {
				return err
			}
			if target == 2 {
				secondEffects += result.Applied
			}
		}
		if !complete {
			return errors.New("uncertain recovery exceeded page budget")
		}
	}
	iter := session.Query("SELECT scope,operation,value FROM regional_fixture.uncertain_effects").WithContext(ctx).Iter()
	var row scanRow
	count := 0
	for iter.Scan(&row.Scope, &row.Operation, &row.Value) {
		count++
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if count != 37 || secondEffects != 0 {
		return fmt.Errorf("uncertain recovery receipts=%d second-pass=%d", count, secondEffects)
	}
	final, err := readOwnedSnapshot(ctx, session, task)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"result": "PASS", "uncertain_transitions": map[string]any{"lost_handoff_reply_resolved": true, "lost_checkpoint_reply_resolved": true, "exact_duplicate_checkpoint_recognized": true, "unobserved_transition_stopped": true, "unobserved_page_replay_new_effects": replay.Applied, "competing_owner_fenced": true, "final_receipts": count, "completed_passes": final.Position.Pass, "final_epoch": final.Epoch, "second_pass_new_effects": secondEffects}, "scope": "acknowledgement discarded after real database success at adapter boundary; no TCP or mid-Paxos fault injection"})
}
