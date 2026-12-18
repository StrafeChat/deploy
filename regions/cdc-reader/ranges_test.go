package main

import (
	"context"
	"math"
	"testing"
)

func TestFixtureRangesCoverRingExactlyOnce(t *testing.T) {
	ranges := fixtureRanges()
	if len(ranges) != 4 || ranges[0].Lower != math.MinInt64 || ranges[len(ranges)-1].Upper != math.MaxInt64 {
		t.Fatal("missing ring endpoints")
	}
	for i, r := range ranges {
		if r.ID != i || r.Lower > r.Upper {
			t.Fatal("invalid range")
		}
		if i > 0 && ranges[i-1].Upper+1 != r.Lower {
			t.Fatal("gap or overlap between ranges")
		}
		for _, point := range []int64{r.Lower, r.Upper} {
			owners := 0
			for _, candidate := range ranges {
				if point >= candidate.Lower && point <= candidate.Upper {
					owners++
				}
			}
			if owners != 1 {
				t.Fatalf("boundary %d belongs to %d ranges", point, owners)
			}
		}
	}
}
func TestRangeRoundsGiveEachUnfinishedRangeOnePage(t *testing.T) {
	workers := make([]*reconciler, 4)
	calls := make([]int, 4)
	for i := range workers {
		p := &fakeScanProgress{pos: scanPosition{Contract: "same"}}
		workers[i] = &reconciler{progress: p, contract: "same", read: func(context.Context, []byte) (scanPage, error) {
			calls[i]++
			if i == 0 {
				return scanPage{Next: []byte{byte(calls[i])}}, nil
			}
			return scanPage{}, nil
		}}
	}
	for round := 1; round <= 5; round++ {
		if _, _, err := rangeRound(context.Background(), workers, 1); err != nil {
			t.Fatal(err)
		}
		if calls[0] != round {
			t.Fatal("large range received extra turns")
		}
		for i := 1; i < 4; i++ {
			if calls[i] != 1 {
				t.Fatal("completed range was polled again")
			}
		}
	}
}
