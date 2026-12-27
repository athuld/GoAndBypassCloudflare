package goandbypasscloudflare

import (
	"context"
	"sync"
)

type dashboardCacheObservationKey struct{}

// dashboardCacheObservation tracks how a request interacted with the cookie,
// response and session caches. It is attached to the request context by the
// trace middleware and updated by the bypasser while serving that request.
type dashboardCacheObservation struct {
	mu       sync.Mutex
	hit      bool
	source   string
	miss     bool
	disabled bool
}

func withDashboardCacheObservation(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, dashboardCacheObservationKey{}, &dashboardCacheObservation{})
}

func dashboardCacheObservationFor(ctx context.Context) *dashboardCacheObservation {
	if ctx == nil {
		return nil
	}
	obs, _ := ctx.Value(dashboardCacheObservationKey{}).(*dashboardCacheObservation)
	return obs
}

func dashboardCacheSourceRank(source string) int {
	switch source {
	case "response":
		return 3
	case "session":
		return 2
	case "cookies":
		return 1
	default:
		return 0
	}
}

// markDashboardCacheHit records a cache hit, preferring the strongest source
// (response > session > cookies) when multiple cache layers contribute.
func markDashboardCacheHit(ctx context.Context, source string) {
	obs := dashboardCacheObservationFor(ctx)
	if obs == nil {
		return
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if !obs.hit || dashboardCacheSourceRank(source) > dashboardCacheSourceRank(obs.source) {
		obs.hit = true
		obs.source = source
	}
}

func markDashboardCacheMiss(ctx context.Context) {
	obs := dashboardCacheObservationFor(ctx)
	if obs == nil {
		return
	}
	obs.mu.Lock()
	obs.miss = true
	obs.mu.Unlock()
}

func markDashboardCacheDisabled(ctx context.Context) {
	obs := dashboardCacheObservationFor(ctx)
	if obs == nil {
		return
	}
	obs.mu.Lock()
	obs.disabled = true
	obs.mu.Unlock()
}

func dashboardCacheResult(ctx context.Context) (status, source string) {
	obs := dashboardCacheObservationFor(ctx)
	if obs == nil {
		return "", ""
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	switch {
	case obs.hit:
		return DashboardCacheHit, obs.source
	case obs.disabled:
		return DashboardCacheDisabled, ""
	case obs.miss:
		return DashboardCacheMiss, ""
	default:
		return "", ""
	}
}
