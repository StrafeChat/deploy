package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/gocql/gocql"
)

const scanQuery = "SELECT scope,operation,value FROM regional_fixture.scan_source"
const scanPageSize = 3

// This full-ring fixture is deliberately one sequential task, not a production
// scheduler. A pass is not a snapshot. Repeating passes is essential for late rows.
type scanRow struct{ Scope, Operation, Value string }
type scanPosition struct {
	Revision, Pass int64
	State          []byte
	Contract       string
}
type scanProgress interface {
	load(context.Context) (scanPosition, error)
	save(context.Context, scanPosition, scanPosition) error
}
type scanPage struct {
	Rows []scanRow
	Next []byte
}
type scanStepResult struct {
	Rows, Applied int
	Completed     bool
}
type reconciler struct {
	progress scanProgress
	contract string
	read     func(context.Context, []byte) (scanPage, error)
	apply    func(context.Context, scanRow) (bool, error)
}

func (r *reconciler) step(ctx context.Context, beforeSave func() error) (scanStepResult, error) {
	var result scanStepResult
	pos, err := r.progress.load(ctx)
	if err != nil {
		return result, err
	}
	if pos.Contract != r.contract || pos.Revision < 0 || pos.Pass < 0 {
		return result, errors.New("incompatible or invalid scan progress; refuse cursor reuse")
	}
	page, err := r.read(ctx, pos.State)
	if err != nil {
		return result, err
	}
	// A page size is a server hint. Refuse an oversized page before any effects.
	if len(page.Rows) > 16 || (len(page.Next) > 0 && bytes.Equal(page.Next, pos.State)) {
		return result, errors.New("scan page exceeds budget or makes no progress")
	}
	for _, row := range page.Rows {
		applied, err := r.apply(ctx, row)
		if err != nil {
			return result, err
		}
		result.Rows++
		if applied {
			result.Applied++
		}
	}
	if beforeSave != nil {
		if err := beforeSave(); err != nil {
			return result, err
		}
	}
	next := scanPosition{Revision: pos.Revision + 1, Pass: pos.Pass, State: page.Next, Contract: r.contract}
	if len(page.Next) == 0 {
		next.Pass++
		result.Completed = true
	}
	// All effects precede CAS progress. A crash/uncertain CAS may repeat effects.
	if err := r.progress.save(ctx, pos, next); err != nil {
		return result, err
	}
	return result, nil
}

type databaseScanProgress struct {
	session  *gocql.Session
	contract string
}

func (p *databaseScanProgress) load(ctx context.Context) (scanPosition, error) {
	var pos scanPosition
	err := p.session.Query("SELECT revision,pass,state,contract FROM regional_fixture.scan_progress WHERE task='full-ring' ").WithContext(ctx).Scan(&pos.Revision, &pos.Pass, &pos.State, &pos.Contract)
	return pos, err
}
func (p *databaseScanProgress) save(ctx context.Context, old, next scanPosition) error {
	applied, err := p.session.Query("UPDATE regional_fixture.scan_progress SET revision=?,pass=?,state=? WHERE task='full-ring' IF revision=? AND contract=?", next.Revision, next.Pass, next.State, old.Revision, p.contract).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("stale scan worker or changed contract")
	}
	return nil
}

func newDatabaseReconciler(ctx context.Context, session *gocql.Session) (*reconciler, error) {
	var tableID gocql.UUID
	// Schema metadata is local; data, receipts and progress remain QUORUM/SERIAL.
	if err := session.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&tableID); err != nil {
		return nil, err
	}
	contract := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("v1|protocol=4|page=%d|%s|%s", scanPageSize, tableID, scanQuery))))
	_, err := session.Query("INSERT INTO regional_fixture.scan_progress (task,revision,pass,state,contract) VALUES ('full-ring',0,0,?,?) IF NOT EXISTS", []byte{}, contract).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return nil, err
	}
	p := &databaseScanProgress{session: session, contract: contract}
	r := &reconciler{progress: p, contract: contract}
	r.read, r.apply = databaseScanIO(session, scanQuery, nil, "regional_fixture.scan_effects")
	return r, nil
}

