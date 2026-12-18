package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gocql/gocql"
)

var errScanOwner = errors.New("scan ownership or revision changed")

const rangeQuery = "SELECT scope,operation,value FROM regional_fixture.scan_source WHERE token(scope)>=? AND token(scope)<=?"

type tokenRange struct {
	ID           int
	Lower, Upper int64
}

func fixtureRanges() []tokenRange {
	const quarter int64 = 1 << 62
	return []tokenRange{{0, math.MinInt64, -quarter - 1}, {1, -quarter, -1}, {2, 0, quarter - 1}, {3, quarter, math.MaxInt64}}
}

type ownedScanProgress struct {
	session         *gocql.Session
	task            int
	contract, owner string
	epoch           int64
}

func (p *ownedScanProgress) load(ctx context.Context) (scanPosition, error) {
	var pos scanPosition
	var owner string
	var epoch int64
	err := p.session.Query("SELECT revision,pass,state,contract,owner,epoch FROM regional_fixture.range_progress WHERE task=?", p.task).WithContext(ctx).Scan(&pos.Revision, &pos.Pass, &pos.State, &pos.Contract, &owner, &epoch)
	if err != nil {
		return pos, err
	}
	if owner != p.owner || epoch != p.epoch {
		return pos, errScanOwner
	}
	return pos, nil
}
func (p *ownedScanProgress) save(ctx context.Context, old, next scanPosition) error {
	applied, err := p.session.Query("UPDATE regional_fixture.range_progress SET revision=?,pass=?,state=? WHERE task=? IF revision=? AND contract=? AND owner=? AND epoch=?", next.Revision, next.Pass, next.State, p.task, old.Revision, p.contract, p.owner, p.epoch).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return errScanOwner
	}
	return nil
}

// Explicit controller handoff, not an elapsed-time lease or failure detector.
// Every change of owner increments epoch AND revision without altering scan position.
func (p *ownedScanProgress) takeover(ctx context.Context, observed scanPosition, newOwner string) (*ownedScanProgress, error) {
	if newOwner == "" || newOwner == p.owner {
		return nil, errors.New("takeover needs a distinct worker identity")
	}
	applied, err := p.session.Query("UPDATE regional_fixture.range_progress SET owner=?,epoch=?,revision=? WHERE task=? IF revision=? AND contract=? AND owner=? AND epoch=?", newOwner, p.epoch+1, observed.Revision+1, p.task, observed.Revision, p.contract, p.owner, p.epoch).WithContext(ctx).MapScanCAS(map[string]any{})
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, errScanOwner
	}
	return &ownedScanProgress{session: p.session, task: p.task, contract: p.contract, owner: newOwner, epoch: p.epoch + 1}, nil
}
func rangeWorker(session *gocql.Session, p *ownedScanProgress, b tokenRange) *reconciler {
	read, apply := databaseScanIO(session, rangeQuery, []any{b.Lower, b.Upper}, "regional_fixture.range_effects")
	return &reconciler{progress: p, contract: p.contract, read: read, apply: apply}
}

// One bounded page per unfinished range each round. A large partition does not
// monopolize page turns, but a slow query still occupies its timeout in this fixture.
func rangeRound(ctx context.Context, workers []*reconciler, target int64) (int, int, error) {
	pages, effects := 0, 0
	for _, r := range workers {
		pos, err := r.progress.load(ctx)
		if err != nil {
			return pages, effects, err
		}
		if pos.Pass >= target {
			continue
		}
		step, err := r.step(ctx, nil)
		if err != nil {
			return pages, effects, err
		}
		pages++
		effects += step.Applied
	}
	return pages, effects, nil
}

type rangeEvidence struct {
	Ranges                        int     `json:"ranges"`
	SourceRows                    int     `json:"source_rows"`
	CommittedPages                int     `json:"committed_pages"`
	HandoffWinners                int     `json:"competing_handoff_winners"`
	ReplayNewEffects              int     `json:"takeover_page_new_effects"`
	QuietRangesCompletedBeforeHot bool    `json:"other_ranges_finish_while_hot_range_pending"`
	OldWorkerRefused              bool    `json:"old_worker_refused_after_handoff"`
	PositionPreserved             bool    `json:"handoff_preserved_page_position"`
	CompletedPasses               []int64 `json:"completed_passes_per_range"`
	SecondPassNewEffects          int     `json:"second_pass_new_effects"`
}

