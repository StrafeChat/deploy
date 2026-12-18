// Disposable integration experiment. No production publishers or user tables.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gocql/gocql"
	cdc "github.com/scylladb/scylla-cdc-go"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const table = "regional_fixture.bounded_probe"

type factory struct {
	session        *gocql.Session
	mu             sync.Mutex
	seen           map[string]int
	streams        map[string]string
	notify         chan string
	abort          func(error)
	created        atomic.Uint64
	emptyCallbacks atomic.Uint64
	emptySaved     atomic.Uint64
	emptyCoalesced atomic.Uint64
	handledSaved   atomic.Uint64
	effect         func(context.Context, cdc.Change, *cdc.ChangeRow, string) error
}
type checkpointSink interface {
	MarkProgress(context.Context, cdc.Progress) error
}
type consumer struct {
	f              *factory
	checkpoint     checkpointSink
	now            func() time.Time
	lastCheckpoint time.Time
	lastStored     gocql.UUID
}

func (f *factory) CreateChangeConsumer(_ context.Context, input cdc.CreateChangeConsumerInput) (cdc.ChangeConsumer, error) {
	f.created.Add(1)
	return &consumer{f: f, checkpoint: input.ProgressReporter, now: time.Now}, nil
}
func (c *consumer) Consume(ctx context.Context, change cdc.Change) error {
	if len(change.Delta) != 1 || !change.Delta[0].GetEndOfBatch() || change.Delta[0].GetSeqNo() != 0 {
		return errors.New("fixture requires a complete single-row batch")
	}
	for _, row := range change.Delta {
		marker, ok := row.GetAtomicChange("value").Value.(*string)
		if !ok || marker == nil {
			return errors.New("unexpected synthetic delta")
		}
		id := change.StreamID.String() + ":" + change.Time.String() + fmt.Sprint(row.GetSeqNo())
		if c.f.effect != nil {
			if err := c.f.effect(ctx, change, row, *marker); err != nil {
				return err
			}
		} else if err := c.f.session.Query("INSERT INTO regional_fixture.bounded_receipts (id,marker) VALUES (?,?)", id, *marker).WithContext(ctx).Exec(); err != nil {
			return err
		}
		if err := c.markHandled(ctx, change.Time); err != nil {
			return err
		}
		c.f.mu.Lock()
		c.f.seen[*marker]++
		c.f.streams[*marker] = change.StreamID.String()
		c.f.mu.Unlock()
		log.Printf("fixture marker %s on stream %s", *marker, change.StreamID.String())
		select {
		case c.f.notify <- *marker:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

const emptyCheckpointInterval = 5 * time.Second

// The library calls one consumer serially. Only empty windows are coalesced;
// a handled effect always gets its own immediate durable progress attempt.
func (c *consumer) markHandled(ctx context.Context, at gocql.UUID) error {
	if err := c.checkpoint.MarkProgress(ctx, cdc.Progress{LastProcessedRecordTime: at}); err != nil {
		return err
	}
	c.lastCheckpoint = c.now()
	c.lastStored = at
	c.f.handledSaved.Add(1)
	return nil
}
func (c *consumer) Empty(ctx context.Context, at gocql.UUID) error {
	c.f.emptyCallbacks.Add(1)
	if c.lastStored != (gocql.UUID{}) {
		comparison := cdc.CompareTimeUUID(at, c.lastStored)
		if comparison < 0 {
			err := errors.New("empty checkpoint regression")
			fenceEmptyFailure(ctx, err, c.f.abort)
			return err
		}
		if comparison == 0 {
			c.f.emptyCoalesced.Add(1)
			return nil
		}
	}
	if !c.lastCheckpoint.IsZero() && c.now().Before(c.lastCheckpoint.Add(emptyCheckpointInterval)) {
		c.f.emptyCoalesced.Add(1)
		return nil
	}
	err := c.checkpoint.MarkProgress(ctx, cdc.Progress{LastProcessedRecordTime: at})
	fenceEmptyFailure(ctx, err, c.f.abort)
	if err == nil {
		c.lastCheckpoint = c.now()
		c.lastStored = at
		c.f.emptySaved.Add(1)
	}
	return err
}

// An intentionally stopped reader must not cancel the fixture's restart phase.
func fenceEmptyFailure(ctx context.Context, err error, abort func(error)) {
	if err != nil && ctx.Err() == nil {
		abort(err)
	}
}
func (*consumer) End() error { return nil }
func run() error {
	if os.Getenv("REGIONAL_DISPOSABLE") != "1" || os.Getenv("REGIONAL_HOST") == "" {
		return errors.New("only isolated regional rehearsal may run this fixture")
	}
	cluster := gocql.NewCluster(os.Getenv("REGIONAL_HOST"))
	cluster.ProtoVersion = 4 // Opaque scan paging states are protocol-specific.
	cluster.Consistency = gocql.Quorum
	cluster.SerialConsistency = gocql.Serial
	cluster.Timeout = 5 * time.Second
	observer := &pollObserver{}
	cluster.QueryObserver = observer
	cluster.PoolConfig.HostSelectionPolicy = gocql.TokenAwareHostPolicy(gocql.DCAwareRoundRobinPolicy("third"))
	cluster.HostFilter = gocql.DataCentreHostFilter("third")
	session, err := cluster.CreateSession()
	if err != nil {
		return err
	}
	defer session.Close()
	switch os.Getenv("REGIONAL_RANGE_FAULT") {
	case "fence-controller":
		return fenceRehearsal(context.Background(), session)
	case "fence-worker":
		return fenceWorker(context.Background(), session)
	case "grant-faults":
		return grantFaultRehearsal(context.Background(), session)
	case "grant-fault-issue", "grant-fault-consume", "grant-fault-recover":
		return grantFaultChild(context.Background(), session)
	case "grants":
		return grantRehearsal(context.Background(), session)
	case "grant-crash", "grant-resume":
		return grantSchedulerChild(context.Background(), session)
	case "plan-faults":
		return planFaultRehearsal(context.Background(), session)
	case "plan-race-child":
		return planRaceChild(context.Background(), session)
	case "scheduler":
		return schedulerRehearsal(context.Background(), session)
	case "scheduler-crash", "scheduler-resume":
		return schedulerChild(context.Background(), session, os.Getenv("REGIONAL_RANGE_FAULT") == "scheduler-crash")
	case "durable":
		return durableRehearsal(context.Background(), session)
	case "durable-crash", "durable-recover":
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if os.Getenv("REGIONAL_RANGE_FAULT") == "durable-crash" {
			return durableControllerChild(ctx, session)
		}
		return durableRecoveryChild(ctx, session)
	case "uncertain":
		return uncertainRehearsal(context.Background(), session)
	case "controller":
		return rangeFaultController(context.Background(), session)
	case "crash-worker":
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		return faultCrashChild(ctx, session)
	case "":
	default:
		return errors.New("unknown isolated range fault mode")
	}
	for _, q := range []string{"CREATE TABLE regional_fixture.bounded_probe (key text PRIMARY KEY,value text) WITH cdc = {'enabled':true,'ttl':600}", "CREATE TABLE regional_fixture.bounded_receipts (id text PRIMARY KEY,marker text)"} {
		if err := session.Query(q).Exec(); err != nil {
			return err
		}
	}
	progress, err := cdc.NewTableBackedProgressManager(session, "regional_fixture.bounded_progress", "isolated-reader")
	if err != nil {
		return err
	}
	start := time.Now().Add(-2 * time.Second)
	if err := progress.SaveApplicationReadStartTime(context.Background(), start); err != nil {
		return err
	}
	guarded := &guardedProgress{ProgressManagerWithStartTime: progress, start: start, now: time.Now, retention: 600 * time.Second, reserve: 40 * time.Second}
	f := &factory{session: session, seen: map[string]int{}, streams: map[string]string{}, notify: make(chan string, 32)}
	config := &cdc.ReaderConfig{Session: session, TableNames: []string{table}, Consistency: gocql.Quorum, ProgressManager: guarded, ChangeConsumerFactory: f, Advanced: cdc.AdvancedReaderConfig{ConfidenceWindowSize: 30 * time.Second, QueryTimeWindowSize: 2 * time.Second, PostEmptyQueryDelay: 100 * time.Millisecond, PostNonEmptyQueryDelay: 100 * time.Millisecond, PostGenerationFetchDelay: time.Second}}
	ctx, cancel := context.WithTimeout(context.Background(), 540*time.Second)
	defer cancel()
	launch := func() (context.CancelFunc, chan error, error) { return launchReader(ctx, config, f) }
	write := func(marker string, at time.Time) error {
		return session.Query("INSERT INTO regional_fixture.bounded_probe (key,value) VALUES ('same-partition',?) USING TIMESTAMP ?", marker, at.UnixMicro()).WithContext(ctx).Exec()
	}
	await := func(want map[string]bool, done chan error) error {
		for len(want) > 0 {
			select {
			case marker := <-f.notify:
				delete(want, marker)
			case e := <-done:
				return fmt.Errorf("reader ended early: %v", e)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	stopReader := func(stop context.CancelFunc, done chan error) error {
		stop()
		select {
		case e := <-done:
			if e != nil && !errors.Is(e, context.Canceled) {
				return e
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	at := time.Now()
	if err := write("newer", at); err != nil {
		return err
	}
	stop, done, err := launch()
	if err != nil {
		return err
	}
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	// Arrives after polling starts, below the newer write's timeuuid.
	if err := write("delayed-older", at.Add(-time.Second)); err != nil {
		return err
	}
	if err := await(map[string]bool{"newer": true, "delayed-older": true}, done); err != nil {
		return err
	}
	if err := stopReader(stop, done); err != nil {
		return err
	}
	gen, err := progress.GetCurrentGeneration(ctx)
	if err != nil || gen.IsZero() {
		return fmt.Errorf("generation not discovered: %v", err)
	}
	if err := write("after-restart", time.Now()); err != nil {
		return err
	}
	stop, done, err = launch()
	if err != nil {
		return err
	}
	if err := await(map[string]bool{"after-restart": true}, done); err != nil {
		return err
	}
	expected := []string{"newer", "delayed-older", "after-restart"}
	var switchedGeneration time.Time
	if os.Getenv("REGIONAL_TOPOLOGY") == "1" {
		// Keep this reader alive while the shell bootstraps a real node.
		if err := write("before-bootstrap", time.Now()); err != nil {
			return err
		}
		if err := await(map[string]bool{"before-bootstrap": true}, done); err != nil {
			return err
		}
		baseline, err := progress.GetCurrentGeneration(ctx)
		if err != nil {
			return err
		}
		if err := os.WriteFile("/tmp/strafe-cdc-bootstrap-ready", []byte(baseline.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
			return err
		}
		switchedGeneration, err = awaitGeneration(ctx, session, baseline, done)
		if err != nil {
			return err
		}
		if err := write("after-bootstrap", time.Now()); err != nil {
			return err
		}
		if err := await(map[string]bool{"after-bootstrap": true}, done); err != nil {
			return err
		}
		saved, err := progress.GetCurrentGeneration(ctx)
		if err != nil {
			return err
		}
		if !saved.Equal(switchedGeneration) {
			return fmt.Errorf("reader saved generation %v, expected %v", saved, switchedGeneration)
		}
		f.mu.Lock()
		oldStream, newStream := f.streams["before-bootstrap"], f.streams["after-bootstrap"]
		f.mu.Unlock()
		if oldStream == "" || newStream == "" || oldStream == newStream {
			return errors.New("bootstrap did not change marker stream")
		}
		if err := stopReader(stop, done); err != nil {
			return err
		}
		stop, done, err = launch()
		if err != nil {
			return err
		}
		if err := write("after-generation-restart", time.Now()); err != nil {
			return err
		}
		if err := await(map[string]bool{"after-generation-restart": true}, done); err != nil {
			return err
		}
		expected = append(expected, "before-bootstrap", "after-bootstrap", "after-generation-restart")
	}
	var quorumResult *quorumEvidence
	if os.Getenv("REGIONAL_QUORUM") == "1" {
		if err := write("pending-before-quorum-loss", time.Now()); err != nil {
			return err
		}
		f.mu.Lock()
		stream := f.streams["after-generation-restart"]
		f.mu.Unlock()
		savedGen, err := progress.GetCurrentGeneration(ctx)
		if err != nil {
			return err
		}
		quorumResult, err = quorumOutage(ctx, session, guarded, observer, f, savedGen, stream, stop, done)
		if err != nil {
			return err
		}
		stop, done, err = launch()
		if err != nil {
			return err
		}
		if err := await(map[string]bool{"pending-before-quorum-loss": true}, done); err != nil {
			return err
		}
		if err := write("after-quorum-recovery", time.Now()); err != nil {
			return err
		}
		if err := await(map[string]bool{"after-quorum-recovery": true}, done); err != nil {
			return err
		}
		expected = append(expected, "pending-before-quorum-loss", "after-quorum-recovery")
	}
	if err := stopReader(stop, done); err != nil {
		return err
	}
	var pausedResult *pausedEvidence
	if os.Getenv("REGIONAL_PAUSED") == "1" {
		pausedResult, err = pausedWriter(ctx, session)
		if err != nil {
			return err
		}
	}
	var scanResult *scanEvidence
	if os.Getenv("REGIONAL_SCAN") == "1" {
		scanResult, err = recurringScan(ctx, session)
		if err != nil {
			return err
		}
	}
	var rangeResult *rangeEvidence
	if os.Getenv("REGIONAL_RANGES") == "1" {
		rangeResult, err = rangeRehearsal(ctx, session)
		if err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, marker := range expected {
		if f.seen[marker] != 1 {
			return fmt.Errorf("unexpected replay count %s: %d", marker, f.seen[marker])
		}
	}
	iter := session.Query("SELECT marker FROM regional_fixture.bounded_receipts").Iter()
	count := 0
	var marker string
	for iter.Scan(&marker) {
		count++
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if count != len(expected) {
		return fmt.Errorf("expected %d receipts, got %d", len(expected), count)
	}
	if f.handledSaved.Load() != uint64(len(expected)) {
		return errors.New("handled-change progress was not immediate for every marker")
	}
	if guarded.confirmed.Load() != f.emptySaved.Load()+f.handledSaved.Load() {
		return errors.New("checkpoint accounting disagrees with durable acknowledgements")
	}
	if f.emptyCallbacks.Load() > 100 && f.emptyCoalesced.Load()*2 < f.emptyCallbacks.Load() {
		return errors.New("fixture did not coalesce at least half of empty callbacks")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"result": "PASS", "generation": gen.UTC(), "switched_generation": switchedGeneration.UTC(), "streams": f.streams, "confidence_seconds": 30, "window_seconds": 2, "consistency": "QUORUM", "seen": f.seen, "quorum_loss": quorumResult, "paused_writer": pausedResult, "recurring_scan": scanResult, "range_scan": rangeResult, "checkpointing": map[string]any{"empty_interval_seconds": 5, "consumer_instances": f.created.Load(), "empty_callbacks": f.emptyCallbacks.Load(), "empty_saved": f.emptySaved.Load(), "empty_coalesced": f.emptyCoalesced.Load(), "handled_saved": f.handledSaved.Load(), "confirmed_total": guarded.confirmed.Load()}, "scope": "bounded polling, delayed timestamp, persisted restart and optional real bootstrap generation switch and quorum-loss fencing; no application or WAN certification"})
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
