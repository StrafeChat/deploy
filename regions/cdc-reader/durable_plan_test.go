package main

import (
	"encoding/json"
	"testing"
)

func exampleDurablePlan() durablePlan {
	return durablePlan{Version: 1, Task: 102, ID: "00000000-0000-4000-8000-000000000001", Transition: exampleTransition()}
}
func TestStoredPlanRecoveryRefusesCorruptionAndSupersededOwnership(t *testing.T) {
	p := exampleDurablePlan()
	body, err := encodePlan(p)
	if err != nil {
		t.Fatal(err)
	}
	pending := durablePlanRow{Snapshot: p.Transition.Before, PendingID: p.ID, Pending: body}
	completed := durablePlanRow{Snapshot: p.Transition.After, CompletedID: p.ID, Completed: body}
	for _, row := range []durablePlanRow{pending, completed} {
		plan, isPending, err := storedPlan(row, 102, "q1")
		if err != nil || plan.ID != p.ID || isPending != (row.PendingID != "") {
			t.Fatalf("valid persisted recovery refused: %v", err)
		}
	}
	both := pending
	both.CompletedID = p.ID
	both.Completed = body
	mismatch := pending
	mismatch.PendingID = "other-id"
	moved := pending
	moved.Snapshot.Owner = "new-owner"
	missing := pending
	missing.Pending = nil
	unfinished := completed
	unfinished.Snapshot = p.Transition.Before
	orphan := pending
	orphan.PendingID = ""
	for _, row := range []durablePlanRow{both, mismatch, moved, missing, unfinished, orphan} {
		if _, _, err := storedPlan(row, 102, "q1"); err == nil {
			t.Fatal("corrupt or superseded plan accepted")
		}
	}
	if _, _, err := storedPlan(pending, 103, "q1"); err == nil {
		t.Fatal("plan accepted for another task")
	}
	if _, _, err := storedPlan(pending, 102, "query-v2"); err == nil {
		t.Fatal("plan accepted after source contract changed")
	}
}
func TestDurablePlanParsingBoundsAndVersionAreEnforced(t *testing.T) {
	p := exampleDurablePlan()
	body, err := encodePlan(p)
	if err != nil {
		t.Fatal(err)
	}
	unknown := append([]byte(`{"Unknown":true,`), body[1:]...)
	for _, data := range [][]byte{nil, make([]byte, planBudget+1), unknown, append(append([]byte{}, body...), []byte(` {}`)...)} {
		if _, err := decodePlan(data, 102, "q1"); err == nil {
			t.Fatal("invalid durable data accepted")
		}
	}
	p.Version = 2
	data, _ := json.Marshal(p)
	if _, err := decodePlan(data, 102, "q1"); err == nil {
		t.Fatal("unknown plan version accepted")
	}
	p = exampleDurablePlan()
	p.Transition.After.Position.State = make([]byte, planBudget)
	if _, err := encodePlan(p); err == nil {
		t.Fatal("oversized serialized cursor plan accepted")
	}
}
