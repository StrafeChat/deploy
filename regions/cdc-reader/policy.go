package main

import (
	"context"
	"errors"
	"github.com/gocql/gocql"
	cdc "github.com/scylladb/scylla-cdc-go"
	"sync/atomic"
	"time"
)

var errHistoryExpired = errors.New("CDC history uncertain: authoritative rebuild required")

// Fixture-only policy. Limits come from the harness, never from cdc$ttl.
type guardedProgress struct {
	cdc.ProgressManagerWithStartTime
	start              time.Time
	now                func() time.Time
	retention, reserve time.Duration
	confirmed          atomic.Uint64
	authorityFailures  atomic.Uint64
}

func (p *guardedProgress) check(at time.Time) error {
	now := p.now()
	if at.IsZero() || at.Before(now.Add(-p.retention+p.reserve)) || at.After(now.Add(2*time.Second)) {
		return errHistoryExpired
	}
	return nil
}
func (p *guardedProgress) GetProgress(ctx context.Context, gen time.Time, table string, stream cdc.StreamID) (cdc.Progress, error) {
	progress, err := p.ProgressManagerWithStartTime.GetProgress(ctx, gen, table, stream)
	if err != nil {
		if ctx.Err() == nil && availabilityError(err) {
			p.authorityFailures.Add(1)
		}
		return progress, err
	}
	at := progress.LastProcessedRecordTime.Time()
	if progress.LastProcessedRecordTime == (gocql.UUID{}) {
		at = p.start
		if gen.After(at) {
			at = gen
		}
	}
	return progress, p.check(at)
}
func (p *guardedProgress) SaveProgress(ctx context.Context, gen time.Time, table string, stream cdc.StreamID, next cdc.Progress) error {
	// An empty scan after a long outage must not promote an expired cursor.
	previous, err := p.GetProgress(ctx, gen, table, stream)
	if err != nil {
		return err
	}
	if previous.LastProcessedRecordTime != (gocql.UUID{}) && cdc.CompareTimeUUID(next.LastProcessedRecordTime, previous.LastProcessedRecordTime) < 0 {
		return errors.New("checkpoint regression")
	}
	if err := p.check(next.LastProcessedRecordTime.Time()); err != nil {
		return err
	}
	err = p.ProgressManagerWithStartTime.SaveProgress(ctx, gen, table, stream, next)
	if err == nil {
		p.confirmed.Add(1)
	} else if ctx.Err() == nil && availabilityError(err) {
		p.authorityFailures.Add(1)
	}
	return err
}
