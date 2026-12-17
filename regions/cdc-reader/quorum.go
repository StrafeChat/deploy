package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	cdc "github.com/scylladb/scylla-cdc-go"
)

func availabilityError(err error) bool {
	var unavailable *gocql.RequestErrUnavailable
	var timeout *gocql.RequestErrReadTimeout
	var readFailure *gocql.RequestErrReadFailure
	var writeTimeout *gocql.RequestErrWriteTimeout
	var writeFailure *gocql.RequestErrWriteFailure
	return errors.As(err, &unavailable) || errors.As(err, &timeout) || errors.As(err, &readFailure) || errors.As(err, &writeTimeout) || errors.As(err, &writeFailure) || errors.Is(err, gocql.ErrTimeoutNoResponse) || errors.Is(err, gocql.ErrNoConnections)
}

type pollObserver struct {
	armed    atomic.Bool
	failures atomic.Uint64
}

func (o *pollObserver) ObserveQuery(ctx context.Context, q gocql.ObservedQuery) {
	if o.armed.Load() && ctx.Err() == nil && strings.Contains(q.Statement, "bounded_probe_scylla_cdc_log") && availabilityError(q.Err) {
		o.failures.Add(1)
	}
}

type quorumEvidence struct {
	ReaderPollFailures    uint64 `json:"reader_poll_authority_failures"`
	CheckpointFailures    uint64 `json:"reader_checkpoint_authority_failures"`
	ConfirmedBefore       uint64 `json:"confirmed_checkpoints_before_refused_attempt"`
	ConfirmedAfter        uint64 `json:"confirmed_checkpoints_after_fenced_interval"`
	ObservationSeconds    int    `json:"fenced_observation_seconds"`
	SourceProbeRefused    bool   `json:"bounded_source_probe_refused"`
	GuardedAdvanceRefused bool   `json:"guarded_advance_refused"`
}

func waitSignal(ctx context.Context, path string) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Test-controller fencing, not production admission/readiness. Observe an actual
// reader authority failure, stop all its workers, refuse guarded advancement, then
// allow a restart only after the shell restores a successful QUORUM read.
func quorumOutage(ctx context.Context, session *gocql.Session, p *guardedProgress, o *pollObserver, f *factory, gen time.Time, streamHex string, stop context.CancelFunc, done <-chan error) (*quorumEvidence, error) {
	stream, err := hex.DecodeString(streamHex)
	if err != nil || len(stream) == 0 {
		return nil, errors.New("missing stream for quorum fixture")
	}
	initialFailures := p.authorityFailures.Load()
	o.armed.Store(true)
	if err := os.WriteFile("/tmp/strafe-cdc-quorum-ready", []byte("pending mutation acknowledged"), 0600); err != nil {
		return nil, err
	}
	if err := waitSignal(ctx, "/tmp/strafe-cdc-quorum-down"); err != nil {
		return nil, err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for o.failures.Load() == 0 && p.authorityFailures.Load() == initialFailures {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
	// Stop even if the library would otherwise keep retrying failed source polls.
	stop()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) && !availabilityError(err) {
			return nil, fmt.Errorf("unexpected reader failure: %w", err)
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	r := &quorumEvidence{ReaderPollFailures: o.failures.Load(), CheckpointFailures: p.authorityFailures.Load() - initialFailures, ObservationSeconds: 10}
	o.armed.Store(false) // The explicit probes below are not counted as background polls.
	r.ConfirmedBefore = p.confirmed.Load()
	iter := session.Query(`SELECT "cdc$time" FROM regional_fixture.bounded_probe_scylla_cdc_log WHERE "cdc$stream_id"=? AND "cdc$time">? AND "cdc$time"<=?`, stream, gocql.MinTimeUUID(time.Now().Add(-time.Minute)), gocql.MaxTimeUUID(time.Now())).WithContext(ctx).Iter()
	var at gocql.UUID
	for iter.Scan(&at) {
	}
	if err := iter.Close(); !availabilityError(err) {
		return nil, fmt.Errorf("bounded source probe did not refuse for authority loss: %v", err)
	}
	r.SourceProbeRefused = true
	err = p.SaveProgress(ctx, gen, table, stream, cdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(time.Now())})
	if !availabilityError(err) {
		return nil, fmt.Errorf("guarded progress did not refuse for authority loss: %v", err)
	}
	r.GuardedAdvanceRefused = true
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	r.ConfirmedAfter = p.confirmed.Load()
	if r.ConfirmedBefore != r.ConfirmedAfter {
		return nil, errors.New("checkpoint acknowledged during fenced interval")
	}
	f.mu.Lock()
	pending := f.seen["pending-before-quorum-loss"]
	f.mu.Unlock()
	if pending != 0 {
		return nil, errors.New("pending marker raced disruption; quorum case not established")
	}
	log.Printf("quorum lost: poll failures=%d checkpoint failures=%d; reader stopped, source/progress refused, confirmed progress unchanged", r.ReaderPollFailures, r.CheckpointFailures)
	if err := os.WriteFile("/tmp/strafe-cdc-quorum-checked", []byte("fenced and probes refused"), 0600); err != nil {
		return nil, err
	}
	if err := waitSignal(ctx, "/tmp/strafe-cdc-quorum-restored"); err != nil {
		return nil, err
	}
	return r, nil
}
