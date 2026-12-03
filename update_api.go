package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

type updateChecker struct {
	query     func(context.Context) ([]githubRelease, error)
	mu        sync.Mutex
	inFlight  chan struct{}
	checkedAt time.Time
	releases  []githubRelease
	err       error
}

func (c *updateChecker) check(ctx context.Context, refresh bool) ([]githubRelease, error) {
	c.mu.Lock()
	ttl := time.Hour
	if refresh || c.err != nil {
		ttl = 30 * time.Second
	}
	if c.inFlight == nil && time.Since(c.checkedAt) < ttl {
		defer c.mu.Unlock()
		return c.releases, c.err
	}
	if c.inFlight == nil {
		c.inFlight = make(chan struct{})
		go c.fetch()
	}
	done := c.inFlight
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.releases, c.err
	}
}

func (c *updateChecker) fetch() {
	// Share one upstream request even if a particular browser tab navigates away.
	releases, err := c.query(context.Background())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releases, c.err, c.checkedAt = releases, err, time.Now()
	close(c.inFlight)
	c.inFlight = nil
}

func (c *updateChecker) serveHTTP(w http.ResponseWriter, r *http.Request) {
	p := controlIdentity(r)
	if !p.Admin || (p.Kind != "session" && p.Kind != "local") {
		http.Error(w, "administrator session required", http.StatusForbidden)
		return
	}
	channel := r.URL.Query().Get("channel")
	if channel == "" {
		channel = defaultUpdateChannel(version)
	}
	if channel != "stable" && channel != "dev" {
		http.Error(w, "invalid update channel", http.StatusBadRequest)
		return
	}
	releases, err := c.check(r.Context(), r.URL.Query().Get("refresh") == "1")
	if err != nil {
		http.Error(w, "GitHub release check failed", http.StatusBadGateway)
		return
	}
	controlJSON(w, http.StatusOK, findUpdate(releases, version, channel, updatePlatform()))
}
