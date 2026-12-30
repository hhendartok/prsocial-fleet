package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/api"
	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
	"prsocial-fleet/internal/ledger"
	"prsocial-fleet/internal/mock"
)

// ActiveThreadInfo describes one live worker goroutine executing a task right now.
type ActiveThreadInfo struct {
	SlotID          int       `json:"slot_id"`
	AccountID       int64     `json:"account_id"`
	AccountUsername string    `json:"account_username"`
	ActionType      string    `json:"action_type"`
	Target          string    `json:"target"`
	ProxyScheme     string    `json:"proxy_scheme"`
	Stage           string    `json:"stage"` // fetching | executing | reporting
	StartedAt       time.Time `json:"started_at"`
	ElapsedMs       int64     `json:"elapsed_ms"`
}

// BulkAccountTestResult reports one account's result from parallel Bulk Test IG Session.
type BulkAccountTestResult struct {
	AccountID int64                        `json:"account_id"`
	Username  string                       `json:"username"`
	Result    executor.AccountHealthResult `json:"result"`
}

// Engine orchestrates PR.SOCIAL Fleets/Single workers, IG PENDING_CONFIRM onboarding, crash recovery, and hot-reload.
type Engine struct {
	store     *core.Store
	apiClient *api.Client
	accounts  *account.Manager
	registry  *executor.Registry
	ledger    *ledger.Service
	bus       *core.EventBus
	logger    *core.Logger
	prMock    *mock.PRSocialMockServer
	igMock    *mock.IGMockServer

	running           atomic.Bool
	lastHealth        atomic.Pointer[api.HealthResponse]
	cancelLoop        context.CancelFunc
	loopWg            sync.WaitGroup
	suppressWg        sync.WaitGroup
	mu                sync.Mutex
	globalRate        *simplePerSecLimiter
	lastSyncAt        time.Time
	lastLimitAt       time.Time
	lastHealthSweepAt time.Time

	// Live active worker thread registry (for Command Center telemetry)
	threadsMu     sync.RWMutex
	activeThreads map[int]*ActiveThreadInfo
	nextSlotID    atomic.Int64

	// Asynchronous micro-batch reporter (anti head-of-line blocking)
	reportCh      chan core.Assignment
	reportMu      sync.Mutex
	reportRunning atomic.Bool
	reportFlushCh chan chan struct{}
	reportStopCh  chan struct{}
	reportWg      sync.WaitGroup
}

type simplePerSecLimiter struct {
	mu    sync.Mutex
	times []time.Time
}

