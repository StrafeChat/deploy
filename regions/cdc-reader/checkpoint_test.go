package main

import (
	"context"
	"testing"
	"time"

	"github.com/gocql/gocql"
	cdc "github.com/scylladb/scylla-cdc-go"
)

type recordingCheckpoint struct {
	positions []gocql.UUID
	err       error
}

func (r *recordingCheckpoint) MarkProgress(_ context.Context, p cdc.Progress) error {
	if r.err != nil {
		return r.err
	}
	r.positions = append(r.positions, p.LastProcessedRecordTime)
	return nil
}

// Calls the actual empty-window consumer path: a catch-up burst must not persist
// each intermediate empty watermark separately.
func TestEmptyWindowBurstCoalesces(t *testing.T) {
	now := time.Now()
	sink := &recordingCheckpoint{}
	c := &consumer{checkpoint: sink, now: func() time.Time { return now }, f: &factory{abort: func(error) { t.Fatal("healthy burst fenced") }}}
	for i := 0; i < 100; i++ {
		at := gocql.MaxTimeUUID(now.Add(-240*time.Second + time.Duration(i)*2*time.Second))
		if err := c.Empty(context.Background(), at); err != nil {
			t.Fatal(err)
		}
	}
	if len(sink.positions) != 1 {
		t.Fatalf("100 empty callbacks caused %d durable checkpoint writes; want 1", len(sink.positions))
	}
}

func TestEmptyIntervalKeepsHandledProgressImmediate(t *testing.T) {
	now := time.Now()
	sink := &recordingCheckpoint{}
	c := &consumer{checkpoint: sink, now: func() time.Time { return now }, f: &factory{abort: func(error) { t.Fatal("healthy sequence fenced") }}}
	first := gocql.MinTimeUUID(now.Add(-time.Minute))
	if err := c.Empty(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	second := gocql.MinTimeUUID(now.Add(-30 * time.Second))
	if err := c.Empty(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	handled := gocql.MinTimeUUID(now.Add(-29 * time.Second))
	if err := c.markHandled(context.Background(), handled); err != nil {
		t.Fatal(err)
	}
	if len(sink.positions) != 2 || sink.positions[1] != handled {
		t.Fatal("handled effect was delayed behind empty coalescing")
	}
	now = now.Add(5 * time.Second)
	latest := gocql.MaxTimeUUID(now.Add(-30 * time.Second))
	if err := c.Empty(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if len(sink.positions) != 3 || sink.positions[2] != latest {
		t.Fatal("latest idle progress did not flush when due")
	}
	if err := c.Empty(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if len(sink.positions) != 3 {
		t.Fatal("duplicate watermark wrote again")
	}
}

func TestEmptyFailureRemainsRetryableAndFences(t *testing.T) {
	now := time.Now()
	sink := &recordingCheckpoint{err: &gocql.RequestErrUnavailable{}}
	fenced := 0
	c := &consumer{checkpoint: sink, now: func() time.Time { return now }, f: &factory{abort: func(error) { fenced++ }}}
	at := gocql.MinTimeUUID(now.Add(-time.Minute))
	if err := c.Empty(context.Background(), at); err == nil || fenced != 1 {
		t.Fatal("uncertain checkpoint did not fence")
	}
	if !c.lastCheckpoint.IsZero() {
		t.Fatal("failed write started a suppression interval")
	}
	sink.err = nil
	if err := c.Empty(context.Background(), at); err != nil {
		t.Fatal(err)
	}
	if len(sink.positions) != 1 {
		t.Fatal("failed checkpoint not retried")
	}
}

func TestRestartDoesNotInventUnflushedProgress(t *testing.T) {
	now := time.Now()
	sink := &recordingCheckpoint{}
	f := &factory{abort: func(error) { t.Fatal("healthy restart fenced") }}
	c := &consumer{checkpoint: sink, now: func() time.Time { return now }, f: f}
	first := gocql.MinTimeUUID(now.Add(-time.Minute))
	latest := gocql.MaxTimeUUID(now.Add(-30 * time.Second))
	if err := c.Empty(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if err := c.Empty(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if err := c.End(); err != nil {
		t.Fatal(err)
	}
	if len(sink.positions) != 1 || sink.positions[0] != first {
		t.Fatal("unflushed empty interval was advertised as durable")
	}
	restarted := &consumer{checkpoint: sink, now: func() time.Time { return now }, f: f}
	if err := restarted.Empty(context.Background(), latest); err != nil {
		t.Fatal(err)
	}
	if len(sink.positions) != 2 || sink.positions[1] != latest {
		t.Fatal("restart suppression skipped replayed empty history")
	}
}