func rangeRehearsal(parent context.Context, session *gocql.Session) (*rangeEvidence, error) {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	for _, q := range []string{
		"CREATE TABLE regional_fixture.range_progress (task int PRIMARY KEY,revision bigint,pass bigint,state blob,contract text,owner text,epoch bigint,pending_id text,pending_plan blob,completed_id text,completed_plan blob,grant_id text,grant_body blob,job_group text,job_version int,job_lower bigint,job_upper bigint,job_source text,job_target bigint)",
		"CREATE TABLE regional_fixture.range_effects (scope text,operation text,value text,PRIMARY KEY(scope,operation))",
	} {
		if err := session.Query(q).WithContext(ctx).Exec(); err != nil {
			return nil, err
		}
	}
	// All original source rows remain; add a multi-page partition to stress fairness.
	for i := 0; i < 24; i++ {
		if err := session.Query("INSERT INTO regional_fixture.scan_source (scope,operation,value) VALUES ('hot',?,?)", fmt.Sprintf("%03d", i), "hot-row").WithContext(ctx).Exec(); err != nil {
			return nil, err
		}
	}
	var tableID gocql.UUID
	if err := session.Query("SELECT id FROM system_schema.tables WHERE keyspace_name='regional_fixture' AND table_name='scan_source'").Consistency(gocql.One).WithContext(ctx).Scan(&tableID); err != nil {
		return nil, err
	}
	var hotToken int64
	if err := session.Query("SELECT token(scope) FROM regional_fixture.scan_source WHERE scope='hot' LIMIT 1").WithContext(ctx).Scan(&hotToken); err != nil {
		return nil, err
	}
	bounds := fixtureRanges()
	workers := make([]*reconciler, len(bounds))
	hot := -1
	for i, b := range bounds {
		if hotToken >= b.Lower && hotToken <= b.Upper {
			hot = i
		}
		contract := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("v1|protocol=4|page=%d|%s|%s|%d|%d", scanPageSize, tableID, rangeQuery, b.Lower, b.Upper))))
		owner := "worker-a"
		applied, err := session.Query("INSERT INTO regional_fixture.range_progress (task,revision,pass,state,contract,owner,epoch) VALUES (?,0,0,?,?,?,1) IF NOT EXISTS", b.ID, []byte{}, contract, owner).WithContext(ctx).MapScanCAS(map[string]any{})
		if err != nil {
			return nil, err
		}
		if !applied {
			return nil, errors.New("unexpected existing range task")
		}
		workers[i] = rangeWorker(session, &ownedScanProgress{session: session, task: b.ID, contract: contract, owner: owner, epoch: 1}, b)
	}
	if hot < 0 {
		return nil, errors.New("token ranges do not cover hot partition")
	}
	e := &rangeEvidence{Ranges: len(bounds), SourceRows: 37}
	old := workers[hot]
	oldProgress := old.progress.(*ownedScanProgress)
	observed, err := oldProgress.load(ctx)
	if err != nil {
		return nil, err
	}
	var winner *ownedScanProgress
	// Pause the old worker after receipts, race two replacement claims, then let
	// the old worker attempt its checkpoint. Only a matching epoch may commit it.
	_, err = old.step(ctx, func() error {
		type outcome struct {
			p   *ownedScanProgress
			err error
		}
		results := make(chan outcome, 2)
		for _, name := range []string{"worker-b", "worker-c"} {
			go func(name string) { p, err := oldProgress.takeover(ctx, observed, name); results <- outcome{p, err} }(name)
		}
		var handoffErr error
		for i := 0; i < 2; i++ {
			o := <-results
			if o.err == nil {
				e.HandoffWinners++
				winner = o.p
			} else if !errors.Is(o.err, errScanOwner) {
				handoffErr = o.err
			}
		}
		if handoffErr != nil {
			return handoffErr
		}
		if e.HandoffWinners != 1 {
			return errors.New("handoff did not have one winner")
		}
		return nil
	})
	if !errors.Is(err, errScanOwner) || winner == nil {
		return nil, fmt.Errorf("old checkpoint not fenced by takeover: %w", err)
	}
	pos, err := winner.load(ctx)
	if err != nil {
		return nil, err
	}
	if pos.Pass != observed.Pass || !bytes.Equal(pos.State, observed.State) || pos.Revision != observed.Revision+1 {
		return nil, errors.New("handoff changed scan position")
	}
	e.PositionPreserved = true
	workers[hot] = rangeWorker(session, winner, bounds[hot])
	replay, err := workers[hot].step(ctx, nil)
	if err != nil {
		return nil, err
	}
	e.CommittedPages++
	e.ReplayNewEffects = replay.Applied
	if replay.Applied != 0 {
		return nil, errors.New("takeover replay duplicated receipts")
	}
	if _, err = old.step(ctx, nil); !errors.Is(err, errScanOwner) {
		return nil, fmt.Errorf("old worker read not refused: %w", err)
	}
	if err = oldProgress.save(ctx, observed, observed); !errors.Is(err, errScanOwner) {
		return nil, fmt.Errorf("old worker save not refused: %w", err)
	}
	e.OldWorkerRefused = true
	// Five rounds can finish all thirteen small rows even if all share one range;
	// twenty-four hot rows require more than five page turns.
	for i := 0; i < 5; i++ {
		pages, _, err := rangeRound(ctx, workers, 1)
		if err != nil {
			return nil, err
		}
		e.CommittedPages += pages
	}
	for i, r := range workers {
		pos, err := r.progress.load(ctx)
		if err != nil {
			return nil, err
		}
		if (i == hot && pos.Pass != 0) || (i != hot && pos.Pass != 1) {
			return nil, errors.New("large partition monopolized scan rounds")
		}
	}
	e.QuietRangesCompletedBeforeHot = true
	for target := int64(1); target <= 2; target++ {
		complete := false
		for round := 0; round < 40; round++ {
			pages, applied, err := rangeRound(ctx, workers, target)
			if err != nil {
				return nil, err
			}
			e.CommittedPages += pages
			if target == 2 {
				e.SecondPassNewEffects += applied
			}
			if pages == 0 {
				complete = true
				break
			}
		}
		if !complete {
			return nil, errors.New("range pass exceeded work budget")
		}
	}
	if e.SecondPassNewEffects != 0 {
		return nil, errors.New("second range pass created new receipts")
	}
	for _, r := range workers {
		pos, err := r.progress.load(ctx)
		if err != nil {
			return nil, err
		}
		e.CompletedPasses = append(e.CompletedPasses, pos.Pass)
	}
	iter := session.Query("SELECT scope,operation,value FROM regional_fixture.range_effects").WithContext(ctx).Iter()
	var row scanRow
	n := 0
	for iter.Scan(&row.Scope, &row.Operation, &row.Value) {
		n++
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if n != e.SourceRows {
		return nil, fmt.Errorf("range coverage expected %d receipts, got %d", e.SourceRows, n)
	}
	return e, nil
}