func (l *simplePerSecLimiter) wait(ctx context.Context, maxPerSec int) error {
	if maxPerSec <= 0 {
		return nil
	}
	for {
		l.mu.Lock()
		now := time.Now()
		cutoff := now.Add(-time.Second)
		keep := l.times[:0]
		for _, ts := range l.times {
			if ts.After(cutoff) {
				keep = append(keep, ts)
			}
		}
		l.times = keep
		if len(l.times) < maxPerSec {
			l.times = append(l.times, now)
			l.mu.Unlock()
			return nil
		}
		waitDur := time.Until(l.times[0].Add(time.Second)) + 15*time.Millisecond
		l.mu.Unlock()
		t := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func NewEngine(
	store *core.Store,
	apiClient *api.Client,
	accounts *account.Manager,
	registry *executor.Registry,
	ledgerSvc *ledger.Service,
	bus *core.EventBus,
	logger *core.Logger,
	prMock *mock.PRSocialMockServer,
	igMock *mock.IGMockServer,
) *Engine {
	return &Engine{
		store:         store,
		apiClient:     apiClient,
		accounts:      accounts,
		registry:      registry,
		ledger:        ledgerSvc,
		bus:           bus,
		logger:        logger,
		prMock:        prMock,
		igMock:        igMock,
		globalRate:    &simplePerSecLimiter{},
		activeThreads: make(map[int]*ActiveThreadInfo),
		reportCh:      make(chan core.Assignment, 1024),
		reportFlushCh: make(chan chan struct{}, 16),
	}
}

func (e *Engine) IsRunning() bool {
	return e.running.Load()
}

func (e *Engine) LastHealth() *api.HealthResponse {
	return e.lastHealth.Load()
}

// ActiveThreads returns a live sorted snapshot of currently executing worker goroutines.
func (e *Engine) ActiveThreads() []ActiveThreadInfo {
	e.threadsMu.RLock()
	defer e.threadsMu.RUnlock()
	now := time.Now().UTC()
	out := make([]ActiveThreadInfo, 0, len(e.activeThreads))
	for _, t := range e.activeThreads {
		cp := *t
		cp.ElapsedMs = now.Sub(cp.StartedAt).Milliseconds()
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SlotID < out[j].SlotID })
	return out
}

func (e *Engine) registerThread(acc *core.Account, action, target, stage string) int {
	slot := int(e.nextSlotID.Add(1))
	scheme := "direct"
	if acc.ProxyScheme != "" {
		scheme = acc.ProxyScheme
	} else if acc.ProxyID != nil {
		scheme = "proxy"
	}
	info := &ActiveThreadInfo{
		SlotID:          slot,
		AccountID:       acc.ID,
		AccountUsername: acc.Username,
		ActionType:      action,
		Target:          target,
		ProxyScheme:     scheme,
		Stage:           stage,
		StartedAt:       time.Now().UTC(),
	}
	e.threadsMu.Lock()
	e.activeThreads[slot] = info
	e.threadsMu.Unlock()
	e.publishThreads()
	return slot
}

func (e *Engine) updateThreadStage(slot int, stage string) {
	e.threadsMu.Lock()
	if info, ok := e.activeThreads[slot]; ok {
		info.Stage = stage
	}
	e.threadsMu.Unlock()
	e.publishThreads()
}

func (e *Engine) unregisterThread(slot int) {
	e.threadsMu.Lock()
	delete(e.activeThreads, slot)
	e.threadsMu.Unlock()
	e.publishThreads()
}

func (e *Engine) publishThreads() {
	if e.bus == nil {
		return
	}
	e.bus.Publish(core.StreamEvent{
		Type:      "threads",
		Timestamp: time.Now().UTC(),
		Payload: map[string]any{
			"active":  e.ActiveThreads(),
			"threads": e.store.GetSettings().WorkerThreads,
		},
	})
}

// startAsyncReporter starts the dedicated micro-batch reporter goroutine (anti head-of-line blocking).
func (e *Engine) startAsyncReporter() {
	e.reportMu.Lock()
	defer e.reportMu.Unlock()
	if e.reportRunning.Load() {
		return
	}
	e.reportStopCh = make(chan struct{})
	e.reportRunning.Store(true)
	e.reportWg.Add(1)
	go func(stopCh chan struct{}) {
		defer func() {
			if r := recover(); r != nil && e.logger != nil {
				e.logger.Error(context.Background(), "reporter", "panic_recovered", fmt.Sprintf("async reporter panic recovered: %v", r), nil)
			}
		}()
		defer e.reportWg.Done()
		defer e.reportRunning.Store(false)
		e.runAsyncReporter(stopCh)
	}(e.reportStopCh)
}

func (e *Engine) stopAsyncReporter() {
	e.reportMu.Lock()
	stopCh := e.reportStopCh
	e.reportStopCh = nil
	e.reportMu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	e.reportWg.Wait()
}

// FlushReportsNow blocks until all buffered micro-batch reports have been flushed to PR.SOCIAL.
func (e *Engine) FlushReportsNow(ctx context.Context) {
	if e.reportRunning.Load() {
		ack := make(chan struct{})
		select {
		case e.reportFlushCh <- ack:
			select {
			case <-ack:
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
	}
	e.flushPendingReports(ctx)
}

func (e *Engine) enqueueVerifiedReport(asgn core.Assignment) {
	if !e.reportRunning.Load() {
		e.startAsyncReporter()
	}
	select {
	case e.reportCh <- asgn:
	default:
		// Channel full: already durably saved in SQLite as verified_pending_report; flushPendingReports will pick it up.
	}
}

func (e *Engine) runAsyncReporter(stopCh chan struct{}) {
	buf := make([]core.Assignment, 0, 64)
	flushBuf := func() {
		if len(buf) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		e.reportBatchItems(ctx, buf)
		cancel()
		buf = buf[:0]
	}

	for {
		st := e.store.GetSettings()
		flushSec := st.ReportFlushSec
		if flushSec < 1 {
			flushSec = 4
		}
		flushSize := st.ReportFlushSize
		if flushSize < 1 {
			flushSize = 25
		}
		if flushSize > 500 {
			flushSize = 500
		}

		timer := time.NewTimer(time.Duration(flushSec) * time.Second)
		select {
		case <-stopCh:
			timer.Stop()
			// Drain remaining queued items before stopping
			for {
				select {
				case it := <-e.reportCh:
					buf = append(buf, it)
				default:
					flushBuf()
					return
				}
			}
		case item := <-e.reportCh:
			timer.Stop()
			buf = append(buf, item)
			// Urgent TTL guard (< 60s left) or micro-batch threshold reached -> flush immediately!
			if len(buf) >= flushSize || time.Until(item.ExpiresAt) < 60*time.Second {
				flushBuf()
			}
		case ack := <-e.reportFlushCh:
			timer.Stop()
			for {
				select {
				case it := <-e.reportCh:
					buf = append(buf, it)
				default:
					flushBuf()
					close(ack)
					goto nextLoop
				}
			}
		case <-timer.C:
			flushBuf()
		}
	nextLoop:
	}
}

func (e *Engine) reportBatchItems(ctx context.Context, items []core.Assignment) {
	if len(items) == 0 {
		return
	}
	now := time.Now().UTC()
	batch := make([]api.ReportItem, 0, len(items))
	byKey := make(map[string]core.Assignment, len(items))
	for _, a := range items {
		if now.After(a.ExpiresAt) {
			_ = e.store.UpdateAssignmentState(ctx, a.ID, "expired", "", "TTL expired before report flush", nil, nil, false)
			continue
		}
		k := fmt.Sprintf("%d:%s", a.OrderID, a.AccountUsername)
		if _, dup := byKey[k]; dup {
			continue
		}
		batch = append(batch, api.ReportItem{OrderID: a.OrderID, Account: a.AccountUsername})
		byKey[k] = a
	}
	if len(batch) == 0 {
		return
	}
	rep, err := e.apiClient.Report(ctx, batch)
	if err != nil {
		if e.logger != nil {
			e.logger.Warn(ctx, "api", "report_batch_retry", fmt.Sprintf("Micro-batch /report failed (will retry idempotently): %v", err), nil)
		}
		return
	}
	repAt := time.Now().UTC()
	for _, r := range rep.Results {
		asgn, ok := byKey[fmt.Sprintf("%d:%s", r.OrderID, r.Account)]
		if !ok {
			continue
		}
		if r.OK {
			state := "settled"
			ledStatus := "accrued"
			if r.Status == "on_check" {
				state = "reported_on_check"
				ledStatus = "on_check"
			}
			_ = e.store.UpdateAssignmentState(ctx, asgn.ID, state, "", "", nil, &repAt, true)
			rew := asgn.RewardMicroUSD
			if r.Reward > 0 {
				rew = api.USDToMicro(r.Reward)
			}
			_ = e.ledger.RecordReportedEarning(ctx, asgn.ID, asgn.AccountID, asgn.Platform, asgn.Action, rew, ledStatus)
		} else {
			_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "report_failed", "", r.Error, nil, nil, true)
			if r.Error == "account_not_linked" {
				if acc, err := e.store.GetAccount(ctx, asgn.AccountID); err == nil {
					acc.PRLinkStatus = "unlinked"
					_ = e.store.UpdateAccount(ctx, acc)
				}
			}
		}
	}
	e.publishKPI()
}

// RecoverOnStartup flushes verified unreported completions via idempotent /report and releases unstarted assignments via /ignore.
func (e *Engine) RecoverOnStartup(ctx context.Context) (flushed int, released int, expired int) {
	now := time.Now().UTC()

	// 1. Flush verified_pending_report immediately via idempotent POST /report
	pendingReports, err := e.store.ListAssignmentsByStates(ctx, []string{"verified_pending_report"}, 500)
	if err == nil && len(pendingReports) > 0 {
		batch := make([]api.ReportItem, 0, len(pendingReports))
		byKey := make(map[string]core.Assignment, len(pendingReports))
		for _, asgn := range pendingReports {
			if now.After(asgn.ExpiresAt) {
				_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "expired", "", "TTL expired during downtime", nil, nil, false)
				expired++
				continue
			}
			batch = append(batch, api.ReportItem{OrderID: asgn.OrderID, Account: asgn.AccountUsername})
			byKey[fmt.Sprintf("%d:%s", asgn.OrderID, asgn.AccountUsername)] = asgn
		}
		if len(batch) > 0 {
			rep, err := e.apiClient.Report(ctx, batch)
			if err == nil {
				repNow := time.Now().UTC()
				for _, r := range rep.Results {
					asgn, ok := byKey[fmt.Sprintf("%d:%s", r.OrderID, r.Account)]
					if !ok {
						continue
					}
					if r.OK {
						state := "settled"
						ledStatus := "accrued"
						if r.Status == "on_check" {
							state = "reported_on_check"
							ledStatus = "on_check"
						}
						_ = e.store.UpdateAssignmentState(ctx, asgn.ID, state, "", "", nil, &repNow, true)
						reward := asgn.RewardMicroUSD
						if r.Reward > 0 {
							reward = api.USDToMicro(r.Reward)
						}
						_ = e.ledger.RecordReportedEarning(ctx, asgn.ID, asgn.AccountID, asgn.Platform, asgn.Action, reward, ledStatus)
						flushed++
					} else {
						_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "report_failed", "", r.Error, nil, nil, true)
					}
				}
			}
		}
	}

	// 2. Release unstarted assigned/executing tasks still within TTL via /ignore so accounts are not locked for 600s
	unstarted, err := e.store.ListAssignmentsByStates(ctx, []string{"assigned", "executing"}, 500)
	if err == nil {
		for _, asgn := range unstarted {
			if now.After(asgn.ExpiresAt) {
				_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "expired", "", "TTL expired before execution", nil, nil, false)
				expired++
				continue
			}
			_ = e.apiClient.Ignore(ctx, asgn.OrderID, asgn.AccountUsername)
			_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "ignored", "", "crash recovery released slot", nil, nil, false)
			released++
		}
	}

	if flushed+released+expired > 0 && e.logger != nil {
		e.logger.Info(ctx, "scheduler", "crash_recovery",
			fmt.Sprintf("Startup crash recovery: flushed=%d, released_via_ignore=%d, expired=%d", flushed, released, expired),
			map[string]any{"flushed": flushed, "released": released, "expired": expired})
	}
	return flushed, released, expired
}

