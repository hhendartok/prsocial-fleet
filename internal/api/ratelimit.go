package api

import (
	"context"
	"sync"
	"time"
)

// BucketKind distinguishes PR.SOCIAL's two independent 60 req/min buckets.
type BucketKind int

const (
	// BucketWork covers /services, /getOrders, /getOrder, /accounts/*.
	BucketWork BucketKind = iota
	// BucketFinish covers /report, /check, /ignore, /cancel so reports are never starved.
	BucketFinish
)

type slidingBucket struct {
	mu         sync.Mutex
	maxPerMin  int
	timestamps []time.Time
	pauseUntil time.Time
}

func newSlidingBucket(maxPerMin int) *slidingBucket {
	if maxPerMin <= 0 {
		maxPerMin = 55
	}
	return &slidingBucket{
		maxPerMin:  maxPerMin,
		timestamps: make([]time.Time, 0, maxPerMin),
	}
}

func (b *slidingBucket) wait(ctx context.Context) error {
	for {
		b.mu.Lock()
		now := time.Now()
		if now.Before(b.pauseUntil) {
			waitDur := time.Until(b.pauseUntil)
			b.mu.Unlock()
			if err := sleepCtx(ctx, waitDur); err != nil {
				return err
			}
			continue
		}
		cutoff := now.Add(-time.Minute)
		keep := b.timestamps[:0]
		for _, ts := range b.timestamps {
			if ts.After(cutoff) {
				keep = append(keep, ts)
			}
		}
		b.timestamps = keep
		if len(b.timestamps) < b.maxPerMin {
			b.timestamps = append(b.timestamps, now)
			b.mu.Unlock()
			return nil
		}
		waitDur := time.Until(b.timestamps[0].Add(time.Minute)) + 50*time.Millisecond
		b.mu.Unlock()
		if err := sleepCtx(ctx, waitDur); err != nil {
			return err
		}
	}
}

func (b *slidingBucket) pause(d time.Duration) {
	if d <= 0 {
		return
	}
	b.mu.Lock()
	until := time.Now().Add(d)
	if until.After(b.pauseUntil) {
		b.pauseUntil = until
	}
	b.mu.Unlock()
}

func (b *slidingBucket) usedLastMinute() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	cutoff := time.Now().Add(-time.Minute)
	count := 0
	for _, ts := range b.timestamps {
		if ts.After(cutoff) {
			count++
		}
	}
	return count
}

// RateGuard enforces dual per-minute buckets, IP-level HTTP 429 breaker, and per-service empty cooldowns.
type RateGuard struct {
	work   *slidingBucket
	finish *slidingBucket

	mu              sync.RWMutex
	global429Until  time.Time
	serviceCooldown map[int64]time.Time
}

type RateGuardStats struct {
	WorkUsedPerMin   int             `json:"work_used_per_min"`
	WorkCapPerMin    int             `json:"work_cap_per_min"`
	FinishUsedPerMin int             `json:"finish_used_per_min"`
	FinishCapPerMin  int             `json:"finish_cap_per_min"`
	Global429SecLeft int             `json:"global_429_sec_left"`
	ServiceCooldowns map[int64]int64 `json:"service_cooldowns_sec_left"`
}

func NewRateGuard(maxPerMin int) *RateGuard {
	if maxPerMin <= 0 {
		maxPerMin = 55 // Safe headroom below PR.SOCIAL 60 req/min limit
	}
	return &RateGuard{
		work:            newSlidingBucket(maxPerMin),
		finish:          newSlidingBucket(maxPerMin),
		serviceCooldown: make(map[int64]time.Time),
	}
}

func (g *RateGuard) Wait(ctx context.Context, kind BucketKind) error {
	for {
		g.mu.RLock()
		until := g.global429Until
		g.mu.RUnlock()
		if time.Now().Before(until) {
			if err := sleepCtx(ctx, time.Until(until)); err != nil {
				return err
			}
			continue
		}
		break
	}
	if kind == BucketFinish {
		return g.finish.wait(ctx)
	}
	return g.work.wait(ctx)
}

func (g *RateGuard) TriggerGlobal429(retryAfterSec int) {
	if retryAfterSec <= 0 {
		retryAfterSec = 10
	}
	g.mu.Lock()
	until := time.Now().Add(time.Duration(retryAfterSec) * time.Second)
	if until.After(g.global429Until) {
		g.global429Until = until
	}
	g.mu.Unlock()
}

func (g *RateGuard) TriggerBucketFlood(kind BucketKind, retryAfterSec int) {
	if retryAfterSec <= 0 {
		retryAfterSec = 5
	}
	d := time.Duration(retryAfterSec) * time.Second
	if kind == BucketFinish {
		g.finish.pause(d)
	} else {
		g.work.pause(d)
	}
}

func (g *RateGuard) SetServiceEmptyCooldown(serviceID int64, retryAfterSec int) time.Time {
	if retryAfterSec <= 0 {
		retryAfterSec = 60
	}
	until := time.Now().UTC().Add(time.Duration(retryAfterSec) * time.Second)
	g.mu.Lock()
	g.serviceCooldown[serviceID] = until
	g.mu.Unlock()
	return until
}

func (g *RateGuard) ServiceCooldownRemaining(serviceID int64) time.Duration {
	g.mu.RLock()
	until, ok := g.serviceCooldown[serviceID]
	g.mu.RUnlock()
	if !ok {
		return 0
	}
	rem := time.Until(until)
	if rem < 0 {
		return 0
	}
	return rem
}

func (g *RateGuard) Stats() RateGuardStats {
	g.mu.RLock()
	defer g.mu.RUnlock()
	now := time.Now()
	globalLeft := 0
	if now.Before(g.global429Until) {
		globalLeft = int(time.Until(g.global429Until).Seconds())
	}
	cds := make(map[int64]int64)
	for sid, u := range g.serviceCooldown {
		if now.Before(u) {
			cds[sid] = int64(time.Until(u).Seconds())
		}
	}
	return RateGuardStats{
		WorkUsedPerMin:   g.work.usedLastMinute(),
		WorkCapPerMin:    g.work.maxPerMin,
		FinishUsedPerMin: g.finish.usedLastMinute(),
		FinishCapPerMin:  g.finish.maxPerMin,
		Global429SecLeft: globalLeft,
		ServiceCooldowns: cds,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