type scanEvidence struct {
	SourcePartitions          int   `json:"source_partitions"`
	Pages                     int   `json:"committed_pages"`
	RepeatedPageNewEffects    int   `json:"repeated_page_new_effects"`
	FirstPassReceipts         int   `json:"first_pass_receipts"`
	SecondPassNewEffects      int   `json:"second_pass_new_effects"`
	ThirdPassNewEffects       int   `json:"third_pass_new_effects"`
	CompletedPasses           int64 `json:"completed_passes"`
	CrashProgressUnchanged    bool  `json:"effect_before_progress_failure_kept_cursor"`
	StaleProgressRefused      bool  `json:"stale_worker_progress_refused"`
	ContractMismatchRefused   bool  `json:"incompatible_cursor_refused"`
	LateRowMissedThenRepaired bool  `json:"row_behind_cursor_repaired_next_pass"`
}

func recurringScan(parent context.Context, session *gocql.Session) (*scanEvidence, error) {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	for _, q := range []string{
		"CREATE TABLE regional_fixture.scan_source (scope text,operation text,value text,PRIMARY KEY(scope,operation))",
		"CREATE TABLE regional_fixture.scan_effects (scope text,operation text,value text,PRIMARY KEY(scope,operation))",
		"CREATE TABLE regional_fixture.scan_progress (task text PRIMARY KEY,revision bigint,pass bigint,state blob,contract text)",
	} {
		if err := session.Query(q).WithContext(ctx).Exec(); err != nil {
			return nil, err
		}
	}
	for i := 0; i < 12; i++ {
		if err := session.Query("INSERT INTO regional_fixture.scan_source (scope,operation,value) VALUES (?,?,?)", fmt.Sprintf("scope-%02d", i), "middle", "original").WithContext(ctx).Exec(); err != nil {
			return nil, err
		}
	}
	r, err := newDatabaseReconciler(ctx, session)
	if err != nil {
		return nil, err
	}
	e := &scanEvidence{SourcePartitions: 12}
	// The controller examines a page only to place a late row behind its cursor.
	// The reconciler itself has no list of partitions or expected operations.
	first, err := r.read(ctx, nil)
	if err != nil {
		return nil, err
	}
	if len(first.Rows) < 2 || len(first.Next) == 0 {
		return nil, errors.New("fixture must have multiple pages")
	}
	if _, err = r.step(ctx, nil); err != nil {
		return nil, err
	}
	e.Pages++
	checkpoint, err := r.progress.load(ctx)
	if err != nil {
		return nil, err
	}
	late := scanRow{Scope: first.Rows[0].Scope, Operation: "before-middle", Value: "late-behind-cursor"}
	if err = session.Query("INSERT INTO regional_fixture.scan_source (scope,operation,value) VALUES (?,?,?)", late.Scope, late.Operation, late.Value).WithContext(ctx).Exec(); err != nil {
		return nil, err
	}
	crash := errors.New("injected stop after all page effects before progress")
	partial, err := r.step(ctx, func() error { return crash })
	if !errors.Is(err, crash) || partial.Applied == 0 {
		return nil, errors.New("effect-before-progress interruption was not exercised")
	}
	after, err := r.progress.load(ctx)
	if err != nil {
		return nil, err
	}
	if after.Revision != checkpoint.Revision || !bytes.Equal(after.State, checkpoint.State) {
		return nil, errors.New("failed page advanced progress")
	}
	e.CrashProgressUnchanged = true
	// Recreate the scanner and load its opaque position from Scylla, not memory.
	r, err = newDatabaseReconciler(ctx, session)
	if err != nil {
		return nil, err
	}
	repeated, err := r.step(ctx, nil)
	if err != nil {
		return nil, err
	}
	e.Pages++
	e.RepeatedPageNewEffects = repeated.Applied
	if repeated.Applied != 0 || repeated.Rows != partial.Rows {
		return nil, errors.New("interrupted page did not replay idempotently")
	}
	// Old workers may repeat idempotent effects, but cannot overwrite newer progress.
	if err = r.progress.save(ctx, checkpoint, checkpoint); err == nil {
		return nil, errors.New("stale worker overwrote scan progress")
	}
	e.StaleProgressRefused = true
	runPass := func(target int64) (int, error) {
		applied := 0
		for i := 0; i < 40; i++ {
			pos, err := r.progress.load(ctx)
			if err != nil {
				return applied, err
			}
			if pos.Pass >= target {
				return applied, nil
			}
			step, err := r.step(ctx, nil)
			if err != nil {
				return applied, err
			}
			e.Pages++
			applied += step.Applied
		}
		return applied, errors.New("scan exceeded fixture page budget")
	}
	if _, err = runPass(1); err != nil {
		return nil, err
	}
	var value string
	if err = session.Query("SELECT value FROM regional_fixture.scan_effects WHERE scope=? AND operation=?", late.Scope, late.Operation).WithContext(ctx).Scan(&value); !errors.Is(err, gocql.ErrNotFound) {
		return nil, fmt.Errorf("late row should be behind first pass cursor: %v", err)
	}
	count := func() (int, error) {
		iter := session.Query("SELECT scope,operation FROM regional_fixture.scan_effects").WithContext(ctx).Iter()
		var scope, op string
		n := 0
		for iter.Scan(&scope, &op) {
			n++
		}
		return n, iter.Close()
	}
	e.FirstPassReceipts, err = count()
	if err != nil {
		return nil, err
	}
	if e.FirstPassReceipts != 12 {
		return nil, errors.New("first pass did not discover all source partitions")
	}
	e.SecondPassNewEffects, err = runPass(2)
	if err != nil {
		return nil, err
	}
	e.ThirdPassNewEffects, err = runPass(3)
	if err != nil {
		return nil, err
	}
	if e.SecondPassNewEffects != 1 || e.ThirdPassNewEffects != 0 {
		return nil, errors.New("recurring pass failed to converge")
	}
	if err = session.Query("SELECT value FROM regional_fixture.scan_effects WHERE scope=? AND operation=?", late.Scope, late.Operation).WithContext(ctx).Scan(&value); err != nil {
		return nil, err
	}
	if value != late.Value {
		return nil, errors.New("late row receipt differs")
	}
	e.LateRowMissedThenRepaired = true
	if n, err := count(); err != nil || n != 13 {
		return nil, fmt.Errorf("expected 13 final receipts, got %d: %v", n, err)
	}
	pos, err := r.progress.load(ctx)
	if err != nil {
		return nil, err
	}
	e.CompletedPasses = pos.Pass
	// A query/schema/protocol contract mismatch refuses before reading or effects.
	wrong := *r
	wrong.contract = "different-query-contract"
	if _, err = wrong.step(ctx, nil); err == nil {
		return nil, errors.New("incompatible cursor was accepted")
	}
	e.ContractMismatchRefused = true
	log.Printf("recurring scan: discovered 12 partitions; resumed interrupted page; next pass repaired late row; third pass added nothing")
	return e, nil
}

