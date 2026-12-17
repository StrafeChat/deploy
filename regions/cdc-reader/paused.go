package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/gocql/gocql"
	cdc "github.com/scylladb/scylla-cdc-go"
)

const pausedTable = "regional_fixture.paused_probe"
const pausedScope = "one-known-immutable-partition"

type immutableRow struct{ Operation, Value string }
type immutableStore struct {
	session *gocql.Session
	mu      sync.Mutex
	applied map[string]int
}

func (s *immutableStore) apply(ctx context.Context, row immutableRow) (bool, error) {
	previous := map[string]any{}
	applied, err := s.session.Query("INSERT INTO regional_fixture.paused_effects (scope,operation,value) VALUES (?,?,?) IF NOT EXISTS", pausedScope, row.Operation, row.Value).WithContext(ctx).MapScanCAS(previous)
	if err != nil {
		return false, err
	}
	if !applied && previous["value"] != row.Value {
		return false, errors.New("immutable operation id reused with different value")
	}
	if applied {
		s.mu.Lock()
		s.applied[row.Operation]++
		s.mu.Unlock()
	}
	return applied, nil
}

// A fixed, known partition and immutable rows only. This is not a general room
// discovery, historical-event replay, edit/delete or external-side-effect protocol.
func reconcileImmutable(ctx context.Context, session *gocql.Session, store *immutableStore) (int, error) {
	iter := session.Query("SELECT operation,value FROM regional_fixture.paused_probe WHERE scope=? LIMIT 101", pausedScope).WithContext(ctx).Iter()
	var rows []immutableRow
	var row immutableRow
	for iter.Scan(&row.Operation, &row.Value) {
		rows = append(rows, row)
	}
	if err := iter.Close(); err != nil {
		return 0, err
	}
	if len(rows) > 100 {
		return 0, errors.New("fixture partition exceeds reconciliation budget")
	}
	applied := 0
	for _, row := range rows {
		changed, err := store.apply(ctx, row)
		if err != nil {
			return applied, err
		}
		if changed {
			applied++
		}
	}
	return applied, nil
}

type pausedEvidence struct {
	CapturedTimestamp     time.Time      `json:"captured_timestamp"`
	CursorBeforeLateWrite gocql.UUID     `json:"cursor_before_late_write"`
	LateCDCPosition       gocql.UUID     `json:"late_cdc_position"`
	BaseRowPresent        bool           `json:"acknowledged_base_row_present"`
	MissedByCDC           bool           `json:"missed_by_forward_cdc_reader"`
	FirstRepair           int            `json:"first_repair_new_receipts"`
	SecondRepair          int            `json:"second_repair_new_receipts"`
	Applied               map[string]int `json:"logical_receipts_applied"`
	CDCSeen               map[string]int `json:"cdc_callbacks"`
}

