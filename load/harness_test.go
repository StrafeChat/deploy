package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A tiny fake of the parts of the API the harness touches, enough to exercise the whole
// flow (ramp, steady, chaos, presence, final checks) without a stack.
type fake struct {
	mu      sync.Mutex
	conns   map[string]*websocket.Conn // user id -> conn
	wmu     map[string]*sync.Mutex
	spaceOf map[string]string
	n       int
}

func (f *fake) send(uid string, b []byte) {
	f.mu.Lock()
	c, m := f.conns[uid], f.wmu[uid]
	f.mu.Unlock()
	if c != nil {
		m.Lock()
		c.WriteMessage(websocket.TextMessage, b)
		m.Unlock()
	}
}

func (f *fake) handler() http.Handler {
	mux := http.NewServeMux()
	js := func(w http.ResponseWriter, code int, v any) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api")
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case p == "/":
			js(w, 200, map[string]any{"strafe": map[string]any{"version": "fake"}, "features": map[string]any{}})
		case p == "/auth/register":
			js(w, 201, map[string]any{})
		case p == "/auth/login":
			var in struct{ Email string }
			json.NewDecoder(r.Body).Decode(&in)
			id := strings.Split(in.Email, "@")[0]
			js(w, 200, map[string]any{"token": id, "user": map[string]any{"id": id}})
		case p == "/spaces":
			f.mu.Lock()
			f.n++
			id := fmt.Sprintf("sp%d", f.n)
			f.spaceOf[tok] = id
			f.mu.Unlock()
			js(w, 201, map[string]any{"id": id})
		case strings.HasSuffix(p, "/rooms") && r.Method == "POST":
			f.mu.Lock()
			f.n++
			id := fmt.Sprintf("rm%d", f.n)
			f.mu.Unlock()
			js(w, 201, map[string]any{"id": id})
		case strings.HasSuffix(p, "/invites"):
			js(w, 201, map[string]any{"code": "abc"})
		case strings.HasSuffix(p, "/join"):
			f.mu.Lock()
			sp := "sp1"
			f.spaceOf[tok] = sp
			f.mu.Unlock()
			f.send(tok, []byte(`{"op":3,"d":{"t":"SPACE_CREATE","space_id":"sp1","d":{}}}`))
			js(w, 200, map[string]any{"id": sp})
		case strings.HasSuffix(p, "/messages") && r.Method == "POST":
			var in struct{ Plaintext string }
			json.NewDecoder(r.Body).Decode(&in)
			frame, _ := json.Marshal(map[string]any{"op": 3, "d": map[string]any{"t": "MESSAGE_CREATE", "d": map[string]any{"plaintext": in.Plaintext}}})
			f.mu.Lock()
			ids := []string{}
			for id := range f.conns {
				ids = append(ids, id)
			}
			f.mu.Unlock()
			for _, id := range ids {
				f.send(id, frame)
			}
			js(w, 201, map[string]any{"id": "m"})
		case strings.HasSuffix(p, "/members"):
			f.mu.Lock()
			out := []map[string]any{}
			for i := 0; i < 8; i++ {
				id := fmt.Sprintf("lttest_%04d", i)
				st := "offline"
				if f.conns[id] != nil {
					st = "online"
				}
				out = append(out, map[string]any{"id": id, "presence": map[string]any{"status": st}})
			}
			f.mu.Unlock()
			js(w, 200, out)
		case strings.HasSuffix(p, "/messages"):
			js(w, 200, []any{})
		default:
			js(w, 404, map[string]any{})
		}
	})
	up := websocket.Upgrader{}
	mux.HandleFunc("/gateway/events", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		c.WriteMessage(websocket.TextMessage, []byte(`{"op":4,"d":{}}`))
		f.mu.Lock()
		f.conns[id] = c
		f.wmu[id] = &sync.Mutex{}
		f.mu.Unlock()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				break
			}
		}
		f.mu.Lock()
		if f.conns[id] == c {
			delete(f.conns, id)
		}
		f.mu.Unlock()
	})
	return mux
}

func TestHarnessAgainstFake(t *testing.T) {
	f := &fake{conns: map[string]*websocket.Conn{}, wmu: map[string]*sync.Mutex{}, spaceOf: map[string]string{}}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	cfg := config{URL: srv.URL, Users: 8, Spaces: 1, Rooms: 2, SetupConc: 4, MsgInterval: 400 * time.Millisecond,
		Soak: 6 * time.Second, FaultWindow: 2 * time.Second, ProbeEvery: time.Second, FinalWait: time.Second, Prefix: "lttest",
		Chaos: []string{"2s=echo killed"}}
	a := newAPI(srv.URL+"/api", false)
	g := newGateway("ws"+strings.TrimPrefix(srv.URL, "http")+"/gateway/events", false)
	res := run(context.Background(), cfg, a, g)
	if len(res.Failures) > 0 {
		t.Fatalf("failures: %v", res.Failures)
	}
	names := map[string]bool{}
	for _, p := range res.Phases {
		names[p.Name] = true
	}
	for _, want := range []string{"ramp", "steady", "fault", "recovery"} {
		if !names[want] {
			t.Errorf("missing phase %s: %+v", want, names)
		}
	}
	var del int64
	for _, p := range res.Phases {
		del += p.Delivery.Received
	}
	if del < 50 {
		t.Errorf("few deliveries: %d", del)
	}
	printSummary(res)
}
