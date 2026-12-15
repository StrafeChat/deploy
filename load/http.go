package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// api is a thin client over the instance's REST API (everything under <base>/api).
type api struct {
	base string // https://host/api
	hc   *http.Client
}

func newAPI(base string, insecure bool) *api {
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: insecure}, //nolint:gosec // opt-in, for a local CA
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        512,
		MaxIdleConnsPerHost: 512,
		IdleConnTimeout:     90 * time.Second,
	}
	return &api{base: base, hc: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
}

type reply struct {
	status int
	body   []byte
	retry  time.Duration
	err    error
}

// call does one request and records it under metric name. status 0 means no response.
func (a *api) call(ctx context.Context, name, method, path, token, xff string, in any) reply {
	var rd io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, rd)
	if err != nil {
		return reply{err: err}
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	req.Header.Set("User-Agent", "strafe-load/1")
	t0 := time.Now()
	resp, err := a.hc.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			observeHTTP(name, 0, time.Since(t0))
		}
		return reply{err: err}
	}
	defer resp.Body.Close()
	b, rerr := io.ReadAll(resp.Body)
	d := time.Since(t0)
	observeHTTP(name, resp.StatusCode, d)
	r := reply{status: resp.StatusCode, body: b, err: rerr}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if n, e := strconv.Atoi(v); e == nil {
			r.retry = time.Duration(n) * time.Second
		}
	}
	return r
}

func (r reply) ok() bool { return r.err == nil && r.status >= 200 && r.status < 300 }

func (r reply) String() string {
	b := r.body
	if len(b) > 200 {
		b = b[:200]
	}
	return fmt.Sprintf("status=%d err=%v body=%s", r.status, r.err, b)
}

// setup is call with retries for the steps that build the scenario: a 429 waits out its
// Retry-After, and a 5xx or a refused connection is retried a few times. Every attempt is
// still counted in the metrics, so the retries are visible, not hidden.
func (a *api) setup(ctx context.Context, name, method, path, token, xff string, in any) reply {
	var r reply
	for attempt := 0; attempt < 6; attempt++ {
		r = a.call(ctx, name, method, path, token, xff, in)
		if r.ok() || ctx.Err() != nil {
			return r
		}
		switch {
		case r.status == 429:
			w := r.retry
			if w <= 0 || w > 70*time.Second {
				w = 10 * time.Second
			}
			sleep(ctx, w+time.Second)
		case r.status == 0 || r.status >= 500:
			sleep(ctx, time.Duration(attempt+1)*time.Second)
		default:
			return r
		}
	}
	return r
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
