package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// ---- presence -----------------------------------------------------------

type presenceResult struct {
	Probes        [phCount]atomic.Int64
	Checked       [phCount]atomic.Int64 // accounts with a socket held continuously across a probe
	FalseOffline  [phCount]atomic.Int64 // such an account reported offline
	Examples      []string
	FinalOnline   int // accounts still reported online after every socket was closed and the wait passed
	FinalChecked  int
	ProbeFailures atomic.Int64
}

type member struct {
	ID       string `json:"id"`
	Presence struct {
		Status string `json:"status"`
	} `json:"presence"`
}

func decodeMembers(b []byte) []member {
	var arr []member
	if json.Unmarshal(b, &arr) == nil {
		return arr
	}
	var obj struct {
		Members []member `json:"members"`
	}
	_ = json.Unmarshal(b, &obj)
	return obj.Members
}

type conSnap struct {
	gen   int64
	since time.Time
	ok    bool
}

// presenceProbe reads every space's member list (as its owner) and compares the presence
// the server reports with what the harness knows: an account that has held one socket
// continuously, from before the probe began until after its answer, must not be offline -
// including while another gateway replica is dead.
func (rs *runState) presenceProbe(ctx context.Context) {
	t := time.NewTicker(rs.cfg.ProbeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, sp := range rs.spaces {
			if ctx.Err() != nil {
				return
			}
			start := time.Now()
			pre := map[string]conSnap{}
			byID := map[string]*user{}
			for _, m := range sp.members {
				byID[m.id] = m
				m.mu.Lock()
				since := m.connSince
				m.mu.Unlock()
				pre[m.id] = conSnap{gen: m.gen.Load(), since: since, ok: m.connected.Load()}
			}
			r := rs.api.call(ctx, "members_probe", "GET", "/spaces/"+sp.id+"/members", sp.owner.token, sp.owner.xff, nil)
			if !r.ok() {
				rs.presence.ProbeFailures.Add(1)
				continue
			}
			p := phase()
			rs.presence.Probes[p].Add(1)
			for _, m := range decodeMembers(r.body) {
				u := byID[m.ID]
				if u == nil {
					continue
				}
				s := pre[m.ID]
				if !s.ok || start.Sub(s.since) < 12*time.Second || !u.connected.Load() || u.gen.Load() != s.gen {
					continue
				}
				rs.presence.Checked[p].Add(1)
				if m.Presence.Status == "offline" || m.Presence.Status == "" {
					rs.presence.FalseOffline[p].Add(1)
					rs.tlMu.Lock()
					if len(rs.presence.Examples) < 25 {
						rs.presence.Examples = append(rs.presence.Examples, fmt.Sprintf("t+%.0fs %s user %s reported %q while connected since %s",
							time.Since(time.Unix(0, rs.steadyStart.Load())).Seconds(), phaseNames[p], u.name, m.Presence.Status, s.since.Format("15:04:05")))
					}
					rs.tlMu.Unlock()
				}
			}
		}
	}
}

// presenceFinal closes every socket and, after the wait, checks nobody is still online:
// presence must not outlive the connections that justified it.
func (rs *runState) presenceFinal(ctx context.Context, stopGW context.CancelFunc) {
	curPhase.Store(phTeardown)
	rs.phaseT[phTeardown] = time.Now()
	logf("teardown: closing %d sockets, waiting %s", rs.gw.connected.Load(), rs.cfg.FinalWait)
	stopGW()
	sleep(ctx, rs.cfg.FinalWait)
	for _, sp := range rs.spaces {
		r := rs.api.call(ctx, "members_probe", "GET", "/spaces/"+sp.id+"/members", sp.owner.token, sp.owner.xff, nil)
		if !r.ok() {
			rs.presence.ProbeFailures.Add(1)
			continue
		}
		for _, m := range decodeMembers(r.body) {
			rs.presence.FinalChecked++
			if m.Presence.Status != "offline" && m.Presence.Status != "" {
				rs.presence.FinalOnline++
			}
		}
	}
}

// ---- cleanup ------------------------------------------------------------

func (rs *runState) cleanup(ctx context.Context) {
	logf("cleanup: deleting spaces, then accounts")
	for _, sp := range rs.spaces {
		if sp.id != "" {
			rs.api.setup(ctx, "cleanup_space", "DELETE", "/spaces/"+sp.id, sp.owner.token, sp.owner.xff, nil)
		}
	}
	parallel(ctx, 2, len(rs.users), func(i int) {
		u := rs.users[i]
		if u.token == "" {
			return
		}
		rs.api.setup(ctx, "cleanup_account", "POST", "/users/@me/delete", u.token, u.xff, map[string]any{
			"password": u.pw, "confirm_username": u.name,
		})
	})
}

