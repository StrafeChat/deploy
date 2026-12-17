package main

import (
	"context"
	"errors"
	"github.com/gocql/gocql"
	cdc "github.com/scylladb/scylla-cdc-go"
	"testing"
	"time"
)

type memoryProgress struct {
	cdc.ProgressManagerWithStartTime
	progress cdc.Progress
	err      error
	saves    int
	saveErr  error
}

func (m *memoryProgress) GetProgress(context.Context, time.Time, string, cdc.StreamID) (cdc.Progress, error) {
	return m.progress, m.err
}
func (m *memoryProgress) SaveProgress(_ context.Context, _ time.Time, _ string, _ cdc.StreamID, p cdc.Progress) error {
	m.saves++
	if m.saveErr != nil {
		return m.saveErr
	}
	m.progress = p
	return nil
}
func TestRetentionFence(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	gen := now.Add(-time.Hour)
	cases := []struct {
		name                  string
		start, position, next time.Time
		readErr               error
		wantErr               bool
	}{
		{name: "current progress", start: now.Add(-time.Hour), position: now.Add(-time.Minute), next: now.Add(-time.Second)},
		{name: "expired progress cannot advance on empty scan", start: now.Add(-time.Hour), position: now.Add(-570 * time.Second), next: now, wantErr: true},
		{name: "missing stream expired bootstrap", start: now.Add(-570 * time.Second), next: now, wantErr: true},
		{name: "missing stream current bootstrap", start: now.Add(-time.Minute), next: now},
		{name: "future clock", start: now.Add(-time.Minute), position: now.Add(5 * time.Second), next: now, wantErr: true},
		{name: "read uncertainty", start: now.Add(-time.Minute), next: now, readErr: errors.New("quorum unavailable"), wantErr: true},
		{name: "progress regression", start: now.Add(-time.Minute), position: now.Add(-time.Second), next: now.Add(-2 * time.Second), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &memoryProgress{err: tc.readErr}
			if !tc.position.IsZero() {
				m.progress.LastProcessedRecordTime = gocql.MinTimeUUID(tc.position)
			}
			p := &guardedProgress{ProgressManagerWithStartTime: m, start: tc.start, now: func() time.Time { return now }, retention: 600 * time.Second, reserve: 40 * time.Second}
			err := p.SaveProgress(ctx, gen, "fixture", nil, cdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(tc.next)})
			if (err != nil) != tc.wantErr {
				t.Fatalf("got %v", err)
			}
			if tc.wantErr && m.saves != 0 {
				t.Fatal("fenced cursor advanced")
			}
			if !tc.wantErr && m.saves != 1 {
				t.Fatal("valid cursor not saved")
			}
		})
	}
}

func TestEmptyFailureVersusIntentionalStop(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		err   error
		abort bool
	}{
		{"history failure", context.Background(), errHistoryExpired, true},
		{"authority failure", context.Background(), errors.New("quorum unavailable"), true},
		{"healthy window", context.Background(), nil, false},
		{"intentional reader stop", stopped, context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			fenceEmptyFailure(tc.ctx, tc.err, func(error) { called = true })
			if called != tc.abort {
				t.Fatalf("abort=%v", called)
			}
		})
	}
}

func TestPollObserverOnlyCountsLiveSourceAuthorityFailures(t *testing.T) {
	o := &pollObserver{}
	o.armed.Store(true)
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx       context.Context
		statement string
		err       error
	}{
		{context.Background(), "SELECT * FROM bounded_probe", &gocql.RequestErrUnavailable{}},
		{context.Background(), "SELECT * FROM bounded_probe_scylla_cdc_log", errors.New("syntax error")},
		{stopped, "SELECT * FROM bounded_probe_scylla_cdc_log", &gocql.RequestErrUnavailable{}},
		{context.Background(), "SELECT * FROM bounded_probe_scylla_cdc_log", nil},
	} {
		o.ObserveQuery(tc.ctx, gocql.ObservedQuery{Statement: tc.statement, Err: tc.err})
	}
	if o.failures.Load() != 0 {
		t.Fatal("counted a different error or cancelled worker")
	}
	o.ObserveQuery(context.Background(), gocql.ObservedQuery{Statement: "SELECT * FROM bounded_probe_scylla_cdc_log", Err: &gocql.RequestErrUnavailable{}})
	if o.failures.Load() != 1 {
		t.Fatal("missed source authority failure")
	}
	o.armed.Store(false)
	o.ObserveQuery(context.Background(), gocql.ObservedQuery{Statement: "SELECT * FROM bounded_probe_scylla_cdc_log", Err: &gocql.RequestErrUnavailable{}})
	if o.failures.Load() != 1 {
		t.Fatal("counted a diagnostic probe")
	}
}

func TestConfirmedProgressRequiresAcknowledgedWrite(t *testing.T) {
	now := time.Now()
	m := &memoryProgress{saveErr: &gocql.RequestErrWriteTimeout{}}
	p := &guardedProgress{ProgressManagerWithStartTime: m, start: now.Add(-time.Minute), now: func() time.Time { return now }, retention: 600 * time.Second, reserve: 40 * time.Second}
	err := p.SaveProgress(context.Background(), now.Add(-time.Hour), "fixture", nil, cdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now)})
	if !availabilityError(err) || p.confirmed.Load() != 0 || p.authorityFailures.Load() != 1 {
		t.Fatal("uncertain write was counted as acknowledged progress")
	}
	m.saveErr = nil
	if err := p.SaveProgress(context.Background(), now.Add(-time.Hour), "fixture", nil, cdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now)}); err != nil {
		t.Fatal(err)
	}
	if p.confirmed.Load() != 1 {
		t.Fatal("successful checkpoint not counted")
	}
}