// Start launches the background supervisor loop.
func (e *Engine) Start(parentCtx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running.Load() {
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	e.cancelLoop = cancel
	e.running.Store(true)
	_, _ = e.store.UpdateSettings(context.Background(), func(rs *core.RuntimeSettings) {
		rs.WorkerEnabled = true
	})

	e.startAsyncReporter()
	e.loopWg.Add(1)
	go func() {
		defer func() {
			if r := recover(); r != nil && e.logger != nil {
				e.logger.Error(context.Background(), "scheduler", "panic_recovered", fmt.Sprintf("worker loop panic recovered: %v", r), nil)
			}
		}()
		defer e.loopWg.Done()
		defer e.running.Store(false)
		e.runLoop(ctx)
	}()
	if e.logger != nil {
		e.logger.Info(context.Background(), "scheduler", "worker_started", "Fleet worker engine started", nil)
	}
	e.publishKPI()
}

// Stop gracefully halts fetching new orders and flushes verified reports.
func (e *Engine) Stop() {
	e.mu.Lock()
	cancel := e.cancelLoop
	e.cancelLoop = nil
	e.mu.Unlock()

	_, _ = e.store.UpdateSettings(context.Background(), func(rs *core.RuntimeSettings) {
		rs.WorkerEnabled = false
	})
	if cancel != nil {
		cancel()
	}
	e.loopWg.Wait()
	e.stopAsyncReporter()

	// Final flush of any pending verified reports
	flushCtx, c2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer c2()
	e.flushPendingReports(flushCtx)

	if e.logger != nil {
		e.logger.Info(context.Background(), "scheduler", "worker_stopped", "Fleet worker engine stopped cleanly", nil)
	}
	e.publishKPI()
}

func (e *Engine) runLoop(ctx context.Context) {
	st := e.store.GetSettings()
	interval := time.Duration(st.PollIntervalSec) * time.Second
	if interval < time.Second {
		interval = time.Second
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if !e.store.GetSettings().WorkerEnabled {
			return
		}

		e.TickOnce(ctx)

		interval = time.Duration(e.store.GetSettings().PollIntervalSec) * time.Second
		if interval < time.Second {
			interval = time.Second
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// StartSupervisor launches a lightweight background loop that keeps TickOnce alive even when
// a hot-reload momentarily reports WorkerEnabled=false (or the worker was stopped while toggling settings).
func (e *Engine) StartSupervisor(ctx context.Context) {
	e.suppressWg.Add(1)
	go func() {
		defer e.suppressWg.Done()
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if e.store.GetSettings().WorkerEnabled && !e.IsRunning() {
					e.Start(ctx)
				}
			}
		}
	}()
}

// TickOnce runs one deterministic scheduling cycle (also directly callable from integration tests).
func (e *Engine) TickOnce(ctx context.Context) {
	st := e.store.GetSettings()

	// 1. Health check
	if h, err := e.apiClient.Health(ctx); err == nil {
		e.lastHealth.Store(h)
		if !h.Redis {
			if e.logger != nil {
				e.logger.Warn(ctx, "api", "redis_down", "PR.SOCIAL Redis order engine offline — pausing dispatch", nil)
			}
			return
		}
	} else {
		if e.logger != nil {
			e.logger.Warn(ctx, "api", "health_failed", fmt.Sprintf("PR.SOCIAL health probe failed: %v", err), nil)
		}
		return
	}

	// 2. Periodic service sync & on_check maturity sweep
	if time.Since(e.lastSyncAt) >= 45*time.Second {
		_, _ = e.SyncServices(ctx)
		e.lastSyncAt = time.Now()
	}
	_, _ = e.ledger.SweepOnCheckMaturity(ctx)

	// 3. Flush any pending verified reports urgently first
	e.flushPendingReports(ctx)

	// 4. Onboarding loop: auto-link & confirm PENDING_CONFIRM Instagram accounts
	if st.AutoConfirmIG {
		e.processPendingConfirmAccounts(ctx)
	}

	// 5. Sync Instagram server-side limits periodically
	if time.Since(e.lastLimitAt) >= 60*time.Second {
		e.syncAccountLimits(ctx)
		e.lastLimitAt = time.Now()
	}

	// 5b. Periodic health-check sweep for quarantined/limited accounts (auto-recovery)
	if time.Since(e.lastHealthSweepAt) >= 60*time.Second {
		e.healthSweepQuarantinedAccounts(ctx)
		e.lastHealthSweepAt = time.Now()
	}

	// 6. Dispatch active enabled Instagram services (like & follow only)
	svcs, err := e.store.ListServices(ctx)
	if err != nil {
		return
	}
	for _, svc := range svcs {
		if ctx.Err() != nil {
			return
		}
		if !svc.Enabled || !svc.SoftwareAllowed || svc.Platform != "instagram" {
			continue
		}
		if svc.Action != "like" && svc.Action != "follow" {
			continue
		}
		if svc.EmptyCooldownUntil != nil && time.Now().UTC().Before(*svc.EmptyCooldownUntil) {
			continue
		}
		if st.WorkMode == "single" {
			e.dispatchSingleService(ctx, svc, st)
		} else {
			e.dispatchBatchService(ctx, svc, st)
		}
	}

	// 7. Flush newly verified reports via async micro-batch flusher
	e.FlushReportsNow(ctx)
	e.publishKPI()
}

// SyncServices fetches GET /services from PR.SOCIAL and upserts into SQLite.
func (e *Engine) SyncServices(ctx context.Context) ([]core.Service, error) {
	items, err := e.apiClient.Services(ctx)
	if err != nil {
		return nil, err
	}
	existing, _ := e.store.ListServices(ctx)
	existingMap := make(map[int64]core.Service, len(existing))
	for _, s := range existing {
		existingMap[s.ServiceID] = s
	}

	seen := make(map[int64]bool, len(items))
	for _, it := range items {
		seen[it.ServiceID] = true
		isSoftwareAllowed := true
		if it.Platform == "instagram" && it.Action != "like" && it.Action != "follow" {
			isSoftwareAllowed = false
		}
		enabled := false
		if prev, ok := existingMap[it.ServiceID]; ok {
			enabled = prev.Enabled && isSoftwareAllowed
		} else if it.Platform == "instagram" && (it.Action == "like" || it.Action == "follow") {
			// Auto-enable supported IG like & follow services on first discovery
			enabled = true
		}
		_ = e.store.UpsertService(ctx, core.Service{
			ServiceID:        it.ServiceID,
			Platform:         it.Platform,
			Action:           it.Action,
			Name:             it.Name,
			RewardMicroUSD:   api.USDToMicro(it.Reward),
			Available:        it.Available,
			RecommendedDelay: it.Delay,
			Enabled:          enabled,
			SoftwareAllowed:  isSoftwareAllowed,
		})
	}
	// Disable stale services from another mode (e.g. MOCK 101/102 left over after switching to LIVE)
	if len(items) > 0 {
		for _, prev := range existing {
			if !seen[prev.ServiceID] && prev.Enabled {
				_ = e.store.SetServiceEnabled(ctx, prev.ServiceID, false)
			}
		}
	}
	return e.store.ListServices(ctx)
}

func classifyLinkRejection(res *api.AddAccountsResponse, username string) (status, msg string, rejected bool) {
	u := strings.ToLower(strings.TrimSpace(username))
	for _, x := range res.OnSite {
		if strings.ToLower(strings.TrimSpace(x)) == u {
			return "rejected_on_site", "Ditolak PR.SOCIAL (on_site): akun ini pernah dihubungkan manual di web pr.social sehingga tidak bisa dipakai di Worker API. Gunakan akun IG baru yang belum pernah terhubung di web pr.social.", true
		}
	}
	for _, x := range res.Taken {
		if strings.ToLower(strings.TrimSpace(x)) == u {
			return "rejected_taken", "Ditolak PR.SOCIAL (taken): username sudah terdaftar di akun/API key PR.SOCIAL lain.", true
		}
	}
	for _, x := range res.Invalid {
		if strings.ToLower(strings.TrimSpace(x)) == u {
			return "rejected_invalid", "Ditolak PR.SOCIAL (invalid): format username ditolak oleh PR.SOCIAL.", true
		}
	}
	for _, x := range res.LimitReached {
		if strings.ToLower(strings.TrimSpace(x)) == u {
			return "limit_reached", "Ditolak PR.SOCIAL (limit_reached): kuota maksimal akun aktif pada API key sudah penuh.", true
		}
	}
	return "", "", false
}

// SyncAccountsWithPRSocial links unlinked enabled accounts and refreshes remote check/confirm/limits state.
func (e *Engine) SyncAccountsWithPRSocial(ctx context.Context) (*api.AddAccountsResponse, error) {
	accs, err := e.store.ListAccounts(ctx, "instagram")
	if err != nil {
		return nil, err
	}
	inputs := make([]api.AccountAddInput, 0)
	byName := make(map[string]*core.Account)
	for i := range accs {
		a := &accs[i]
		byName[a.Username] = a
		if a.Enabled && a.LocalStatus != "banned" && !a.IsPrivate {
			inputs = append(inputs, api.AccountAddInput{Username: a.Username, Country: a.Country})
		}
	}
	if len(inputs) == 0 {
		return &api.AddAccountsResponse{OK: true, Platform: "instagram"}, nil
	}

	res, err := e.apiClient.AddAccounts(ctx, "instagram", inputs)
	if err != nil {
		return nil, err
	}

	confirmMap := make(map[string]api.ConfirmInfo)
	for _, c := range res.Confirm {
		confirmMap[c.Username] = c
	}
	for _, inp := range inputs {
		a, ok := byName[inp.Username]
		if !ok {
			continue
		}
		if rejSt, rejMsg, rejected := classifyLinkRejection(res, a.Username); rejected {
			a.PRLinkStatus = rejSt
			a.LastError = rejMsg
			_ = e.store.UpdateAccount(ctx, a)
			if e.logger != nil {
				e.logger.Emit(ctx, "warn", "account", "prsocial_link_rejected",
					fmt.Sprintf("@%s gagal terhubung ke PR.SOCIAL: %s", a.Username, rejMsg), &a.ID, nil, nil)
			}
			continue
		}
		a.PRLinkStatus = "active"
		if strings.HasPrefix(a.LastError, "Ditolak PR.SOCIAL") {
			a.LastError = ""
		}
		if c, hasC := confirmMap[a.Username]; hasC {
			a.IGConfirmState = c.State
			a.IGConfirmHow = c.How
			if c.State == "confirmed" {
				if a.IGWarmup {
					a.LocalStatus = "WARMING"
				} else {
					a.LocalStatus = "idle"
				}
			} else if a.LocalStatus == "idle" {
				a.LocalStatus = "PENDING_CONFIRM"
			}
		}
		_ = e.store.UpdateAccount(ctx, a)
	}

	// Pull remote check verdicts
	if list, err := e.apiClient.ListAccounts(ctx, "instagram", "active", 1, 500); err == nil {
		for _, ra := range list.Accounts {
			if a, ok := byName[ra.Username]; ok {
				a.PRAccountID = ra.ID
				a.PRLinkStatus = ra.Status
				a.PRCheckStatus = ra.CheckStatus
				a.PRCheckReason = ra.CheckReason
				_ = e.store.UpdateAccount(ctx, a)
			}
		}
	}
	e.syncAccountLimits(ctx)
	return res, nil
}

// TriggerAccountConfirm runs the IG confirmation exam flow (link -> GET /accounts/confirm?post=1 -> like post -> verify confirmed).
func (e *Engine) TriggerAccountConfirm(ctx context.Context, accountID int64) (*core.Account, error) {
	acc, err := e.store.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if acc.IsPrivate {
		return acc, errors.New("account is private; set account to Public before PR.SOCIAL confirmation")
	}
	if !e.accounts.TryLockAccount(acc.ID) {
		return acc, errors.New("account is currently busy")
	}
	defer e.accounts.UnlockAccount(acc.ID)

	// Step 1: Ensure truly linked via POST /accounts/add (idempotent; detects on_site/taken/invalid immediately!)
	addRes, err := e.apiClient.AddAccounts(ctx, "instagram", []api.AccountAddInput{{Username: acc.Username, Country: acc.Country}})
	if err != nil {
		return acc, err
	}
	if rejSt, rejMsg, rejected := classifyLinkRejection(addRes, acc.Username); rejected {
		acc.PRLinkStatus = rejSt
		acc.LastError = rejMsg
		_ = e.store.UpdateAccount(ctx, acc)
		if e.logger != nil {
			e.logger.Emit(ctx, "warn", "account", "prsocial_link_rejected",
				fmt.Sprintf("@%s gagal terhubung ke PR.SOCIAL: %s", acc.Username, rejMsg), &acc.ID, nil, nil)
		}
		return acc, errors.New(rejMsg)
	}
	acc.PRLinkStatus = "active"
	if strings.HasPrefix(acc.LastError, "Ditolak PR.SOCIAL") {
		acc.LastError = ""
	}
	_ = e.store.UpdateAccount(ctx, acc)

	// Step 2: Request confirmation post via GET /accounts/confirm?post=1
	conf, err := e.apiClient.ConfirmAccounts(ctx, []string{acc.Username}, true, false)
	if err != nil {
		return acc, err
	}
	if len(conf.Accounts) == 0 {
		msg := fmt.Sprintf("PR.SOCIAL /accounts/confirm tidak mengembalikan data untuk @%s (cek status akun di PR.SOCIAL)", acc.Username)
		acc.LastError = msg
		_ = e.store.UpdateAccount(ctx, acc)
		return acc, errors.New(msg)
	}
	info := conf.Accounts[0]
	acc.IGConfirmState = info.State
	acc.IGConfirmHow = info.How
	acc.IGConfirmPostURL = info.PostURL
	acc.IGConfirmUntil = api.ParsePRTime(info.Until)

	if info.State == "confirmed" {
		e.markAccountConfirmed(ctx, acc)
		return acc, nil
	}

	// Step 3: Execute 1 confirmation like if waiting with a post_url
	if info.State == "waiting" && info.PostURL != "" {
		rtCtx, err := e.buildAccountRuntime(ctx, acc)
		if err != nil {
			acc.LastError = err.Error()
			_ = e.store.UpdateAccount(ctx, acc)
			return acc, err
		}
		ex, err := e.registry.Get("instagram")
		if err != nil {
			return acc, err
		}
		execRes := ex.Execute(ctx, executor.ExecRequest{
			OrderID:   0,
			Platform:  "instagram",
			Action:    executor.ActionLike,
			TargetURL: info.PostURL,
			Account:   rtCtx,
		})
		if execRes.Status == executor.ExecVerified && execRes.VerifiedState {
			e.syncRotatedSession(ctx, acc)
			now := time.Now().UTC()
			acc.LastActionAt = &now
			acc.LastSeenAliveAt = &now
			if e.logger != nil {
				e.logger.Emit(ctx, "info", "account", "ig_confirm_like_sent",
					fmt.Sprintf("Executed confirmation exam like for @%s on %s", acc.Username, info.PostURL), &acc.ID, nil, nil)
			}
			// Step 4: Re-poll GET /accounts/confirm to verify graduation
			if recheck, err := e.apiClient.ConfirmAccounts(ctx, []string{acc.Username}, false, false); err == nil && len(recheck.Accounts) > 0 {
				acc.IGConfirmState = recheck.Accounts[0].State
				if recheck.Accounts[0].State == "confirmed" {
					e.markAccountConfirmed(ctx, acc)
					return acc, nil
				}
			}
		} else if execRes.Status == executor.ExecAccountChallenge {
			acc.LastError = fmt.Sprintf("confirmation like gagal (challenge/login wall): %s (%s)", core.Sanitize(execRes.ErrorMessage), execRes.ErrorCode)
			e.quarantineAccount(ctx, acc, execRes.ErrorCode, execRes.ErrorMessage)
			_ = e.store.UpdateAccount(ctx, acc)
			return acc, errors.New(execRes.ErrorMessage)
		} else {
			acc.LastError = fmt.Sprintf("confirmation like pada %s belum terverifikasi: %s (%s) — akan dicoba ulang tick berikutnya",
				info.PostURL, execRes.Status, execRes.ErrorCode)
			if e.logger != nil {
				e.logger.Warn(ctx, "account", "ig_confirm_like_unverified",
					fmt.Sprintf("Confirmation like for @%s on %s not verified (%s: %s) — retrying next tick", acc.Username, info.PostURL, execRes.Status, execRes.ErrorMessage),
					map[string]any{"account_id": acc.ID})
			}
		}
	}

	_ = e.store.UpdateAccount(ctx, acc)
	return acc, nil
}

func (e *Engine) markAccountConfirmed(ctx context.Context, acc *core.Account) {
	acc.IGConfirmState = "confirmed"
	acc.LastError = ""
	if acc.IGWarmup {
		acc.LocalStatus = "WARMING"
	} else {
		acc.LocalStatus = "idle"
	}
	_ = e.store.UpdateAccount(ctx, acc)
	if e.logger != nil {
		e.logger.Emit(ctx, "info", "account", "ig_confirmed",
			fmt.Sprintf("Account @%s passed IG confirmation exam -> status=%s", acc.Username, acc.LocalStatus), &acc.ID, nil, nil)
	}
}

func (e *Engine) processPendingConfirmAccounts(ctx context.Context) {
	accs, err := e.store.ListAccounts(ctx, "instagram")
	if err != nil {
		return
	}
	for i := range accs {
		a := accs[i]
		if !a.Enabled || a.IsPrivate {
			continue
		}
		if strings.HasPrefix(a.PRLinkStatus, "rejected_") {
			continue
		}
		if a.LocalStatus == "PENDING_CONFIRM" || (a.IGConfirmState != "confirmed" && a.LocalStatus != "banned" && a.LocalStatus != "checkpoint" && a.LocalStatus != "challenge" && a.LocalStatus != "logged_out") {
			if _, err := e.TriggerAccountConfirm(ctx, a.ID); err != nil && e.logger != nil {
				e.logger.Emit(ctx, "warn", "account", "ig_confirm_retry",
					fmt.Sprintf("Confirm exam pending for @%s: %v", a.Username, err), &a.ID, nil, nil)
			}
		}
	}
}

func (e *Engine) syncAccountLimits(ctx context.Context) {
	limRes, err := e.apiClient.AccountLimits(ctx, nil, 1)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, info := range limRes.Accounts {
		acc, err := e.store.GetAccountByUsername(ctx, "instagram", info.Username)
		if err != nil {
			continue
		}
		acc.IGWarmup = info.Warmup
		acc.LikeHourUsed = info.Like.Hour.Used
		if info.Like.Hour.Cap > 0 {
			acc.LikeHourCap = info.Like.Hour.Cap
		}
		acc.LikeDayUsed = info.Like.Day.Used
		if info.Like.Day.Cap > 0 {
			acc.LikeDayCap = info.Like.Day.Cap
		}
		acc.FollowHourUsed = info.Follow.Hour.Used
		if info.Follow.Hour.Cap > 0 {
			acc.FollowHourCap = info.Follow.Hour.Cap
		}
		acc.FollowDayUsed = info.Follow.Day.Used
		if info.Follow.Day.Cap > 0 {
			acc.FollowDayCap = info.Follow.Day.Cap
		}
		if info.Like.Wait > 0 {
			u := now.Add(time.Duration(info.Like.Wait) * time.Second)
			acc.LikeCooldownUntil = &u
		}
		if info.Follow.Wait > 0 {
			u := now.Add(time.Duration(info.Follow.Wait) * time.Second)
			acc.FollowCooldownUntil = &u
		}
		acc.RestUntil = api.ParsePRTime(info.RestUntil)
		_ = e.store.UpdateAccount(ctx, acc)
	}
}

func (e *Engine) dispatchBatchService(ctx context.Context, svc core.Service, st core.RuntimeSettings) {
	eligible := e.listEligibleAccounts(ctx, svc.Action, st)
	if len(eligible) == 0 {
		return
	}
	count := len(eligible)
	if count > st.BatchSize {
		count = st.BatchSize
	}
	if count > 200 {
		count = 200
	}

	resp, err := e.apiClient.GetOrders(ctx, svc.ServiceID, count)
	if err != nil {
		e.handleOrderFetchError(ctx, svc, err)
		return
	}

	// Update cooldowns for any IG accounts skipped by server pacing
	now := time.Now().UTC()
	for _, sk := range resp.Skipped {
		if acc, err := e.store.GetAccountByUsername(ctx, "instagram", sk.Account); err == nil && sk.RetryAfter > 0 {
			u := now.Add(time.Duration(sk.RetryAfter) * time.Second)
			if svc.Action == "follow" {
				acc.FollowCooldownUntil = &u
			} else {
				acc.LikeCooldownUntil = &u
			}
			_ = e.store.UpdateAccount(ctx, acc)
		}
	}

	if len(resp.Orders) == 0 {
		return
	}

	ttlSec := resp.TTL
	if ttlSec <= 0 {
		ttlSec = 600
	}
	threads := st.WorkerThreads
	if threads < 1 {
		threads = st.MaxConcurrency
	}
	if threads < 1 {
		threads = 10
	}
	sem := make(chan struct{}, threads)
	var wg sync.WaitGroup

	for _, ord := range resp.Orders {
		ord := ord
		acc, err := e.store.GetAccountByUsername(ctx, "instagram", ord.Account)
		if err != nil {
			_ = e.apiClient.Ignore(ctx, ord.OrderID, ord.Account)
			continue
		}
		if !e.accounts.TryLockAccount(acc.ID) {
			_ = e.apiClient.Ignore(ctx, ord.OrderID, ord.Account)
			continue
		}
		asgn := &core.Assignment{
			OrderID:         ord.OrderID,
			ServiceID:       svc.ServiceID,
			AccountID:       acc.ID,
			AccountUsername: acc.Username,
			Platform:        svc.Platform,
			Action:          svc.Action,
			TargetURL:       ord.URL,
			RewardMicroUSD:  api.USDToMicro(ord.Reward),
			Mode:            "batch",
			State:           "assigned",
			IssuedAt:        now,
			ExpiresAt:       now.Add(time.Duration(ttlSec) * time.Second),
		}
		if _, err := e.store.CreateAssignment(ctx, asgn); err != nil {
			e.accounts.UnlockAccount(acc.ID)
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer e.accounts.UnlockAccount(acc.ID)
			e.executeAssignment(ctx, *asgn, acc, svc, st, false)
		}()
	}
	wg.Wait()
}

func (e *Engine) dispatchSingleService(ctx context.Context, svc core.Service, st core.RuntimeSettings) {
	eligible := e.listEligibleAccounts(ctx, svc.Action, st)
	if len(eligible) == 0 {
		return
	}
	threads := st.WorkerThreads
	if threads < 1 {
		threads = st.MaxConcurrency
	}
	if threads < 1 {
		threads = 10
	}
	sem := make(chan struct{}, threads)
	var wg sync.WaitGroup
	for _, acc := range eligible {
		acc := acc
		if !e.accounts.TryLockAccount(acc.ID) {
			continue
		}
		ord, err := e.apiClient.GetOrder(ctx, svc.ServiceID, acc.Username)
		if err != nil {
			e.accounts.UnlockAccount(acc.ID)
			e.handleOrderFetchError(ctx, svc, err)
			var apiErr *api.APIError
			if errors.As(err, &apiErr) && (apiErr.Code == "flood" || apiErr.Code == "empty" || apiErr.Code == "service_not_for_software") {
				break
			}
			continue
		}
		now := time.Now().UTC()
		asgn := &core.Assignment{
			OrderID:         ord.ID,
			ServiceID:       svc.ServiceID,
			AccountID:       acc.ID,
			AccountUsername: acc.Username,
			Platform:        svc.Platform,
			Action:          svc.Action,
			TargetURL:       ord.URL,
			RewardMicroUSD:  api.USDToMicro(ord.Reward),
			Mode:            "single",
			State:           "assigned",
			IssuedAt:        now,
			ExpiresAt:       now.Add(600 * time.Second),
		}
		if _, err := e.store.CreateAssignment(ctx, asgn); err != nil {
			e.accounts.UnlockAccount(acc.ID)
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer e.accounts.UnlockAccount(acc.ID)
			e.executeAssignment(ctx, *asgn, &acc, svc, st, true)
		}()
	}
	wg.Wait()
}

func (e *Engine) executeAssignment(ctx context.Context, asgn core.Assignment, acc *core.Account, svc core.Service, st core.RuntimeSettings, singleCheck bool) {
	slot := e.registerThread(acc, asgn.Action, asgn.TargetURL, "fetching")
	defer e.unregisterThread(slot)

	// TTL safety guard: never start if < 30s left on 600s TTL
	if time.Until(asgn.ExpiresAt) < 30*time.Second {
		_ = e.apiClient.Ignore(ctx, asgn.OrderID, acc.Username)
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "ignored", "", "aborted: <30s TTL remaining", nil, nil, false)
		return
	}

	// Global per-second throttle
	if err := e.globalRate.wait(ctx, st.GlobalPerSecLimit); err != nil {
		return
	}

	// Humanized jitter delay (only in LIVE mode or when user configured >0 delay and not expired)
	minD := st.MinActionDelaySec
	maxD := st.MaxActionDelaySec
	if st.Mode == "live" && svc.RecommendedDelay > minD {
		minD = svc.RecommendedDelay
	}
	if maxD < minD {
		maxD = minD
	}
	if minD > 0 && st.Mode == "live" {
		jitter := minD
		if maxD > minD {
			jitter += rand.Intn(maxD - minD + 1)
		}
		// Ensure delay doesn't breach TTL
		if time.Duration(jitter)*time.Second < time.Until(asgn.ExpiresAt)-45*time.Second {
			t := time.NewTimer(time.Duration(jitter) * time.Second)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}

	e.updateThreadStage(slot, "executing")
	_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "executing", "", "", nil, nil, false)

	rtCtx, err := e.buildAccountRuntime(ctx, acc)
	if err != nil {
		_ = e.apiClient.Ignore(ctx, asgn.OrderID, acc.Username)
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "ignored", "", err.Error(), nil, nil, false)
		return
	}

	ex, err := e.registry.Get(asgn.Platform)
	if err != nil {
		_ = e.apiClient.Ignore(ctx, asgn.OrderID, acc.Username)
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "ignored", "", err.Error(), nil, nil, false)
		return
	}

	var execRes executor.ExecResult
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			if time.Until(asgn.ExpiresAt) < 45*time.Second || ctx.Err() != nil {
				break
			}
			backoff := time.Duration(attempt) * 1500 * time.Millisecond
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				break
			case <-t.C:
			}
		}
		execRes = ex.Execute(ctx, executor.ExecRequest{
			OrderID:   asgn.OrderID,
			Platform:  asgn.Platform,
			Action:    executor.ActionType(asgn.Action),
			TargetURL: asgn.TargetURL,
			Account:   rtCtx,
		})
		if execRes.Status != executor.ExecTransientError {
			break
		}
	}
	execAt := time.Now().UTC()

	// Strict anti-false-report gate: ONLY ExecVerified + VerifiedState==true can proceed to /report or /check!
	if execRes.Status == executor.ExecVerified && execRes.VerifiedState {
		e.updateThreadStage(slot, "reporting")
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "verified_pending_report", execRes.TargetID, "", &execAt, nil, false)
		e.syncRotatedSession(ctx, acc)
		acc.LastActionAt = &execAt
		acc.LastSeenAliveAt = &execAt
		if asgn.Action == "like" {
			acc.LikeHourUsed++
			acc.LikeDayUsed++
		} else if asgn.Action == "follow" {
			acc.FollowHourUsed++
			acc.FollowDayUsed++
		}
		_ = e.store.UpdateAccount(ctx, acc)

		if singleCheck {
			chk, err := e.apiClient.Check(ctx, asgn.OrderID, acc.Username)
			if err == nil && chk.OK {
				repAt := time.Now().UTC()
				state := "settled"
				ledStatus := "accrued"
				if chk.Status == "on_check" {
					state = "reported_on_check"
					ledStatus = "on_check"
				}
				_ = e.store.UpdateAssignmentState(ctx, asgn.ID, state, execRes.TargetID, "", &execAt, &repAt, true)
				rew := asgn.RewardMicroUSD
				if chk.Reward > 0 {
					rew = api.USDToMicro(chk.Reward)
				}
				_ = e.ledger.RecordReportedEarning(ctx, asgn.ID, acc.ID, asgn.Platform, asgn.Action, rew, ledStatus)
			}
		} else {
			// Push immediately to async micro-batch reporter (no waiting for slower accounts in the batch!)
			e.enqueueVerifiedReport(asgn)
		}
		if e.logger != nil {
			e.logger.Emit(ctx, "info", "ig_exec", "action_verified",
				fmt.Sprintf("Verified %s on %s with @%s (order #%d)", asgn.Action, asgn.TargetURL, acc.Username, asgn.OrderID),
				&acc.ID, &asgn.OrderID, map[string]any{"latency_ms": execRes.LatencyMs})
		}
		return
	}

	// Non-verified outcomes -> exact PR.SOCIAL release routing!
	switch execRes.Status {
	case executor.ExecTargetDead:
		_ = e.apiClient.Cancel(ctx, asgn.OrderID, acc.Username)
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "canceled", execRes.TargetID, execRes.ErrorMessage, &execAt, nil, false)
		if e.logger != nil {
			e.logger.Emit(ctx, "warn", "ig_exec", "target_canceled",
				fmt.Sprintf("Target dead/private for order #%d (%s) -> called /cancel", asgn.OrderID, execRes.ErrorCode),
				&acc.ID, &asgn.OrderID, nil)
		}
	case executor.ExecAccountChallenge:
		_ = e.apiClient.Ignore(ctx, asgn.OrderID, acc.Username)
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "ignored", "", execRes.ErrorMessage, &execAt, nil, false)
		e.quarantineAccount(ctx, acc, execRes.ErrorCode, execRes.ErrorMessage)
	case executor.ExecRateLimited:
		_ = e.apiClient.Ignore(ctx, asgn.OrderID, acc.Username)
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "ignored", "", execRes.ErrorMessage, &execAt, nil, false)
		e.syncRotatedSession(ctx, acc)
		cdMin := st.CooldownMinutes
		if cdMin < 1 {
			cdMin = 15
		}
		cd := time.Now().UTC().Add(time.Duration(cdMin) * time.Minute)
		acc.RestUntil = &cd
		acc.LocalStatus = "cooldown"
		acc.LastError = execRes.ErrorMessage
		_ = e.store.UpdateAccount(ctx, acc)
		if e.logger != nil {
			e.logger.Emit(ctx, "warn", "account", "account_cooldown",
				fmt.Sprintf("Account @%s placed in temporary COOLDOWN (%s) until %s", acc.Username, execRes.ErrorCode, cd.Format(time.RFC3339)),
				&acc.ID, &asgn.OrderID, nil)
		}
	default:
		_ = e.apiClient.Ignore(ctx, asgn.OrderID, acc.Username)
		_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "ignored", "", execRes.ErrorMessage, &execAt, nil, false)
		if e.logger != nil {
			e.logger.Emit(ctx, "warn", "ig_exec", "action_ignored",
				fmt.Sprintf("Ignored %s order #%d for @%s (%s: %s)", asgn.Action, asgn.OrderID, acc.Username, execRes.ErrorCode, core.Sanitize(execRes.ErrorMessage)),
				&acc.ID, &asgn.OrderID, nil)
		}
	}
}

