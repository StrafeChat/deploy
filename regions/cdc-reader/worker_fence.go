package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/gocql/gocql"
)

var errWorkerNotStopped = errors.New("worker exit is not verified")
var errFenceTarget = errors.New("worker fencing target does not match owned generation")

type workerTarget struct {
	Container, Rehearsal, Owner string
	Task                        int
	Epoch                       int64
}
type containerObservation struct {
	ID    string `json:"id"`
	State struct {
		Running               bool
		Pid                   int
		Status                string
		ExitCode              int
		StartedAt, FinishedAt string
	} `json:"state"`
	Restart  string                     `json:"restart"`
	Labels   map[string]string          `json:"labels"`
	Networks map[string]json.RawMessage `json:"networks"`
}
type verifiedWorkerStop struct {
	target   workerTarget
	started  string
	verified bool
}
type workerStopper interface {
	Stop(context.Context, workerTarget) (verifiedWorkerStop, error)
}
type dockerWorkerStopper struct{}

func validateFenceTarget(t workerTarget, o containerObservation) error {
	id, err := hex.DecodeString(t.Container)
	if err != nil || len(id) != 32 || len(t.Container) != 64 || strings.ToLower(t.Container) != t.Container || !strings.HasPrefix(t.Rehearsal, "strafe-regional-") || t.Task != 118 || t.Epoch < 1 || t.Owner == "" {
		return errFenceTarget
	}
	if o.ID != t.Container || o.Restart != "no" || o.Labels["strafe.regional-rehearsal"] != t.Rehearsal || o.Labels["strafe.worker-owner"] != t.Owner || o.Labels["strafe.worker-task"] != strconv.Itoa(t.Task) || o.Labels["strafe.worker-epoch"] != strconv.FormatInt(t.Epoch, 10) {
		return errFenceTarget
	}
	return nil
}
func stoppedObservation(t workerTarget, o containerObservation) (verifiedWorkerStop, error) {
	if err := validateFenceTarget(t, o); err != nil {
		return verifiedWorkerStop{}, err
	}
	if o.State.Running || o.State.Pid != 0 || o.State.Status != "exited" || o.State.StartedAt == "" || strings.HasPrefix(o.State.StartedAt, "0001-") || o.State.FinishedAt == "" || strings.HasPrefix(o.State.FinishedAt, "0001-") {
		return verifiedWorkerStop{}, errWorkerNotStopped
	}
	return verifiedWorkerStop{target: t, started: o.State.StartedAt, verified: true}, nil
}
func verifyStopForJob(j scheduledJob, proof verifiedWorkerStop) error {
	if !proof.verified || proof.started == "" {
		return errWorkerNotStopped
	}
	if proof.target.Task != j.Task || proof.target.Owner != j.Row.Snapshot.Owner || proof.target.Epoch != j.Row.Snapshot.Epoch {
		return errFenceTarget
	}
	return nil
}

// This adapter is deliberately restricted to one labelled disposable fixture
// task. It does not stop production containers or infer death from connectivity.
func dockerOutput(ctx context.Context, args ...string) ([]byte, error) {
	body, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return nil, fmt.Errorf("disposable docker %s: %w", args[0], err)
	}
	return body, nil
}
func inspectWorker(ctx context.Context, t workerTarget) (containerObservation, error) {
	format := `{"id":{{json .Id}},"state":{{json .State}},"restart":{{json .HostConfig.RestartPolicy.Name}},"labels":{{json .Config.Labels}},"networks":{{json .NetworkSettings.Networks}}}`
	body, err := dockerOutput(ctx, "inspect", "--type", "container", "--format", format, t.Container)
	if err != nil {
		return containerObservation{}, err
	}
	var o containerObservation
	if err := json.Unmarshal(body, &o); err != nil {
		return o, err
	}
	return o, validateFenceTarget(t, o)
}
func (dockerWorkerStopper) Stop(ctx context.Context, t workerTarget) (verifiedWorkerStop, error) {
	before, err := inspectWorker(ctx, t)
	if err != nil {
		return verifiedWorkerStop{}, err
	}
	if !before.State.Running {
		return verifiedWorkerStop{}, errWorkerNotStopped
	}
	if _, err := dockerOutput(ctx, "stop", "--time", "1", t.Container); err != nil {
		return verifiedWorkerStop{}, err
	}
	body, err := dockerOutput(ctx, "wait", t.Container)
	if err != nil {
		return verifiedWorkerStop{}, err
	}
	exit, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil {
		return verifiedWorkerStop{}, err
	}
	after, err := inspectWorker(ctx, t)
	if err != nil {
		return verifiedWorkerStop{}, err
	}
	if after.State.StartedAt != before.State.StartedAt || after.State.ExitCode != exit {
		return verifiedWorkerStop{}, errFenceTarget
	}
	return stoppedObservation(t, after)
}
func issueGrantAfterVerifiedStop(ctx context.Context, s *gocql.Session, j scheduledJob, proof verifiedWorkerStop) error {
	if err := verifyStopForJob(j, proof); err != nil {
		return err
	}
	return issueTakeoverGrant(ctx, s, j)
}