// Internal fixture queries and receipt table names only; never caller-controlled SQL.
func databaseScanIO(session *gocql.Session, query string, args []any, receiptTable string) (func(context.Context, []byte) (scanPage, error), func(context.Context, scanRow) (bool, error)) {
	read := func(ctx context.Context, state []byte) (scanPage, error) {
		iter := session.Query(query, args...).WithContext(ctx).PageSize(scanPageSize).PageState(state).Iter()
		page := scanPage{Next: bytes.Clone(iter.PageState())}
		var row scanRow
		for iter.Scan(&row.Scope, &row.Operation, &row.Value) {
			page.Rows = append(page.Rows, row)
			if len(page.Rows) > 16 {
				_ = iter.Close()
				return scanPage{}, errors.New("scan page row budget exceeded")
			}
		}
		if err := iter.Close(); err != nil {
			return scanPage{}, err
		}
		return page, nil
	}
	apply := func(ctx context.Context, row scanRow) (bool, error) {
		previous := map[string]any{}
		applied, err := session.Query("INSERT INTO "+receiptTable+" (scope,operation,value) VALUES (?,?,?) IF NOT EXISTS", row.Scope, row.Operation, row.Value).WithContext(ctx).MapScanCAS(previous)
		if err != nil {
			return false, err
		}
		if !applied && previous["value"] != row.Value {
			return false, errors.New("immutable scanned operation conflicts with existing receipt")
		}
		return applied, nil
	}
	return read, apply
}
