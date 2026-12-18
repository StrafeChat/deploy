package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gocql/gocql"
)

func fenceControlPath(name string) string {
	return filepath.Join(os.Getenv("REGIONAL_FENCE_DIR"), name)
}
func fenceSignal(name string) error {
	return os.WriteFile(fenceControlPath(name), []byte("fixture barrier"), 0600)
}
func fenceWorker(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 180*time.Second)
	defer cancel()
	job, err := readScheduledJob(ctx, s, 118)
	if err != nil {
		return err
	}
	p := &ownedScanProgress{session: s, task: 118, contract: scheduledContract(job), owner: os.Getenv("REGIONAL_FENCE_OWNER"), epoch: 2}
	if _, err := p.load(ctx); errors.Is(err, errScanOwner) {
		return fenceSignal("old-generation-fenced")
	} else if err != nil {
		return err
	}
	read, apply := databaseScanIO(s, rangeQuery, []any{job.Lower, job.Upper}, scheduledEffects)
	r := &reconciler{progress: &durableScanProgress{p}, contract: p.contract, read: read, apply: apply}
	if _, err := r.step(ctx, nil); err != nil {
		return err
	}
	if err := fenceSignal("worker-ready"); err != nil {
		return err
	}
	for {
		_, err := p.load(ctx)
		if errors.Is(err, errScanOwner) {
			return fenceSignal("old-generation-fenced")
		}
		if err != nil {
			if !availabilityError(err) && !errors.Is(err, gocql.ErrConnectionClosed) && !errors.Is(err, gocql.ErrNoConnectionsInPool) {
				return err
			}
			if err := fenceSignal("database-unreachable"); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
func fenceRehearsal(parent context.Context, s *gocql.Session) error {
	ctx, cancel := context.WithTimeout(parent, 150*time.Second)
	defer cancel()
	if os.Getenv("REGIONAL_FENCE_DIR") == "" {
		return errors.New("missing owned fixture control directory")
	}
	target := workerTarget{Container: os.Getenv("REGIONAL_FENCE_CONTAINER"), Rehearsal: os.Getenv("REGIONAL_FENCE_REHEARSAL"), Owner: os.Getenv("REGIONAL_FENCE_OWNER"), Task: 118, Epoch: 2}
	network := os.Getenv("REGIONAL_FENCE_NETWORK")
	// The script passes an immutable network id, not a user-controlled Docker name.
	if len(network) != 64 {
		return errors.New("invalid disposable network id")
	}
	if _, err := inspectWorker(ctx, target); err != nil {
		return err
	}
	job, err := seedGrantFaultJob(ctx, s, 118)
	if err != nil {
		return err
	}
	if err := issueTakeoverGrant(ctx, s, job); err != nil {
		return err
	}
	job, err = readScheduledJob(ctx, s, 118)
	if err != nil {
		return err
	}
	if _, err := claimGrantedTask(ctx, s, job, target.Owner); err != nil {
		return err
	}
	if _, err := dockerOutput(ctx, "start", target.Container); err != nil {
		return err
	}
	if err := waitSignal(ctx, fenceControlPath("worker-ready")); err != nil {
		return err
	}
	before, err := readScheduledJob(ctx, s, 118)
	if err != nil {
		return err
	}
	if before.Row.Snapshot.Owner != target.Owner || before.Row.Snapshot.Epoch != 2 || before.Row.Snapshot.Position.Revision != 2 {
		return errors.New("worker did not checkpoint under expected generation")
	}
	if _, err := dockerOutput(ctx, "network", "disconnect", "--force", network, target.Container); err != nil {
		return err
	}
	if err := waitSignal(ctx, fenceControlPath("database-unreachable")); err != nil {
		return err
	}
	live, err := inspectWorker(ctx, target)
	if err != nil {
		return err
	}
	if !live.State.Running || live.State.Pid <= 0 || len(live.Networks) != 0 {
		return errors.New("fixture did not leave disconnected worker alive")
	}
	if _, err := stoppedObservation(target, live); !errors.Is(err, errWorkerNotStopped) {
		return errors.New("disconnected live worker produced stop proof")
	}
	if err := issueGrantAfterVerifiedStop(ctx, s, before, verifiedWorkerStop{}); !errors.Is(err, errWorkerNotStopped) {
		return errors.New("grant accepted without verified stop")
	}
	wrong := target
	wrong.Owner = "different-generation"
	var stopper workerStopper = dockerWorkerStopper{}
	if _, err := stopper.Stop(ctx, wrong); !errors.Is(err, errFenceTarget) {
		return fmt.Errorf("wrong generation fencing not refused: %v", err)
	}
	stillLive, err := inspectWorker(ctx, target)
	if err != nil {
		return err
	}
	unchanged, err := readPlanRow(ctx, s, 118)
	if err != nil {
		return err
	}
	if !stillLive.State.Running || !samePlanRow(before.Row, unchanged) {
		return errors.New("unverified stop or generation mismatch changed worker/authority")
	}
	proof, err := stopper.Stop(ctx, target)
	if err != nil {
		return err
	}
	afterStop, err := readScheduledJob(ctx, s, 118)
	if err != nil {
		return err
	}
	if !samePlanRow(before.Row, afterStop.Row) {
		return errors.New("stopping worker changed database progress")
	}
	wrongJob := afterStop
	wrongJob.Row.Snapshot.Epoch++
	if err := issueGrantAfterVerifiedStop(ctx, s, wrongJob, proof); !errors.Is(err, errFenceTarget) {
		return errors.New("stop proof authorized wrong owner epoch")
	}
	if err := issueGrantAfterVerifiedStop(ctx, s, afterStop, proof); err != nil {
		return err
	}
	authorized, err := readScheduledJob(ctx, s, 118)
	if err != nil {
		return err
	}
	owner, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	replacement, err := claimGrantedTask(ctx, s, authorized, owner.String())
	if err != nil {
		return err
	}
	read, apply := databaseScanIO(s, rangeQuery, []any{job.Lower, job.Upper}, scheduledEffects)
	r := &reconciler{progress: &durableScanProgress{replacement}, contract: replacement.contract, read: read, apply: apply}
	pages := 0
	for ; pages < 80; pages++ {
		position, err := replacement.load(ctx)
		if err != nil {
			return err
		}
		if position.Pass == 2 {
			break
		}
		if _, err := r.step(ctx, nil); err != nil {
			return err
		}
	}
	if pages == 80 {
		return errors.New("replacement exceeded page budget")
	}
	final, err := readScheduledJob(ctx, s, 118)
	if err != nil {
		return err
	}
	if final.Row.Snapshot.Epoch != 3 || final.Row.Snapshot.Position.Pass != 2 || hasGrant(final.Row) || anyPlan(final.Row) {
		return errors.New("verified replacement did not finish exact campaign")
	}
	// Deliberately restart the stopped old generation, with the same immutable
	// container id and old owner/epoch, to test database fencing before source I/O.
	if _, err := dockerOutput(ctx, "network", "connect", network, target.Container); err != nil {
		return err
	}
	if _, err := dockerOutput(ctx, "start", target.Container); err != nil {
		return err
	}
	if err := waitSignal(ctx, fenceControlPath("old-generation-fenced")); err != nil {
		return err
	}
	if _, err := dockerOutput(ctx, "wait", target.Container); err != nil {
		return err
	}
	postRestart, err := readPlanRow(ctx, s, 118)
	if err != nil {
		return err
	}
	if !samePlanRow(final.Row, postRestart) {
		return errors.New("restarted old generation changed completed state")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"result": "PASS", "actual_worker_network_disconnected": true, "disconnected_worker_confirmed_running": true,
		"live_disconnected_worker_cannot_produce_stop_proof": true, "missing_proof_refuses_grant": true,
		"wrong_generation_stop_refused_without_stopping_worker": true, "verified_stop_waited_for_exit_and_restart_disabled": true,
		"proof_bound_to_owner_epoch": true, "verified_stop_preserved_progress": true, "replacement_owner_epoch": 3,
		"replacement_completed_passes": 2, "replacement_pages": pages, "old_container_restarted_with_stale_identity": true,
		"stale_generation_refused_before_source_page": true, "stale_restart_preserved_completed_state": true,
		"scope": "exclusive control of labelled disposable Docker worker; actual network isolation and local stop verification, no remote VPS power-fencing or unattended detection certification",
	})
}
