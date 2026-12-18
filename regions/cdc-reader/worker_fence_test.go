package main

import (
	"errors"
	"strings"
	"testing"
)

func stoppedTestWorker() (workerTarget, containerObservation) {
	target := workerTarget{Container: strings.Repeat("a", 64), Rehearsal: "strafe-regional-test", Owner: "specific-worker-generation", Task: 118, Epoch: 2}
	o := containerObservation{ID: target.Container, Restart: "no", Labels: map[string]string{"strafe.regional-rehearsal": target.Rehearsal, "strafe.worker-owner": target.Owner, "strafe.worker-task": "118", "strafe.worker-epoch": "2"}}
	o.State.Status = "exited"
	o.State.StartedAt = "2026-12-18T00:00:00Z"
	o.State.FinishedAt = "2026-12-18T00:01:00Z"
	return target, o
}
func TestStopProofRequiresExactStoppedGenerationAndNoRestart(t *testing.T) {
	tests := map[string]func(*workerTarget, *containerObservation){
		"valid":                   func(*workerTarget, *containerObservation) {},
		"still running":           func(_ *workerTarget, o *containerObservation) { o.State.Running = true },
		"live pid":                func(_ *workerTarget, o *containerObservation) { o.State.Pid = 123 },
		"paused":                  func(_ *workerTarget, o *containerObservation) { o.State.Status = "paused" },
		"created never started":   func(_ *workerTarget, o *containerObservation) { o.State.Status = "created" },
		"missing start":           func(_ *workerTarget, o *containerObservation) { o.State.StartedAt = "" },
		"zero start":              func(_ *workerTarget, o *containerObservation) { o.State.StartedAt = "0001-01-01T00:00:00Z" },
		"missing exit":            func(_ *workerTarget, o *containerObservation) { o.State.FinishedAt = "" },
		"zero exit":               func(_ *workerTarget, o *containerObservation) { o.State.FinishedAt = "0001-01-01T00:00:00Z" },
		"auto restart":            func(_ *workerTarget, o *containerObservation) { o.Restart = "always" },
		"retry restart":           func(_ *workerTarget, o *containerObservation) { o.Restart = "on-failure" },
		"container name":          func(target *workerTarget, _ *containerObservation) { target.Container = "worker-name" },
		"different container":     func(_ *workerTarget, o *containerObservation) { o.ID = strings.Repeat("b", 64) },
		"outside rehearsal":       func(target *workerTarget, _ *containerObservation) { target.Rehearsal = "production" },
		"missing rehearsal label": func(_ *workerTarget, o *containerObservation) { delete(o.Labels, "strafe.regional-rehearsal") },
		"wrong owner":             func(_ *workerTarget, o *containerObservation) { o.Labels["strafe.worker-owner"] = "other-worker" },
		"wrong epoch":             func(_ *workerTarget, o *containerObservation) { o.Labels["strafe.worker-epoch"] = "3" },
		"wrong task":              func(_ *workerTarget, o *containerObservation) { o.Labels["strafe.worker-task"] = "119" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			target, o := stoppedTestWorker()
			mutate(&target, &o)
			proof, err := stoppedObservation(target, o)
			if (err == nil) != (name == "valid") {
				t.Fatalf("unexpected stop verification: %v", err)
			}
			if err != nil && proof.verified {
				t.Fatal("failed stop produced authority")
			}
		})
	}
}
func TestStopProofCannotAuthorizeDifferentJobOrGeneration(t *testing.T) {
	target, o := stoppedTestWorker()
	proof, err := stoppedObservation(target, o)
	if err != nil {
		t.Fatal(err)
	}
	j := scheduledJob{Task: 118, Row: durablePlanRow{Snapshot: ownedSnapshot{Owner: target.Owner, Epoch: 2}}}
	if err := verifyStopForJob(j, proof); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(verifyStopForJob(j, verifiedWorkerStop{}), errWorkerNotStopped) {
		t.Fatal("missing proof authorized grant")
	}
	for _, field := range []string{"task", "owner", "epoch"} {
		t.Run(field, func(t *testing.T) {
			changed := j
			switch field {
			case "task":
				changed.Task++
			case "owner":
				changed.Row.Snapshot.Owner = "other-generation"
			case "epoch":
				changed.Row.Snapshot.Epoch++
			}
			if !errors.Is(verifyStopForJob(changed, proof), errFenceTarget) {
				t.Fatal("proof transferred to different generation")
			}
		})
	}
}