// ---- results ------------------------------------------------------------

type deliveryResult struct {
	Expected int64          `json:"expected"`
	Received int64          `json:"received"`
	Ratio    float64        `json:"ratio"`
	Latency  LatencySummary `json:"latency"`
}

type phaseResult struct {
	Name      string                   `json:"name"`
	DurationS float64                  `json:"duration_s"`
	Requests  map[string]MetricSummary `json:"requests"`
	Delivery  deliveryResult           `json:"delivery"`
	Gateway   map[string]int64         `json:"gateway"`
	Reconnect LatencySummary           `json:"reconnect"`
	Presence  map[string]int64         `json:"presence"`
}

type results struct {
	Config          config          `json:"config"`
	Started         time.Time       `json:"started"`
	Finished        time.Time       `json:"finished"`
	InstanceVersion string          `json:"instance_version"`
	SteadyStarted   time.Time       `json:"steady_started"`
	Phases          []phaseResult   `json:"phases"`
	Timeline        []timelinePoint `json:"timeline"`
	Chaos           []chaosEntry    `json:"chaos"`
	PresenceExtra   map[string]any  `json:"presence_final"`
	PresenceBad     []string        `json:"presence_examples,omitempty"`
	JoinGrant       LatencySummary  `json:"join_grant_event"`
	Failures        []string        `json:"failures"`
}

var httpOps = []string{"register", "login", "space_create", "room_create", "invite_create", "join", "message_send", "history", "members_probe", "ws_handshake"}

func (rs *runState) finish(res *results) *results {
	end := time.Now()
	res.Finished = end.UTC()
	res.SteadyStarted = rs.phaseT[phSteady].UTC()
	// phase durations: each phase runs until the next one that started
	var starts []struct {
		p int
		t time.Time
	}
	for p := 0; p < phCount; p++ {
		if !rs.phaseT[p].IsZero() {
			starts = append(starts, struct {
				p int
				t time.Time
			}{p, rs.phaseT[p]})
		}
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].t.Before(starts[j].t) })
	for k, s := range starts {
		e := end
		if k+1 < len(starts) {
			e = starts[k+1].t
		}
		p := s.p
		pr := phaseResult{Name: phaseNames[p], DurationS: e.Sub(s.t).Seconds(), Requests: map[string]MetricSummary{}}
		for _, name := range httpOps {
			m := get(name)
			sm := summarize(m, p)
			if sm.OK+sm.Err4xx+sm.Err429+sm.Err5xx+sm.NetError > 0 {
				pr.Requests[name] = sm
			}
		}
		pr.Delivery = deliveryResult{Expected: rs.expected.get(p), Received: gw.received.get(p), Latency: get("delivery").lat[p].summary()}
		if pr.Delivery.Expected > 0 {
			pr.Delivery.Ratio = float64(pr.Delivery.Received) / float64(pr.Delivery.Expected)
		}
		pr.Gateway = map[string]int64{"connects": gw.connects.get(p), "handshake_failures": gw.handshakeFail.get(p), "disconnects": gw.disconnects.get(p), "error_frames": gw.errFrames.get(p), "malformed": gw.malformed.get(p)}
		pr.Reconnect = get("ws_reconnect").lat[p].summary()
		pr.Presence = map[string]int64{"probes": rs.presence.Probes[p].Load(), "checked": rs.presence.Checked[p].Load(), "false_offline": rs.presence.FalseOffline[p].Load()}
		res.Phases = append(res.Phases, pr)
	}
	res.Timeline = rs.timeline
	res.Chaos = rs.chaosLog
	res.PresenceBad = rs.presence.Examples
	res.PresenceExtra = map[string]any{"final_checked": rs.presence.FinalChecked, "final_still_online": rs.presence.FinalOnline, "probe_failures": rs.presence.ProbeFailures.Load()}
	res.JoinGrant = get("join_grant_event").lat[phRamp].summary()

	// ---- verdicts
	for _, pr := range res.Phases {
		if pr.Name == "teardown" {
			continue
		}
		strict := pr.Name == "ramp" || pr.Name == "steady" || pr.Name == "recovery"
		for name, m := range pr.Requests {
			if strict && (m.Err5xx > 0 || m.NetError > 0) {
				fail("%s: %s had %d 5xx and %d network errors", pr.Name, name, m.Err5xx, m.NetError)
			}
		}
		if pr.Name == "steady" {
			if pr.Gateway["disconnects"] > 0 {
				fail("steady: %d gateway sockets dropped with no fault injected", pr.Gateway["disconnects"])
			}
			if pr.Delivery.Expected > 0 && pr.Delivery.Ratio < 0.999 {
				fail("steady: only %.3f%% of expected message deliveries arrived (%d of %d)", pr.Delivery.Ratio*100, pr.Delivery.Received, pr.Delivery.Expected)
			}
		}
		if n := pr.Presence["false_offline"]; n > 0 {
			fail("%s: %d presence checks reported an account offline while it held a socket continuously", pr.Name, n)
		}
	}
	if rs.presence.FinalOnline > 0 {
		fail("%d of %d accounts were still online %s after every socket closed", rs.presence.FinalOnline, rs.presence.FinalChecked, rs.cfg.FinalWait)
	}
	res.Failures = failures
	return res
}

