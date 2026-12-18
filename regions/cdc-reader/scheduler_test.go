package main

import "testing"

func schedulerTestJobs() []scheduledJob {
	var jobs []scheduledJob
	for i, b := range fixtureRanges() {
		j := scheduledJob{Task: 1000 + i, Version: 1, Group: "ec3d6c50-e4ca-43b8-96b9-f342dce70431", Source: "60615713-f080-4cca-a5ca-065803042ea0", Lower: b.Lower, Upper: b.Upper, Target: 2}
		j.Row.Snapshot = ownedSnapshot{Owner: "old-worker", Epoch: 1, Position: scanPosition{Contract: scheduledContract(j)}}
		jobs = append(jobs, j)
	}
	return jobs
}
func TestScheduledDiscoveryRejectsIncompleteOrIncompatibleCampaign(t *testing.T) {
	tests := map[string]func([]scheduledJob) []scheduledJob{
		"valid":               func(j []scheduledJob) []scheduledJob { return j },
		"missing range":       func(j []scheduledJob) []scheduledJob { return j[1:] },
		"gap":                 func(j []scheduledJob) []scheduledJob { j[1].Lower++; return j },
		"overlap":             func(j []scheduledJob) []scheduledJob { j[1].Lower--; return j },
		"duplicate task":      func(j []scheduledJob) []scheduledJob { j[1].Task = j[0].Task; return j },
		"wrong source":        func(j []scheduledJob) []scheduledJob { j[1].Source = "recreated-table"; return j },
		"mixed target":        func(j []scheduledJob) []scheduledJob { j[1].Target++; return j },
		"unsupported version": func(j []scheduledJob) []scheduledJob { j[1].Version++; return j },
		"past target":         func(j []scheduledJob) []scheduledJob { j[1].Row.Snapshot.Position.Pass = 3; return j },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			jobs := schedulerTestJobs()
			group, source := jobs[0].Group, jobs[0].Source
			jobs = mutate(jobs)
			// Rebind contracts so metadata/coverage checks must reject bad groups themselves.
			for i := range jobs {
				jobs[i].Row.Snapshot.Position.Contract = scheduledContract(jobs[i])
			}
			err := validateScheduledGroup(jobs, group, source)
			if (err == nil) != (name == "valid") {
				t.Fatalf("unexpected validation: %v", err)
			}
		})
	}
	jobs := schedulerTestJobs()
	jobs[0].Row.Snapshot.Position.Contract = "stale-contract"
	if validateScheduledGroup(jobs, jobs[0].Group, jobs[0].Source) == nil {
		t.Fatal("accepted incompatible saved cursor")
	}
}
func TestScheduledTurnsSurviveRediscoveryAndSkipFinishedJobs(t *testing.T) {
	jobs := schedulerTestJobs()
	// The least-revised task is already finished and must never be reclaimed.
	jobs[0].Row.Snapshot.Position.Pass = 2
	for turn := 0; turn < 9; turn++ {
		chosen, ok := nextScheduledJob(jobs)
		if !ok || chosen == 0 {
			t.Fatal("lost unfinished work or selected finished job")
		}
		jobs[chosen].Row.Snapshot.Position.Revision++
		// Database rediscovery may reorder rows; there is no in-memory round cursor.
		jobs[1], jobs[3] = jobs[3], jobs[1]
	}
	for _, j := range jobs[1:] {
		if j.Row.Snapshot.Position.Revision != 3 {
			t.Fatal("stable unfinished jobs did not receive turns")
		}
	}
	for i := range jobs {
		jobs[i].Row.Snapshot.Position.Pass = jobs[i].Target
	}
	if _, ok := nextScheduledJob(jobs); ok {
		t.Fatal("restarted completed campaign")
	}
}
