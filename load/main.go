// strafe-load: a whole-stack load and soak harness for a StrafeChat instance.
//
// It drives the public surface only (REST under /api and the gateway at /gateway/events),
// the way clients do: it registers accounts, signs in, opens a gateway socket per account,
// has them join spaces by invite and talk in rooms at a steady rate, and measures what the
// server answers and how fast events reach the other members. See README.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

type config struct {
	URL         string        `json:"url"`
	Users       int           `json:"users"`
	Spaces      int           `json:"spaces"`
	Rooms       int           `json:"rooms_per_space"`
	SetupConc   int           `json:"setup_concurrency"`
	MsgInterval time.Duration `json:"msg_interval_per_user"`
	Soak        time.Duration `json:"steady_duration"`
	FaultWindow time.Duration `json:"fault_window"`
	ProbeEvery  time.Duration `json:"presence_probe_every"`
	FinalWait   time.Duration `json:"final_presence_wait"`
	Insecure    bool          `json:"insecure_tls"`
	SpreadIPs   bool          `json:"spread_client_ips"`
	Cleanup     bool          `json:"cleanup"`
	AllowRemote bool          `json:"allow_remote"`
	Chaos       []string      `json:"chaos"`
	Prefix      string        `json:"run_id"`
	Out         string        `json:"-"`
}