func pausedWriter(parent context.Context, session *gocql.Session) (*pausedEvidence, error) {
	ctx, cancel := context.WithTimeout(parent, 180*time.Second)
	defer cancel()
	for _, q := range []string{
		"CREATE TABLE regional_fixture.paused_probe (scope text,operation text,value text,PRIMARY KEY(scope,operation)) WITH cdc={'enabled':true,'ttl':600}",
		"CREATE TABLE regional_fixture.paused_effects (scope text,operation text,value text,PRIMARY KEY(scope,operation))",
	} {
		if err := session.Query(q).WithContext(ctx).Exec(); err != nil {
			return nil, err
		}
	}
	progress, err := cdc.NewTableBackedProgressManager(session, "regional_fixture.paused_progress", "paused-reader")
	if err != nil {
		return nil, err
	}
	start := time.Now().Add(-2 * time.Second)
	if err := progress.SaveApplicationReadStartTime(ctx, start); err != nil {
		return nil, err
	}
	guarded := &guardedProgress{ProgressManagerWithStartTime: progress, start: start, now: time.Now, retention: 600 * time.Second, reserve: 40 * time.Second}
	store := &immutableStore{session: session, applied: map[string]int{}}
	f := &factory{session: session, seen: map[string]int{}, streams: map[string]string{}, notify: make(chan string, 16)}
	f.effect = func(ctx context.Context, _ cdc.Change, row *cdc.ChangeRow, value string) error {
		operation, ok := row.GetAtomicChange("operation").Value.(*string)
		if !ok || operation == nil {
			return errors.New("missing immutable operation id")
		}
		_, err := store.apply(ctx, immutableRow{*operation, value})
		return err
	}
	config := &cdc.ReaderConfig{Session: session, TableNames: []string{pausedTable}, Consistency: gocql.Quorum, ProgressManager: guarded, ChangeConsumerFactory: f, Advanced: cdc.AdvancedReaderConfig{ConfidenceWindowSize: 30 * time.Second, QueryTimeWindowSize: 2 * time.Second, PostEmptyQueryDelay: 100 * time.Millisecond, PostNonEmptyQueryDelay: 100 * time.Millisecond, PostGenerationFetchDelay: time.Second}}
	stop, done, err := launchReader(ctx, config, f)
	if err != nil {
		return nil, err
	}
	defer func() { stop() }()
	await := func(want string) error {
		for {
			select {
			case got := <-f.notify:
				if got == want {
					return nil
				}
			case err := <-done:
				return fmt.Errorf("paused fixture reader ended: %v", err)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	end := func() error {
		stop()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	write := func(op, value string) error {
		return session.Query("INSERT INTO regional_fixture.paused_probe (scope,operation,value) VALUES (?,?,?)", pausedScope, op, value).WithContext(ctx).Exec()
	}
	if err := write("anchor", "paused-anchor"); err != nil {
		return nil, err
	}
	if err := await("paused-anchor"); err != nil {
		return nil, err
	}
	gen, err := progress.GetCurrentGeneration(ctx)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	streamHex := f.streams["paused-anchor"]
	f.mu.Unlock()
	stream, err := hex.DecodeString(streamHex)
	if err != nil || len(stream) == 0 {
		return nil, errors.New("missing paused fixture stream")
	}
	captured := time.Now()
	// Capture a timestamped request, then hold submission until durable progress has
	// passed it. This reproduces a paused writer without changing host clocks.
	late := session.Query("INSERT INTO regional_fixture.paused_probe (scope,operation,value) VALUES (?,?,?) USING TIMESTAMP ?", pausedScope, "late", "paused-late", captured.UnixMicro()).WithContext(ctx)
	var cursor cdc.Progress
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		cursor, err = guarded.GetProgress(ctx, gen, pausedTable, stream)
		if err != nil {
			return nil, err
		}
		if cursor.LastProcessedRecordTime.Time().After(captured.Add(time.Second)) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-done:
			return nil, fmt.Errorf("reader ended while holding writer: %v", err)
		case <-ticker.C:
		}
	}
	if err := late.Exec(); err != nil {
		return nil, err
	}
	r := &pausedEvidence{CapturedTimestamp: captured.UTC(), CursorBeforeLateWrite: cursor.LastProcessedRecordTime}
	var value string
	if err := session.Query("SELECT value FROM regional_fixture.paused_probe WHERE scope=? AND operation='late'", pausedScope).WithContext(ctx).Scan(&value); err != nil {
		return nil, err
	}
	if value != "paused-late" {
		return nil, errors.New("late base row missing")
	}
	r.BaseRowPresent = true
	iter := session.Query(`SELECT operation,"cdc$time" FROM regional_fixture.paused_probe_scylla_cdc_log WHERE "cdc$stream_id"=? AND "cdc$time">=? AND "cdc$time"<=?`, stream, gocql.MinTimeUUID(captured.Add(-time.Second)), gocql.MaxTimeUUID(captured.Add(time.Second))).WithContext(ctx).Iter()
	var op string
	var at gocql.UUID
	for iter.Scan(&op, &at) {
		if op == "late" {
			r.LateCDCPosition = at
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if r.LateCDCPosition == (gocql.UUID{}) || cdc.CompareTimeUUID(r.LateCDCPosition, r.CursorBeforeLateWrite) >= 0 {
		return nil, errors.New("late log entry was not captured below saved cursor")
	}
	if err := write("fence", "paused-after-late-fence"); err != nil {
		return nil, err
	}
	if err := await("paused-after-late-fence"); err != nil {
		return nil, err
	}
	if err := end(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	missed := f.seen["paused-late"] == 0
	f.mu.Unlock()
	if !missed {
		return nil, errors.New("counterexample did not establish a missed late write")
	}
	r.MissedByCDC = true
	r.FirstRepair, err = reconcileImmutable(ctx, session, store)
	if err != nil {
		return nil, err
	}
	r.SecondRepair, err = reconcileImmutable(ctx, session, store)
	if err != nil {
		return nil, err
	}
	if r.FirstRepair != 1 || r.SecondRepair != 0 {
		return nil, errors.New("late repair was not idempotent")
	}
	if _, err := store.apply(ctx, immutableRow{"late", "conflicting-retry"}); err == nil {
		return nil, errors.New("conflicting immutable retry was accepted")
	}
	if err := session.Query("SELECT value FROM regional_fixture.paused_effects WHERE scope=? AND operation='late'", pausedScope).WithContext(ctx).Scan(&value); err != nil {
		return nil, err
	}
	if value != "paused-late" {
		return nil, errors.New("conflicting retry changed receipt")
	}

	stop, done, err = launchReader(ctx, config, f)
	if err != nil {
		return nil, err
	}
	if err := write("after-repair", "paused-after-repair"); err != nil {
		return nil, err
	}
	if err := await("paused-after-repair"); err != nil {
		return nil, err
	}
	if err := end(); err != nil {
		return nil, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, op := range []string{"anchor", "late", "fence", "after-repair"} {
		if store.applied[op] != 1 {
			return nil, fmt.Errorf("logical effect count for %s: %d", op, store.applied[op])
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) != 3 || f.seen["paused-anchor"] != 1 || f.seen["paused-after-late-fence"] != 1 || f.seen["paused-after-repair"] != 1 {
		return nil, errors.New("unexpected CDC callbacks around late-write repair")
	}
	r.Applied = store.applied
	r.CDCSeen = f.seen
	log.Printf("paused writer: acknowledged base/log row fell below cursor; authoritative partition repair recovered it once; second repair no-op")
	return r, nil
}
