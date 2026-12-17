package main

import (
	"context"
	"errors"
	"testing"
)

type fakeScanProgress struct {
	pos              scanPosition
	loadErr, saveErr error
	saves            int
}

func (p *fakeScanProgress) load(context.Context) (scanPosition, error) { return p.pos, p.loadErr }
func (p *fakeScanProgress) save(_ context.Context, _, next scanPosition) error {
	p.saves++
	if p.saveErr != nil {
		return p.saveErr
	}
	p.pos = next
	return nil
}

func TestReconciliationFailureNeverAdvancesOrSkipsEffects(t *testing.T) {
	failure := errors.New("unavailable")
	for _, tc := range []struct {
		name                                 string
		loadErr, readErr, effectErr, saveErr error
		wrongContract, crash                 bool
		wantReads, wantEffects, wantSaves    int
	}{
		{name: "progress uncertainty", loadErr: failure},
		{name: "incompatible paging contract", wrongContract: true},
		{name: "page fails after partial read", readErr: failure, wantReads: 1},
		{name: "receipt uncertainty", effectErr: failure, wantReads: 1, wantEffects: 1},
		{name: "crash after receipt", crash: true, wantReads: 1, wantEffects: 1},
		{name: "progress CAS uncertainty", saveErr: failure, wantReads: 1, wantEffects: 1, wantSaves: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &fakeScanProgress{pos: scanPosition{Revision: 7, State: []byte("old"), Contract: "v1"}, loadErr: tc.loadErr, saveErr: tc.saveErr}
			reads, effects := 0, 0
			r := &reconciler{progress: p, contract: "v1", read: func(context.Context, []byte) (scanPage, error) {
				reads++
				return scanPage{Rows: []scanRow{{Scope: "somewhere"}}, Next: []byte("next")}, tc.readErr
			}, apply: func(context.Context, scanRow) (bool, error) { effects++; return true, tc.effectErr }}
			if tc.wrongContract {
				r.contract = "v2"
			}
			var hook func() error
			if tc.crash {
				hook = func() error { return failure }
			}
			if _, err := r.step(context.Background(), hook); err == nil {
				t.Fatal("failure accepted")
			}
			if reads != tc.wantReads || effects != tc.wantEffects || p.saves != tc.wantSaves {
				t.Fatalf("reads=%d effects=%d saves=%d", reads, effects, p.saves)
			}
			if p.pos.Revision != 7 || string(p.pos.State) != "old" {
				t.Fatal("uncertain page advanced durable progress")
			}
		})
	}
}
func TestReconciliationEmptyIntermediatePageIsNotEnd(t *testing.T) {
	p := &fakeScanProgress{pos: scanPosition{Contract: "v1"}}
	r := &reconciler{progress: p, contract: "v1", read: func(context.Context, []byte) (scanPage, error) { return scanPage{Next: []byte("next")}, nil }}
	result, err := r.step(context.Background(), nil)
	if err != nil || result.Completed || p.pos.Pass != 0 || string(p.pos.State) != "next" {
		t.Fatalf("empty intermediate page terminated pass: %+v %v", p.pos, err)
	}
	r.read = func(context.Context, []byte) (scanPage, error) { return scanPage{}, nil }
	result, err = r.step(context.Background(), nil)
	if err != nil || !result.Completed || p.pos.Pass != 1 || len(p.pos.State) != 0 {
		t.Fatalf("last page did not reset for next pass: %+v %v", p.pos, err)
	}
}
func TestReconciliationBadPageRefusesBeforeEffects(t *testing.T) {
	for _, page := range []scanPage{{Rows: make([]scanRow, 17)}, {Next: []byte("old")}} {
		p := &fakeScanProgress{pos: scanPosition{State: []byte("old"), Contract: "v1"}}
		effects := 0
		r := &reconciler{progress: p, contract: "v1", read: func(context.Context, []byte) (scanPage, error) { return page, nil }, apply: func(context.Context, scanRow) (bool, error) { effects++; return true, nil }}
		if _, err := r.step(context.Background(), nil); err == nil || effects != 0 || p.saves != 0 {
			t.Fatal("bad page performed effects or advanced progress")
		}
	}
}