func (e *Engine) flushPendingReports(ctx context.Context) {
	pending, err := e.store.ListAssignmentsByStates(ctx, []string{"verified_pending_report"}, 500)
	if err != nil || len(pending) == 0 {
		return
	}
	now := time.Now().UTC()
	batch := make([]api.ReportItem, 0, len(pending))
	byKey := make(map[string]core.Assignment, len(pending))
	for _, a := range pending {
		if now.After(a.ExpiresAt) {
			_ = e.store.UpdateAssignmentState(ctx, a.ID, "expired", "", "TTL expired before report flush", nil, nil, false)
			continue
		}
		batch = append(batch, api.ReportItem{OrderID: a.OrderID, Account: a.AccountUsername})
		byKey[fmt.Sprintf("%d:%s", a.OrderID, a.AccountUsername)] = a
	}
	if len(batch) == 0 {
		return
	}

	rep, err := e.apiClient.Report(ctx, batch)
	if err != nil {
		if e.logger != nil {
			e.logger.Warn(ctx, "api", "report_batch_retry", fmt.Sprintf("Batch /report failed (will retry idempotently): %v", err), nil)
		}
		return
	}
	repAt := time.Now().UTC()
	for _, r := range rep.Results {
		asgn, ok := byKey[fmt.Sprintf("%d:%s", r.OrderID, r.Account)]
		if !ok {
			continue
		}
		if r.OK {
			state := "settled"
			ledStatus := "accrued"
			if r.Status == "on_check" {
				state = "reported_on_check"
				ledStatus = "on_check"
			}
			_ = e.store.UpdateAssignmentState(ctx, asgn.ID, state, "", "", nil, &repAt, true)
			rew := asgn.RewardMicroUSD
			if r.Reward > 0 {
				rew = api.USDToMicro(r.Reward)
			}
			_ = e.ledger.RecordReportedEarning(ctx, asgn.ID, asgn.AccountID, asgn.Platform, asgn.Action, rew, ledStatus)
		} else {
			_ = e.store.UpdateAssignmentState(ctx, asgn.ID, "report_failed", "", r.Error, nil, nil, true)
			if r.Error == "account_not_linked" {
				if acc, err := e.store.GetAccount(ctx, asgn.AccountID); err == nil {
					acc.PRLinkStatus = "unlinked"
					_ = e.store.UpdateAccount(ctx, acc)
				}
			}
		}
	}
}