type chaosEntry struct {
	Offset  string    `json:"offset"`
	Command string    `json:"command"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	Output  string    `json:"output"`
	Err     string    `json:"error,omitempty"`
	AtS     float64   `json:"at_steady_s"`
}

var (
	startTime  = time.Now()
	failures   []string
	failuresMu sync.Mutex
)

func fail(f string, a ...any) {
	failuresMu.Lock()
	failures = append(failures, fmt.Sprintf(f, a...))
	failuresMu.Unlock()
	logf("FAIL: "+f, a...)
}

func logf(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "[%7.1fs] %s\n", time.Since(startTime).Seconds(), fmt.Sprintf(f, a...))
}

func main() {
	var cfg config
	var chaos multi
	flag.StringVar(&cfg.URL, "url", "https://localhost", "instance root, e.g. https://chat.example.org (API is <url>/api, gateway <url>/gateway/events)")
	flag.IntVar(&cfg.Users, "users", 200, "accounts to create")
	flag.IntVar(&cfg.Spaces, "spaces", 4, "spaces the accounts are spread over")
	flag.IntVar(&cfg.Rooms, "rooms", 3, "text rooms created per space")
	flag.IntVar(&cfg.SetupConc, "setup-concurrency", 6, "parallel registrations/logins/joins during the ramp (password hashing is CPU heavy)")
	flag.DurationVar(&cfg.MsgInterval, "msg-interval", 10*time.Second, "mean time between one account's messages (exponential)")
	flag.DurationVar(&cfg.Soak, "steady", 25*time.Minute, "how long to hold the steady load after the ramp")
	flag.DurationVar(&cfg.FaultWindow, "fault-window", 90*time.Second, "how long after the last chaos command counts as the fault phase")
	flag.DurationVar(&cfg.ProbeEvery, "probe-every", 10*time.Second, "presence probe interval")
	flag.DurationVar(&cfg.FinalWait, "final-wait", 45*time.Second, "after closing every socket, wait this long and check nobody is still online")
	flag.BoolVar(&cfg.Insecure, "insecure", false, "skip TLS verification (a local CA, e.g. Caddy's internal one)")
	flag.BoolVar(&cfg.SpreadIPs, "spread-ips", false, "send a distinct X-Forwarded-For per account so per-IP limits see many clients; only honoured when the proxy trusts the sender (README)")
	flag.BoolVar(&cfg.Cleanup, "cleanup", false, "at the end delete the spaces and the accounts this run created")
	flag.BoolVar(&cfg.AllowRemote, "allow-remote", false, "permit a target that is not localhost (you own it and it is not production)")
	flag.Var(&chaos, "chaos", "OFFSET=COMMAND run COMMAND via sh -c OFFSET after the steady phase starts (repeatable), e.g. 10m='docker kill x'")
	flag.StringVar(&cfg.Prefix, "run-id", "", "prefix for account names (default: random)")
	flag.StringVar(&cfg.Out, "out", "results.json", "results file")
	flag.Parse()
	cfg.Chaos = chaos
	if cfg.Prefix == "" {
		cfg.Prefix = fmt.Sprintf("lt%06x", rand.Intn(1<<24))
	}
	if cfg.Spaces < 1 || cfg.Users < cfg.Spaces || cfg.Rooms < 1 {
		fmt.Fprintln(os.Stderr, "need users >= spaces >= 1 and rooms >= 1")
		os.Exit(2)
	}

	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" {
		fmt.Fprintln(os.Stderr, "bad -url")
		os.Exit(2)
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" && host != "::1" && !cfg.AllowRemote {
		fmt.Fprintf(os.Stderr, "refusing to load %s: it is not localhost. This tool creates hundreds of accounts and floods a space with messages; "+
			"only point it at an instance you own and can throw away, with -allow-remote.\n", host)
		os.Exit(2)
	}
	wsScheme := "wss"
	if u.Scheme == "http" {
		wsScheme = "ws"
	}
	apiURL := strings.TrimRight(cfg.URL, "/") + "/api"
	wsURL := wsScheme + "://" + u.Host + "/gateway/events"

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	res := run(ctx, cfg, newAPI(apiURL, cfg.Insecure), newGateway(wsURL, cfg.Insecure))
	b, _ := json.MarshalIndent(res, "", "  ")
	if err := os.WriteFile(cfg.Out, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write results:", err)
	}
	printSummary(res)
	if len(failures) > 0 {
		os.Exit(1)
	}
}

type runState struct {
	cfg    config
	api    *api
	gw     *gateway
	users  []*user
	spaces []*space

	expected counter // deliveries the harness expects (members with a live socket at ack time)

	steadyStart atomic.Int64 // unix nanos
	phaseT      [phCount + 1]time.Time

	presence presenceResult
	timeline []timelinePoint
	tlMu     sync.Mutex
	chaosLog []chaosEntry
}

func run(ctx context.Context, cfg config, a *api, g *gateway) *results {
	rs := &runState{cfg: cfg, api: a, gw: g}
	res := &results{Config: cfg, Started: time.Now().UTC()}
	curPhase.Store(phRamp)
	rs.phaseT[phRamp] = time.Now()

	// What are we measuring? (also proves the instance is reachable before we create anything)
	r := a.call(ctx, "instance_info", "GET", "/", "", "", nil)
	if !r.ok() {
		fail("instance not reachable at %s: %s", a.base, r)
		return rs.finish(res)
	}
	var info struct {
		Strafe struct {
			Version string `json:"version"`
		} `json:"strafe"`
		Features struct {
			Captcha struct {
				Enabled bool `json:"enabled"`
			} `json:"captcha"`
			Email struct {
				VerificationRequired bool `json:"verification_required"`
			} `json:"email"`
			InviteOnly struct {
				Enabled bool `json:"enabled"`
			} `json:"invite_only"`
		} `json:"features"`
	}
	_ = json.Unmarshal(r.body, &info)
	res.InstanceVersion = info.Strafe.Version
	if info.Features.Captcha.Enabled || info.Features.Email.VerificationRequired || info.Features.InviteOnly.Enabled {
		fail("this harness needs registration without captcha, email verification or an instance invite (captcha=%v verification=%v invite_only=%v)",
			info.Features.Captcha.Enabled, info.Features.Email.VerificationRequired, info.Features.InviteOnly.Enabled)
		return rs.finish(res)
	}

	gwCtx, stopGW := context.WithCancel(ctx)
	defer stopGW()

	if !rs.ramp(ctx, gwCtx) {
		stopGW()
		return rs.finish(res)
	}
	rs.steady(ctx)
	rs.presenceFinal(ctx, stopGW)
	if cfg.Cleanup {
		rs.cleanup(ctx)
	}
	return rs.finish(res)
}

// ---- ramp ---------------------------------------------------------------

func (rs *runState) ramp(ctx, gwCtx context.Context) bool {
	cfg := rs.cfg
	for s := 0; s < cfg.Spaces; s++ {
		rs.spaces = append(rs.spaces, &space{idx: s})
	}
	for i := 0; i < cfg.Users; i++ {
		u := &user{
			i:     i,
			name:  fmt.Sprintf("%s_%04d", cfg.Prefix, i),
			email: fmt.Sprintf("%s_%04d@example.com", cfg.Prefix, i),
			pw:    fmt.Sprintf("Lt-%s-%04d-pw!", cfg.Prefix, i),
			ready: make(chan struct{}),
		}
		if cfg.SpreadIPs {
			u.xff = fmt.Sprintf("198.18.%d.%d", (i/250)%256, i%250+1)
		}
		u.sp = rs.spaces[i%cfg.Spaces]
		u.sp.members = append(u.sp.members, u)
		if i < cfg.Spaces {
			u.sp.owner = u
		}
		rs.users = append(rs.users, u)
	}

	logf("ramp: registering and signing in %d accounts (concurrency %d)", cfg.Users, cfg.SetupConc)
	var bad atomic.Int64
	parallel(ctx, cfg.SetupConc, len(rs.users), func(i int) {
		u := rs.users[i]
		r := rs.api.setup(ctx, "register", "POST", "/auth/register", "", u.xff, map[string]any{
			"email": u.email, "username": u.name, "password": u.pw, "date_of_birth": "2000-01-01T00:00:00Z",
		})
		if !r.ok() && r.status != 409 {
			logf("register %s: %s", u.name, r)
			bad.Add(1)
			return
		}
		r = rs.api.setup(ctx, "login", "POST", "/auth/login", "", u.xff, map[string]any{"email": u.email, "password": u.pw})
		var out struct {
			Token string `json:"token"`
			User  struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		if !r.ok() || json.Unmarshal(r.body, &out) != nil || out.Token == "" {
			logf("login %s: %s", u.name, r)
			bad.Add(1)
			return
		}
		u.token, u.id = out.Token, out.User.ID
	})
	if bad.Load() > 0 || ctx.Err() != nil {
		fail("ramp: %d accounts could not be created or signed in", bad.Load())
		return false
	}

	logf("ramp: creating %d spaces with %d rooms each", cfg.Spaces, cfg.Rooms)
	for _, sp := range rs.spaces {
		o := sp.owner
		r := rs.api.setup(ctx, "space_create", "POST", "/spaces", o.token, o.xff, map[string]any{"name": fmt.Sprintf("%s space %d", cfg.Prefix, sp.idx)})
		var out struct {
			ID string `json:"id"`
		}
		if !r.ok() || json.Unmarshal(r.body, &out) != nil || out.ID == "" {
			fail("create space: %s", r)
			return false
		}
		sp.id = out.ID
		for k := 0; k < cfg.Rooms; k++ {
			r = rs.api.setup(ctx, "room_create", "POST", "/spaces/"+sp.id+"/rooms", o.token, o.xff, map[string]any{"name": fmt.Sprintf("load-%d", k), "type": 3})
			var rm struct {
				ID string `json:"id"`
			}
			if !r.ok() || json.Unmarshal(r.body, &rm) != nil || rm.ID == "" {
				fail("create room: %s", r)
				return false
			}
			sp.rooms = append(sp.rooms, rm.ID)
		}
		r = rs.api.setup(ctx, "invite_create", "POST", "/spaces/"+sp.id+"/invites", o.token, o.xff, map[string]any{})
		var inv struct {
			Code string `json:"code"`
		}
		if !r.ok() || json.Unmarshal(r.body, &inv) != nil || inv.Code == "" {
			fail("create invite: %s", r)
			return false
		}
		sp.invite = inv.Code
		o.joined.Store(true)
	}

	logf("ramp: opening gateway sockets and joining spaces")
	for _, u := range rs.users {
		go rs.gw.run(gwCtx, u)
	}
	parallel(ctx, cfg.SetupConc, len(rs.users), func(i int) {
		u := rs.users[i]
		select {
		case <-u.ready:
		case <-time.After(60 * time.Second):
			bad.Add(1)
			logf("gateway: %s never got READY", u.name)
			return
		case <-ctx.Done():
			return
		}
		if u.sp.owner == u {
			return
		}
		t0 := time.Now()
		r := rs.api.setup(ctx, "join", "POST", "/spaces/invites/"+u.sp.invite+"/join", u.token, u.xff, nil)
		if !r.ok() {
			logf("join %s: %s", u.name, r)
			bad.Add(1)
			return
		}
		u.joined.Store(true)
		// The space reaches the account's open socket as SPACE_CREATE, which also subscribes
		// it to the space's rooms (live grant). Time from the join request to that frame.
		for time.Since(t0) < 20*time.Second {
			if _, ok := u.grants.Load(u.sp.id); ok {
				observeLatency("join_grant_event", time.Since(t0))
				return
			}
			sleep(ctx, 25*time.Millisecond)
		}
		fail("join %s: SPACE_CREATE never reached its socket within 20s", u.name)
		bad.Add(1)
	})
	if bad.Load() > 0 || ctx.Err() != nil {
		fail("ramp: %d accounts failed to connect or join", bad.Load())
		return false
	}
	logf("ramp done: %d sockets connected", rs.gw.connected.Load())
	return true
}

// parallel runs fn(0..n-1) with at most conc in flight.
func parallel(ctx context.Context, conc, n int, fn func(i int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, conc)
	for i := 0; i < n && ctx.Err() == nil; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

// ---- steady state, chaos, probes ----------------------------------------

type timelinePoint struct {
	T          float64 `json:"t_s"` // seconds since steady start
	Phase      string  `json:"phase"`
	Sockets    int64   `json:"sockets"`
	Sent       int64   `json:"sent_ok"`
	SendErr    int64   `json:"send_errors"`
	Delivered  int64   `json:"delivered"`
	Disconnect int64   `json:"disconnects"`
}

func (rs *runState) steady(ctx context.Context) {
	cfg := rs.cfg
	now := time.Now()
	curPhase.Store(phSteady)
	rs.phaseT[phSteady] = now
	rs.steadyStart.Store(now.UnixNano())
	logf("steady: %d users, ~%.0f msg/s, for %s", len(rs.users), float64(len(rs.users))/cfg.MsgInterval.Seconds(), cfg.Soak)

	sctx, cancel := context.WithTimeout(ctx, cfg.Soak)
	defer cancel()
	var wg sync.WaitGroup
	for _, u := range rs.users {
		wg.Add(2)
		go func(u *user) { defer wg.Done(); rs.sender(sctx, u) }(u)
		go func(u *user) { defer wg.Done(); rs.reader(sctx, u) }(u)
	}
	wg.Add(2)
	go func() { defer wg.Done(); rs.presenceProbe(sctx) }()
	go func() { defer wg.Done(); rs.sampleTimeline(sctx) }()
	for _, c := range cfg.Chaos {
		wg.Add(1)
		go func(c string) { defer wg.Done(); rs.runChaos(sctx, c) }(c)
	}
	wg.Wait()
	// Let the last events land, then stop counting.
	sleep(ctx, 3*time.Second)
	curPhase.Store(phTeardown)
}

// sender posts messages as one account, at exponential intervals (a Poisson stream).
func (rs *runState) sender(ctx context.Context, u *user) {
	rng := rand.New(rand.NewSource(int64(u.i)*7919 + time.Now().UnixNano()))
	sleep(ctx, time.Duration(rng.Float64()*float64(rs.cfg.MsgInterval)))
	for ctx.Err() == nil {
		room := u.sp.rooms[rng.Intn(len(u.sp.rooms))]
		u.seq++
		txt := fmt.Sprintf("LT|%d|%d|%d| steady-state load message", time.Now().UnixNano(), u.i, u.seq)
		r := rs.api.call(ctx, "message_send", "POST", "/rooms/"+room+"/messages", u.token, u.xff, map[string]any{"plaintext": txt})
		if r.ok() {
			n := 0
			for _, m := range u.sp.members {
				if m.joined.Load() && m.connected.Load() {
					n++
				}
			}
			rs.expected.add(n)
		}
		sleep(ctx, time.Duration(rng.ExpFloat64()*float64(rs.cfg.MsgInterval)))
	}
}

// reader fetches recent history now and then, as a client does when a room is opened.
func (rs *runState) reader(ctx context.Context, u *user) {
	rng := rand.New(rand.NewSource(int64(u.i)*104729 + 1))
	sleep(ctx, time.Duration(rng.Intn(45000))*time.Millisecond)
	for ctx.Err() == nil {
		room := u.sp.rooms[rng.Intn(len(u.sp.rooms))]
		rs.api.call(ctx, "history", "GET", "/rooms/"+room+"/messages?limit=50", u.token, u.xff, nil)
		sleep(ctx, 45*time.Second+time.Duration(rng.Intn(30000))*time.Millisecond)
	}
}

func (rs *runState) sampleTimeline(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	var lastSent, lastErr, lastDel, lastDis int64
	m := get("message_send")
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		sent, errs, del, dis := m.totalOK(), m.totalErr(), gw.received.total(), gw.disconnects.total()
		rs.tlMu.Lock()
		rs.timeline = append(rs.timeline, timelinePoint{
			T: time.Since(time.Unix(0, rs.steadyStart.Load())).Seconds(), Phase: phaseNames[phase()],
			Sockets: rs.gw.connected.Load(), Sent: sent - lastSent, SendErr: errs - lastErr, Delivered: del - lastDel, Disconnect: dis - lastDis,
		})
		rs.tlMu.Unlock()
		lastSent, lastErr, lastDel, lastDis = sent, errs, del, dis
	}
}

// runChaos waits for its offset into the steady phase and runs a command. The fault phase
// begins when the first command starts and ends FaultWindow after the last one finishes.
func (rs *runState) runChaos(ctx context.Context, spec string) {
	off, cmd, ok := strings.Cut(spec, "=")
	d, err := time.ParseDuration(off)
	if !ok || err != nil {
		fail("bad -chaos %q (want OFFSET=COMMAND)", spec)
		return
	}
	sleep(ctx, d)
	if ctx.Err() != nil {
		return
	}
	e := chaosEntry{Offset: off, Command: cmd, Started: time.Now().UTC()}
	e.AtS = time.Since(time.Unix(0, rs.steadyStart.Load())).Seconds()
	logf("chaos: %s", cmd)
	if phase() == phSteady {
		curPhase.Store(phFault)
		rs.phaseT[phFault] = time.Now()
	}
	out, err := exec.CommandContext(context.Background(), "sh", "-c", cmd).CombinedOutput()
	e.Ended = time.Now().UTC()
	e.Output = strings.TrimSpace(string(out))
	if len(e.Output) > 500 {
		e.Output = e.Output[:500]
	}
	if err != nil {
		e.Err = err.Error()
		fail("chaos command failed: %s: %v", cmd, err)
	}
	rs.tlMu.Lock()
	rs.chaosLog = append(rs.chaosLog, e)
	rs.tlMu.Unlock()
	// Recovery begins FaultWindow after this command, unless another chaos command follows.
	go func() {
		sleep(ctx, rs.cfg.FaultWindow)
		rs.tlMu.Lock()
		last := rs.chaosLog[len(rs.chaosLog)-1].Ended
		pending := len(rs.chaosLog) < len(rs.cfg.Chaos)
		rs.tlMu.Unlock()
		if ctx.Err() == nil && !pending && last.Equal(e.Ended) && phase() == phFault {
			curPhase.Store(phRecovery)
			rs.phaseT[phRecovery] = time.Now()
		}
	}()
}
