package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"testing"
)

func grantTestJob(t *testing.T) scheduledJob {
	t.Helper()
	j := schedulerTestJobs()[0]
	g := takeoverGrant{Version: 1, Task: j.Task, ID: "50a3f34b-1e69-4da3-b8cd-ff3ec07fbbed", Before: j.Row.Snapshot}
	body, err := encodeGrant(g)
	if err != nil {
		t.Fatal(err)
	}
	j.Row.GrantID = g.ID
	j.Row.Grant = body
	return j
}
func TestTakeoverGrantBindsExactTaskAndSavedState(t *testing.T) {
	tests := map[string]func(*scheduledJob){
		"valid":            func(*scheduledJob) {},
		"revision changed": func(j *scheduledJob) { j.Row.Snapshot.Position.Revision++ },
		"owner changed":    func(j *scheduledJob) { j.Row.Snapshot.Owner = "another-worker" },
		"epoch changed":    func(j *scheduledJob) { j.Row.Snapshot.Epoch++ },
		"pass changed":     func(j *scheduledJob) { j.Row.Snapshot.Position.Pass++ },
		"cursor changed":   func(j *scheduledJob) { j.Row.Snapshot.Position.State = []byte("new-position") },
		"wrong task":       func(j *scheduledJob) { j.Task++ },
		"wrong contract":   func(j *scheduledJob) { j.Source = "recreated-source" },
		"wrong id":         func(j *scheduledJob) { j.Row.GrantID = "4cfcc574-f713-4bcc-a7a0-7b501a867206" },
		"missing body":     func(j *scheduledJob) { j.Row.Grant = nil },
		"orphan body":      func(j *scheduledJob) { j.Row.GrantID = "" },
		"pending plan":     func(j *scheduledJob) { j.Row.PendingID = "pending" },
		"completed plan":   func(j *scheduledJob) { j.Row.Completed = []byte("completed") },
		"oversized":        func(j *scheduledJob) { j.Row.Grant = bytes.Repeat([]byte("x"), planBudget+1) },
		"trailing":         func(j *scheduledJob) { j.Row.Grant = append(j.Row.Grant, []byte(" {}")...) },
		"unknown field": func(j *scheduledJob) {
			j.Row.Grant = append(j.Row.Grant[:len(j.Row.Grant)-1], []byte(",\"Deadline\":0}")...)
		},
		"unsupported version": func(j *scheduledJob) {
			var g takeoverGrant
			if err := json.Unmarshal(j.Row.Grant, &g); err != nil {
				t.Fatal(err)
			}
			g.Version++
			j.Row.Grant, _ = json.Marshal(g)
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			j := grantTestJob(t)
			mutate(&j)
			_, err := observedGrant(j)
			if (err == nil) != (name == "valid") {
				t.Fatalf("unexpected grant validation: %v", err)
			}
		})
	}
	j := schedulerTestJobs()[0]
	if _, err := observedGrant(j); !errors.Is(err, errTakeoverNotAuthorized) {
		t.Fatal("missing authority did not refuse")
	}
}
func TestTakeoverGrantRejectsUnusableProgress(t *testing.T) {
	for _, field := range []string{"revision", "epoch", "pass"} {
		t.Run(field, func(t *testing.T) {
			j := grantTestJob(t)
			g, err := observedGrant(j)
			if err != nil {
				t.Fatal(err)
			}
			switch field {
			case "revision":
				g.Before.Position.Revision = math.MaxInt64
			case "epoch":
				g.Before.Epoch = math.MaxInt64
			case "pass":
				g.Before.Position.Pass = math.MaxInt64
			}
			if _, err := encodeGrant(g); err == nil {
				t.Fatal("accepted overflow-prone handoff")
			}
		})
	}
}
