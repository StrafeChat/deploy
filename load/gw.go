package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"math/rand"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type space struct {
	id      string
	idx     int
	owner   *user
	rooms   []string
	invite  string
	members []*user
}

type user struct {
	i         int
	email     string
	name      string
	pw        string
	id        string
	token     string
	xff       string
	sp        *space
	joined    atomic.Bool
	connected atomic.Bool
	gen       atomic.Int64 // bumped on every successful connect
	mu        sync.Mutex
	connSince time.Time
	downSince time.Time
	grants    sync.Map // space id -> struct{} (SPACE_CREATE seen)
	ready     chan struct{}
	readyOnce sync.Once
	seq       int
}

// gwStats are the gateway-side counters.
type gwStats struct {
	connects, handshakeFail, disconnects, errFrames counter
	received, malformed                             counter
}

var gw gwStats

type gateway struct {
	url       string
	dialer    *websocket.Dialer
	connected atomic.Int64
}

func newGateway(url string, insecure bool) *gateway {
	return &gateway{url: url, dialer: &websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		TLSClientConfig:  &tls.Config{InsecureSkipVerify: insecure}, //nolint:gosec
		ReadBufferSize:   4096,
		WriteBufferSize:  1024,
	}}
}

var sendMarker = []byte(`"plaintext":"LT|`)

// run holds one account's gateway connection for the life of the run, reconnecting the way
// a client does (there is no resume: reconnect, read READY again).
func (g *gateway) run(ctx context.Context, u *user) {
	backoff := 250 * time.Millisecond
	for ctx.Err() == nil {
		hdr := http.Header{"Authorization": {"Bearer " + u.token}}
		if u.xff != "" {
			hdr.Set("X-Forwarded-For", u.xff)
		}
		t0 := time.Now()
		c, resp, err := g.dialer.DialContext(ctx, g.url, hdr)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			st := 0
			if resp != nil {
				st = resp.StatusCode
			}
			observeHTTP("ws_handshake", st, time.Since(t0))
			gw.handshakeFail.inc()
			sleep(ctx, jitter(backoff))
			if backoff < 5*time.Second {
				backoff *= 2
			}
			continue
		}
		// First frame must be READY (op 4). The payload is a map so "d" may come before "op".
		c.SetReadDeadline(time.Now().Add(20 * time.Second))
		_, msg, err := c.ReadMessage()
		op := -1
		if err == nil {
			var frame struct {
				Op int `json:"op"`
			}
			if json.Unmarshal(msg, &frame) == nil {
				op = frame.Op
			}
		}
		if err != nil || op != 4 {
			observeHTTP("ws_handshake", 0, time.Since(t0))
			gw.handshakeFail.inc()
			c.Close()
			sleep(ctx, jitter(backoff))
			continue
		}
		observeHTTP("ws_handshake", 101, time.Since(t0))
		gw.connects.inc()
		backoff = 250 * time.Millisecond

		u.mu.Lock()
		down := u.downSince
		u.connSince = time.Now()
		u.downSince = time.Time{}
		u.mu.Unlock()
		u.gen.Add(1)
		u.connected.Store(true)
		g.connected.Add(1)
		if !down.IsZero() {
			observeLatency("ws_reconnect", time.Since(down))
		}
		u.readyOnce.Do(func() { close(u.ready) })

		hbCtx, stopHB := context.WithCancel(ctx)
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-hbCtx.Done():
					return
				case <-t.C:
					c.SetWriteDeadline(time.Now().Add(10 * time.Second))
					if c.WriteMessage(websocket.TextMessage, []byte(`{"op":0}`)) != nil {
						return
					}
				}
			}
		}()
		go func() { <-hbCtx.Done(); c.Close() }()

		g.read(ctx, c, u)

		stopHB()
		c.Close()
		u.connected.Store(false)
		g.connected.Add(-1)
		if ctx.Err() != nil {
			return
		}
		u.mu.Lock()
		u.downSince = time.Now()
		u.mu.Unlock()
		gw.disconnects.inc()
		sleep(ctx, jitter(backoff))
	}
}

func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int63n(int64(d)))
}

func (g *gateway) read(ctx context.Context, c *websocket.Conn, u *user) {
	for {
		// The server pings every 54 s and drops a connection silent for 60 s.
		c.SetReadDeadline(time.Now().Add(75 * time.Second))
		_, msg, err := c.ReadMessage()
		if err != nil {
			return
		}
		now := time.Now()
		if i := bytes.Index(msg, sendMarker); i >= 0 {
			// "LT|<send unix nanos>|..."
			rest := msg[i+len(sendMarker):]
			j := bytes.IndexByte(rest, '|')
			if j > 0 {
				if ns, e := strconv.ParseInt(string(rest[:j]), 10, 64); e == nil {
					gw.received.inc()
					observeLatency("delivery", now.Sub(time.Unix(0, ns)))
					continue
				}
			}
			gw.malformed.inc()
			continue
		}
		switch {
		case bytes.HasPrefix(msg, []byte(`{"op":8`)):
			gw.errFrames.inc()
		case bytes.Contains(msg, []byte(`"SPACE_CREATE"`)):
			var f struct {
				D struct {
					T       string `json:"t"`
					SpaceID string `json:"space_id"`
				} `json:"d"`
			}
			if json.Unmarshal(msg, &f) == nil && f.D.T == "SPACE_CREATE" && f.D.SpaceID != "" {
				u.grants.Store(f.D.SpaceID, struct{}{})
			}
		}
	}
}