// ---- markdown summary ---------------------------------------------------

func ms(v float64) string {
	switch {
	case v == 0:
		return "-"
	case v < 10:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.0f", v)
	}
}

func printSummary(r *results) {
	var b strings.Builder
	fmt.Fprintf(&b, "### Load and soak: %d accounts, %d spaces x %d rooms, one message per account every ~%s\n\n", r.Config.Users, r.Config.Spaces, r.Config.Rooms, r.Config.MsgInterval)
	fmt.Fprintf(&b, "Instance version `%s`, run `%s`, %s to %s.\n\n", r.InstanceVersion, r.Config.Prefix, r.Started.Format("15:04:05"), r.Finished.Format("15:04:05"))
	for _, ph := range r.Phases {
		if ph.Name == "teardown" {
			continue
		}
		fmt.Fprintf(&b, "#### Phase `%s` (%.0f s)\n\n", ph.Name, ph.DurationS)
		fmt.Fprintf(&b, "| request | n | 2xx | 4xx | 429 | 5xx | net err | p50 ms | p95 ms | p99 ms | max ms | req/s |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		names := make([]string, 0, len(ph.Requests))
		for n := range ph.Requests {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			m := ph.Requests[n]
			tot := m.OK + m.Err4xx + m.Err429 + m.Err5xx + m.NetError
			fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %d | %s | %s | %s | %s | %.1f |\n", n, tot, m.OK, m.Err4xx, m.Err429, m.Err5xx, m.NetError,
				ms(m.Latency.P50Ms), ms(m.Latency.P95Ms), ms(m.Latency.P99Ms), ms(m.Latency.MaxMs), float64(tot)/ph.DurationS)
		}
		d := ph.Delivery
		if d.Expected > 0 {
			fmt.Fprintf(&b, "\nDelivery (send to event received by a member): %d of %d expected (%.3f%%), p50 %s ms, p95 %s ms, p99 %s ms, max %s ms; %.0f events/s.\n",
				d.Received, d.Expected, d.Ratio*100, ms(d.Latency.P50Ms), ms(d.Latency.P95Ms), ms(d.Latency.P99Ms), ms(d.Latency.MaxMs), float64(d.Received)/ph.DurationS)
		}
		g := ph.Gateway
		fmt.Fprintf(&b, "\nGateway: %d connects, %d handshake failures, %d disconnects, %d error frames.", g["connects"], g["handshake_failures"], g["disconnects"], g["error_frames"])
		if ph.Reconnect.Count > 0 {
			fmt.Fprintf(&b, " Reconnect (drop to READY): %d, p50 %s ms, p95 %s ms, max %s ms.", ph.Reconnect.Count, ms(ph.Reconnect.P50Ms), ms(ph.Reconnect.P95Ms), ms(ph.Reconnect.MaxMs))
		}
		fmt.Fprintf(&b, "\nPresence: %d probes, %d continuous-socket checks, %d false offline.\n\n", ph.Presence["probes"], ph.Presence["checked"], ph.Presence["false_offline"])
	}
	if r.JoinGrant.Count > 0 {
		fmt.Fprintf(&b, "Join to SPACE_CREATE on the open socket: n=%d p50 %s ms, p95 %s ms, p99 %s ms.\n\n", r.JoinGrant.Count, ms(r.JoinGrant.P50Ms), ms(r.JoinGrant.P95Ms), ms(r.JoinGrant.P99Ms))
	}
	fmt.Fprintf(&b, "Presence after every socket closed: %v of %v accounts still online.\n\n", r.PresenceExtra["final_still_online"], r.PresenceExtra["final_checked"])
	for _, c := range r.Chaos {
		fmt.Fprintf(&b, "Chaos at steady+%.0f s: `%s`\n", c.AtS, c.Command)
	}
	if len(r.Failures) > 0 {
		fmt.Fprintf(&b, "\n#### Failures\n\n")
		for _, f := range r.Failures {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	} else {
		fmt.Fprintf(&b, "\nNo failures.\n")
	}
	fmt.Print(b.String())
}