func (e *Engine) handleOrderFetchError(ctx context.Context, svc core.Service, err error) {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		if e.logger != nil {
			e.logger.Warn(ctx, "api", "fetch_error", fmt.Sprintf("Service #%d fetch error: %v", svc.ServiceID, err), nil)
		}
		return
	}
	switch apiErr.Code {
	case "service_not_for_software":
		_ = e.store.DisableSoftwareService(ctx, svc.ServiceID)
		if e.logger != nil {
			e.logger.Warn(ctx, "api", "service_blacklisted", fmt.Sprintf("Service #%d (%s) blacklisted: service_not_for_software", svc.ServiceID, svc.Name), nil)
		}
	case "empty":
		ra := apiErr.RetryAfter
		if ra <= 0 {
			ra = 60
		}
		_ = e.store.SetServiceEmptyCooldown(ctx, svc.ServiceID, time.Now().UTC().Add(time.Duration(ra)*time.Second))
		if e.logger != nil {
			e.logger.Info(ctx, "scheduler", "service_empty_cooldown", fmt.Sprintf("Service #%d empty -> cooldown %ds", svc.ServiceID, ra), nil)
		}
	case "flood":
		ra := apiErr.RetryAfter
		if ra <= 0 {
			ra = 60
		}
		// Respect the exact retry_after: set a service cooldown so we don't poll early and keep
		// getting flooded, which would cause us to miss orders during the wait window.
		_ = e.store.SetServiceEmptyCooldown(ctx, svc.ServiceID, time.Now().UTC().Add(time.Duration(ra)*time.Second))
		if e.logger != nil {
			e.logger.Warn(ctx, "api", "rate_flood", fmt.Sprintf("PR.SOCIAL flood on service #%d -> cooldown %ds", svc.ServiceID, ra), nil)
		}
	case "account_limit":
		ra := apiErr.RetryAfter
		if ra <= 0 {
			ra = 300
		}
		// account_limit (pace|hour|day): hold off this service until the account limit resets so the
		// next /getOrders call lands in a window where the account can actually be assigned.
		_ = e.store.SetServiceEmptyCooldown(ctx, svc.ServiceID, time.Now().UTC().Add(time.Duration(ra)*time.Second))
		if e.logger != nil {
			e.logger.Info(ctx, "scheduler", "account_limit_cooldown", fmt.Sprintf("Service #%d account_limit -> cooldown %ds (%s)", svc.ServiceID, ra, svc.Action), nil)
		}
	case "account_not_confirmed":
		if e.logger != nil {
			e.logger.Warn(ctx, "scheduler", "account_not_confirmed", fmt.Sprintf("Accounts pending IG confirmation exam (not_confirmed=%d, checking=%d)", apiErr.NotConfirmed, apiErr.Checking), nil)
		}
	default:
		if e.logger != nil {
			e.logger.Warn(ctx, "api", apiErr.Code, fmt.Sprintf("PR.SOCIAL error on service #%d: %v", svc.ServiceID, apiErr), nil)
		}
	}
}

func (e *Engine) listEligibleAccounts(ctx context.Context, action string, st core.RuntimeSettings) []core.Account {
	accs, err := e.store.ListAccounts(ctx, "instagram")
	if err != nil {
		return nil
	}
	now := time.Now().UTC()
	out := make([]core.Account, 0)
	for _, a := range accs {
		if !a.Enabled || a.IsPrivate || a.PRLinkStatus != "active" || a.PRCheckStatus == "failed" {
			continue
		}
		if a.LocalStatus == "banned" || a.LocalStatus == "checkpoint" || a.LocalStatus == "challenge" || a.LocalStatus == "logged_out" || a.LocalStatus == "disabled" {
			continue
		}
		if a.IGConfirmState != "confirmed" {
			continue
		}
		if a.RestUntil != nil && now.Before(*a.RestUntil) {
			continue
		}
		if e.accounts.IsAccountBusy(a.ID) {
			continue
		}
		caps := e.accounts.ComputeEffectiveCaps(a, st)
		if action == "like" {
			if a.LikeCooldownUntil != nil && now.Before(*a.LikeCooldownUntil) {
				continue
			}
			if a.LikeHourUsed >= caps.LikeHourCap || a.LikeDayUsed >= caps.LikeDayCap {
				continue
			}
		} else if action == "follow" {
			if a.FollowCooldownUntil != nil && now.Before(*a.FollowCooldownUntil) {
				continue
			}
			if a.FollowHourUsed >= caps.FollowHourCap || a.FollowDayUsed >= caps.FollowDayCap {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func (e *Engine) quarantineAccount(ctx context.Context, acc *core.Account, code, msg string) {
	e.syncRotatedSession(ctx, acc)
	status := "challenge"
	switch {
	case code == "checkpoint_required":
		status = "checkpoint"
	case code == "challenge_required":
		status = "challenge"
	case code == "login_required" || code == "login_wall_html" || code == "forbidden_csrf":
		status = "logged_out"
	}
	acc.LocalStatus = status
	acc.LastError = core.Sanitize(msg)
	_ = e.store.UpdateAccount(ctx, acc)
	e.accounts.InvalidateAccountClient(acc.ID)
	if e.logger != nil {
		e.logger.Emit(ctx, "error", "account", "account_quarantined",
			fmt.Sprintf("Quarantined @%s (%s): %s", acc.Username, status, core.Sanitize(msg)), &acc.ID, nil, nil)
	}
	e.sendTelegramAlertAsync(fmt.Sprintf("[CRITICAL] PR.SOCIAL Fleet: @%s dikarantina (%s): %s", acc.Username, status, core.Sanitize(msg)))
}

// BulkTestAccountsParallel tests selected (or all if empty) IG accounts concurrently using healthcheck_threads and emits SSE progress.
func (e *Engine) BulkTestAccountsParallel(ctx context.Context, ids []int64) ([]BulkAccountTestResult, error) {
	all, err := e.store.ListAccounts(ctx, "instagram")
	if err != nil {
		return nil, err
	}
	idSet := make(map[int64]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	targets := make([]core.Account, 0, len(all))
	for _, a := range all {
		if len(idSet) == 0 || idSet[a.ID] {
			targets = append(targets, a)
		}
	}
	total := len(targets)
	if total == 0 {
		return nil, nil
	}

	threads := e.store.GetSettings().HealthcheckThreads
	if threads < 1 {
		threads = 15
	}
	sem := make(chan struct{}, threads)
	results := make([]BulkAccountTestResult, total)
	var wg sync.WaitGroup
	var mu sync.Mutex
	doneCount := 0

	for i, a := range targets {
		i, a := i, a
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			res, err := e.TestAccountSession(ctx, a.ID)
			if err != nil {
				res = executor.AccountHealthResult{Alive: false, Status: "error", Error: core.Sanitize(err.Error())}
			}
			results[i] = BulkAccountTestResult{AccountID: a.ID, Username: a.Username, Result: res}
			mu.Lock()
			doneCount++
			d := doneCount
			mu.Unlock()
			if e.bus != nil {
				e.bus.Publish(core.StreamEvent{
					Type:      "bulk_progress",
					Timestamp: time.Now().UTC(),
					Payload: map[string]any{
						"op":         "test_ig",
						"done":       d,
						"total":      total,
						"account_id": a.ID,
						"username":   a.Username,
						"status":     res.Status,
						"alive":      res.Alive,
					},
				})
			}
		}()
	}
	wg.Wait()
	e.publishKPI()
	return results, nil
}

// BulkTestProxiesParallel tests selected (or all) proxies concurrently and emits SSE progress.
func (e *Engine) BulkTestProxiesParallel(ctx context.Context, ids []int64, opts account.ProxyTestOptions) ([]account.ProxyTestResult, error) {
	results, err := e.accounts.CheckProxiesParallel(ctx, ids, opts, func(done, total int, res account.ProxyTestResult) {
		if e.bus != nil {
			e.bus.Publish(core.StreamEvent{
				Type:      "bulk_progress",
				Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"op":         "test_proxy",
					"done":       done,
					"total":      total,
					"proxy_id":   res.ProxyID,
					"ok":         res.OK,
					"protocol":   res.Protocol,
					"exit_ip":    res.ExitIP,
					"latency_ms": res.LatencyMs,
					"error_code": res.ErrorCode,
				},
			})
		}
	})
	e.publishKPI()
	return results, err
}

// sendTelegramAlertAsync delivers optional non-blocking Telegram alerts if bot token & chat ID are configured.
func (e *Engine) sendTelegramAlertAsync(text string) {
	tok := e.store.GetTelegramBotToken()
	chatID := e.store.GetSettings().TelegramChatID
	if tok == "" || chatID == "" {
		return
	}
	go func() {
		payload, _ := json.Marshal(map[string]any{
			"chat_id": chatID,
			"text":    core.Sanitize(text),
		})
		req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", tok), bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		c := &http.Client{Timeout: 6 * time.Second}
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
}

// syncRotatedSession reloads the latest rotated cookies_enc and ig_www_claim from DB so UpdateAccount never clobbers Set-Cookie updates.
func (e *Engine) syncRotatedSession(ctx context.Context, acc *core.Account) {
	if acc == nil || acc.ID <= 0 {
		return
	}
	if latest, err := e.store.GetAccount(ctx, acc.ID); err == nil {
		acc.CookiesEnc = latest.CookiesEnc
		acc.KeyVersion = latest.KeyVersion
		acc.IGWWWClaim = latest.IGWWWClaim
	}
}

func (e *Engine) buildAccountRuntime(ctx context.Context, acc *core.Account) (executor.AccountRuntimeContext, error) {
	cookies, err := e.accounts.DecryptCookies(acc)
	if err != nil {
		return executor.AccountRuntimeContext{}, err
	}
	proxyURL := ""
	if acc.ProxyID != nil {
		if p, err := e.store.GetProxy(ctx, *acc.ProxyID); err == nil {
			proxyURL, _ = account.BuildProxyURL(e.store.Vault(), p)
		}
	}
	claim := acc.IGWWWClaim
	if claim == "" {
		claim = "0"
	}
	accID := acc.ID
	return executor.AccountRuntimeContext{
		AccountID:  acc.ID,
		Platform:   acc.Platform,
		Username:   acc.Username,
		PlatformID: acc.PlatformUID,
		Cookies:    cookies,
		IGWWWClaim: claim,
		ProxyURL:   proxyURL,
		TLSProfile: acc.TLSProfile,
		UserAgent:  acc.UserAgent,
		OnSessionUpdate: func(uCtx context.Context, updatedCookies *account.IGCookies, updatedWWWClaim string) error {
			return e.accounts.PersistSessionUpdate(uCtx, accID, updatedCookies, updatedWWWClaim)
		},
	}, nil
}

// healthSweepQuarantinedAccounts periodically re-evaluates quarantined/limited Instagram accounts
// so transient challenges (e.g. HTTP 302 redirects) auto-recover to idle/PENDING_CONFIRM when the
// session is genuinely healthy, instead of staying stuck forever.
func (e *Engine) healthSweepQuarantinedAccounts(ctx context.Context) {
	accs, err := e.store.ListAccounts(ctx, "instagram")
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for i := range accs {
		a := &accs[i]
		if !a.Enabled || a.IsPrivate {
			continue
		}
		switch a.LocalStatus {
		case "cooldown":
			// Return cooldown accounts to idle once their rest window has elapsed
			// (or if rest_until was never persisted). A feedback_required block is
			// temporary; without this the account stays parked in cooldown forever.
			if a.RestUntil == nil || !now.Before(*a.RestUntil) {
				a.LocalStatus = "idle"
				a.RestUntil = nil
				if a.LastError != "" && strings.Contains(a.LastError, "action block") {
					a.LastError = ""
				}
				_ = e.store.UpdateAccount(ctx, a)
				e.logger.Info(ctx, "account", "cooldown_recovered",
					fmt.Sprintf("Account @%s cooldown elapsed -> status=idle", a.Username), nil)
			}
		case "challenge", "checkpoint", "logged_out", "banned":
			_, _ = e.TestAccountSession(ctx, a.ID)
		}
	}
}

// TestAccountSession ("Test IG Session") verifies authenticated session + public visibility (is_private == false).
func (e *Engine) TestAccountSession(ctx context.Context, accountID int64) (executor.AccountHealthResult, error) {
	acc, err := e.store.GetAccount(ctx, accountID)
	if err != nil {
		return executor.AccountHealthResult{}, err
	}
	rtCtx, err := e.buildAccountRuntime(ctx, acc)
	if err != nil {
		return executor.AccountHealthResult{Alive: false, Status: "error", Error: core.Sanitize(err.Error())}, nil
	}
	ex, err := e.registry.Get(acc.Platform)
	if err != nil {
		return executor.AccountHealthResult{}, err
	}
	res := ex.CheckAccountHealth(ctx, rtCtx)
	e.syncRotatedSession(ctx, acc)
	now := time.Now().UTC()
	acc.LastHealthCheckAt = &now
	acc.IsPrivate = res.IsPrivate
	if res.PlatformID != "" {
		acc.PlatformUID = res.PlatformID
	}
	if res.Alive {
		acc.LastSeenAliveAt = &now
		acc.LastError = res.Warning
		if acc.LocalStatus == "logged_out" || acc.LocalStatus == "banned" || acc.LocalStatus == "challenge" || acc.LocalStatus == "checkpoint" {
			if acc.IGConfirmState == "confirmed" {
				acc.LocalStatus = "idle"
			} else {
				acc.LocalStatus = "PENDING_CONFIRM"
			}
		}
	} else {
		acc.LastError = res.Error
		if res.Status == "checkpoint" || res.Status == "challenge" || res.Status == "logged_out" || res.Status == "banned" {
			acc.LocalStatus = res.Status
		}
	}
	_ = e.store.UpdateAccount(ctx, acc)
	if e.logger != nil {
		lvl := "info"
		if !res.Alive || res.IsPrivate {
			lvl = "warn"
		}
		e.logger.Emit(ctx, lvl, "account", "test_ig_session",
			fmt.Sprintf("Test IG Session @%s: status=%s alive=%v private=%v (%dms)", acc.Username, res.Status, res.Alive, res.IsPrivate, res.LatencyMs),
			&acc.ID, nil, nil)
	}
	return res, nil
}

// SeedMockFleet populates sample Instagram accounts + proxies in MOCK mode for instant sandbox testing.
func (e *Engine) SeedMockFleet(ctx context.Context) (int, error) {
	if e.store.GetSettings().Mode != "mock" {
		return 0, errors.New("SeedMockFleet is only allowed in MOCK mode")
	}
	samples := []account.AddAccountInput{
		{Platform: "instagram", Username: "demo_ig_alpha", CookieString: "sessionid=55001122%3AmockA%3A1; csrftoken=mockcsrfA", ProxyString: "127.0.0.1:19001:demo:pass1", Country: "US", AccountAgeDays: 30},
		{Platform: "instagram", Username: "demo_ig_beta", CookieString: "sessionid=55003344%3AmockB%3A1; csrftoken=mockcsrfB", ProxyString: "127.0.0.1:19002:demo:pass2", Country: "ID", AccountAgeDays: 3},
		{Platform: "instagram", Username: "demo_ig_gamma", CookieString: "sessionid=55005566%3AmockC%3A1; csrftoken=mockcsrfC", Country: "US", AccountAgeDays: 14},
	}
	created := 0
	for _, s := range samples {
		if _, err := e.store.GetAccountByUsername(ctx, "instagram", s.Username); err == nil {
			continue
		}
		if _, err := e.accounts.AddAccount(ctx, s); err == nil {
			created++
		}
	}
	_, _ = e.SyncServices(ctx)
	_, _ = e.SyncAccountsWithPRSocial(ctx)
	e.publishKPI()
	return created, nil
}

func (e *Engine) publishKPI() {
	if e.bus == nil {
		return
	}
	e.bus.Publish(core.StreamEvent{
		Type:      "kpi",
		Timestamp: time.Now().UTC(),
		Payload: map[string]any{
			"running": e.running.Load(),
			"mode":    e.store.GetSettings().Mode,
		},
	})
}
