package worker_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/api"
	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
	"prsocial-fleet/internal/executor/instagram"
	"prsocial-fleet/internal/ledger"
	"prsocial-fleet/internal/mock"
	"prsocial-fleet/internal/worker"
)

func TestFullE2EFleetOnboardingExecutionCrashRecoveryAndChaos(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	vault, _ := core.NewVault(key, 1)
	st, err := core.OpenStore(filepath.Join(t.TempDir(), "e2e.db"), vault, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	_, _ = st.UpdateSettings(ctx, func(rs *core.RuntimeSettings) {
		rs.Mode = "mock"
		rs.WorkMode = "fleets"
		rs.MinActionDelaySec = 0
		rs.MaxActionDelaySec = 0
		rs.AutoConfirmIG = true
	})

	igMock := mock.NewIGMockServer()
	defer igMock.Close()
	prMock := mock.NewPRSocialMockServer(igMock)
	defer prMock.Close()

	bus := core.NewEventBus(64)
	logger := core.NewLogger("info", bus, st)
	apiClient := api.NewClient(func() (string, string) {
		return prMock.BaseURL(), prMock.DefaultToken()
	}, api.NewRateGuard(55))
	accMgr := account.NewManager(st, logger)
	reg := executor.NewRegistry()
	reg.Register(instagram.NewExecutor(func() (string, bool) {
		return igMock.BaseURL(), true
	}))
	ledSvc := ledger.NewService(st, logger)
	eng := worker.NewEngine(st, apiClient, accMgr, reg, ledSvc, bus, logger, prMock, igMock)

	// 1. Seed 3 mock IG accounts (start as PENDING_CONFIRM)
	created, err := eng.SeedMockFleet(ctx)
	if err != nil || created != 3 {
		t.Fatalf("SeedMockFleet failed: created=%d err=%v", created, err)
	}

	// 2. Run 1 tick -> auto-confirms all 3 accounts via GET /accounts/confirm?post=1 -> pulls Fleets orders -> verifies -> batch /report!
	eng.TickOnce(ctx)

	accs, _ := st.ListAccounts(ctx, "instagram")
	confirmed := 0
	for _, a := range accs {
		if a.IGConfirmState == "confirmed" {
			confirmed++
		}
	}
	if confirmed != 3 {
		t.Fatalf("expected all 3 IG accounts confirmed automatically, got %d", confirmed)
	}

	snap := prMock.Snapshot()
	if snap.SettledTotal == 0 {
		t.Fatalf("expected settled tasks > 0 in mock PR.SOCIAL, got %+v", snap)
	}
	sum, err := ledSvc.GetSummary(ctx, 14)
	if err != nil || sum.TotalUnpaidMicroUSD <= 0 || sum.FrozenMicroUSD != sum.TotalUnpaidMicroUSD {
		t.Fatalf("expected today's earnings recorded in frozen UTC ledger, got %+v err=%v", sum, err)
	}

	// 3. Test Crash Recovery: simulate 1 verified_pending_report + 1 unstarted assigned task
	// First pull one fresh order via mock directly for alpha
	ord, err := apiClient.GetOrder(ctx, 101, "demo_ig_alpha")
	if err != nil {
		t.Fatalf("getOrder for crash test: %v", err)
	}
	alphaAcc, _ := st.GetAccountByUsername(ctx, "instagram", "demo_ig_alpha")
	now := time.Now().UTC()
	_, _ = st.CreateAssignment(ctx, &core.Assignment{
		OrderID: ord.ID, ServiceID: 101, AccountID: alphaAcc.ID, AccountUsername: alphaAcc.Username,
		Platform: "instagram", Action: "like", TargetURL: ord.URL, RewardMicroUSD: 1200,
		Mode: "batch", State: "verified_pending_report", IssuedAt: now, ExpiresAt: now.Add(5 * time.Minute),
	})

	ord2, err := apiClient.GetOrder(ctx, 101, "demo_ig_beta")
	if err != nil {
		t.Fatalf("getOrder2 for crash test: %v", err)
	}
	betaAcc, _ := st.GetAccountByUsername(ctx, "instagram", "demo_ig_beta")
	_, _ = st.CreateAssignment(ctx, &core.Assignment{
		OrderID: ord2.ID, ServiceID: 101, AccountID: betaAcc.ID, AccountUsername: betaAcc.Username,
		Platform: "instagram", Action: "like", TargetURL: ord2.URL, RewardMicroUSD: 1200,
		Mode: "batch", State: "assigned", IssuedAt: now, ExpiresAt: now.Add(5 * time.Minute),
	})

	flushed, released, _ := eng.RecoverOnStartup(ctx)
	if flushed != 1 || released != 1 {
		t.Fatalf("expected crash recovery flushed=1 released=1, got flushed=%d released=%d", flushed, released)
	}

	// 4. Chaos test: IG HTML login wall MUST quarantine account and call /ignore (NEVER false-report)
	igMock.SetAccountFault("demo_ig_gamma", mock.IGFaultLoginWall)
	// 4b. Also enable Set-Cookie + x-ig-set-www-claim rotation on IG mock and verify DB vault persistence!
	igMock.SetSessionRotation("vault_rotated_csrf_555", "VLT_RUR", "hmac.AR_VAULT_CLAIM_123")
	// 4c. Inject feedback_required spam=true on demo_ig_beta -> MUST enter temporary COOLDOWN (not banned/logged_out!)
	igMock.SetAccountFault("demo_ig_beta", mock.IGFaultFeedbackSpam)
	eng.TickOnce(ctx)

	gammaAcc, _ := st.GetAccountByUsername(ctx, "instagram", "demo_ig_gamma")
	if gammaAcc.LocalStatus != "logged_out" {
		t.Fatalf("expected demo_ig_gamma quarantined as logged_out on HTML login wall, got %s", gammaAcc.LocalStatus)
	}
	betaAcc2, _ := st.GetAccountByUsername(ctx, "instagram", "demo_ig_beta")
	if betaAcc2.LocalStatus != "cooldown" || betaAcc2.RestUntil == nil {
		t.Fatalf("expected demo_ig_beta in temporary cooldown on feedback_required spam=true, got status=%s rest=%v", betaAcc2.LocalStatus, betaAcc2.RestUntil)
	}
	// Verify alpha's rotated Set-Cookie & ig_www_claim persisted encrypted in SQLite vault!
	alphaReloaded, _ := st.GetAccountByUsername(ctx, "instagram", "demo_ig_alpha")
	if alphaReloaded.IGWWWClaim != "hmac.AR_VAULT_CLAIM_123" {
		t.Fatalf("expected alpha ig_www_claim persisted in DB, got %q", alphaReloaded.IGWWWClaim)
	}
	alphaCookies, err := accMgr.DecryptCookies(alphaReloaded)
	if err != nil || alphaCookies.CSRFToken != "vault_rotated_csrf_555" || alphaCookies.RUR != "VLT_RUR" {
		t.Fatalf("expected rotated Set-Cookie persisted in AES-256-GCM vault, got %+v err=%v", alphaCookies, err)
	}
	igMock.SetAccountFault("demo_ig_beta", mock.IGFaultNone)

	// 5. Dead account scenario -> Pre-Withdraw Health Check flags SOFTWARE_RETURN_NEEDED
	prMock.SetScenario(mock.ScenarioDeadAccount, 1, []string{"demo_ig_alpha"})
	preRep, err := ledSvc.RunPreWithdrawHealthCheck(ctx, func(ctx context.Context, accountID int64) executor.AccountHealthResult {
		r, _ := eng.TestAccountSession(ctx, accountID)
		return r
	})
	if err != nil {
		t.Fatal(err)
	}
	if preRep.ReturnNeededCount == 0 || preRep.CanWithdrawSafely {
		t.Fatalf("expected PreWithdrawHealthCheck to detect dead account return_needed, got %+v", preRep)
	}
}

// slowParallelExecutor records peak concurrent goroutines & per-account exclusivity to prove true parallel multi-threading.
type slowParallelExecutor struct {
	delay     time.Duration
	inFlight  int64
	peak      int64
	perAcct   map[int64]int
	doubleHit bool
	mu        sync.Mutex
}

func (s *slowParallelExecutor) Platform() string { return "instagram" }
func (s *slowParallelExecutor) SupportedActions() []executor.ActionType {
	return []executor.ActionType{executor.ActionLike, executor.ActionFollow}
}
func (s *slowParallelExecutor) Execute(ctx context.Context, req executor.ExecRequest) executor.ExecResult {
	s.mu.Lock()
	s.inFlight++
	if s.inFlight > s.peak {
		s.peak = s.inFlight
	}
	if s.perAcct == nil {
		s.perAcct = make(map[int64]int)
	}
	s.perAcct[req.Account.AccountID]++
	if s.perAcct[req.Account.AccountID] > 1 {
		s.doubleHit = true
	}
	s.mu.Unlock()

	time.Sleep(s.delay)

	s.mu.Lock()
	s.perAcct[req.Account.AccountID]--
	s.inFlight--
	s.mu.Unlock()

	return executor.ExecResult{
		Status:        executor.ExecVerified,
		TargetID:      "999888777",
		HTTPStatus:    200,
		LatencyMs:     s.delay.Milliseconds(),
		VerifiedState: true,
	}
}
func (s *slowParallelExecutor) CheckAccountHealth(ctx context.Context, acct executor.AccountRuntimeContext) executor.AccountHealthResult {
	return executor.AccountHealthResult{Alive: true, Status: "alive", PlatformID: acct.PlatformID}
}

func TestParallelMultiAccountWorkerPoolAndAsyncReporter(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	vault, _ := core.NewVault(key, 1)
	st, err := core.OpenStore(filepath.Join(t.TempDir(), "parallel.db"), vault, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	_, _ = st.UpdateSettings(ctx, func(rs *core.RuntimeSettings) {
		rs.Mode = "mock"
		rs.WorkMode = "fleets"
		rs.WorkerThreads = 8
		rs.ReportFlushSize = 3
		rs.ReportFlushSec = 1
		rs.GlobalPerSecLimit = 50
		rs.MinActionDelaySec = 0
		rs.MaxActionDelaySec = 0
		rs.AutoConfirmIG = false
	})

	igMock := mock.NewIGMockServer()
	defer igMock.Close()
	prMock := mock.NewPRSocialMockServer(igMock)
	defer prMock.Close()

	bus := core.NewEventBus(128)
	logger := core.NewLogger("info", bus, st)
	apiClient := api.NewClient(func() (string, string) {
		return prMock.BaseURL(), prMock.DefaultToken()
	}, api.NewRateGuard(55))
	accMgr := account.NewManager(st, logger)
	slowExec := &slowParallelExecutor{delay: 120 * time.Millisecond}
	reg := executor.NewRegistry()
	reg.Register(slowExec)
	ledSvc := ledger.NewService(st, logger)
	eng := worker.NewEngine(st, apiClient, accMgr, reg, ledSvc, bus, logger, prMock, igMock)

	// Add 6 accounts, link to PR.SOCIAL mock, then mark confirmed on both mock + DB so all 6 dispatch simultaneously!
	for i := 1; i <= 6; i++ {
		uname := fmt.Sprintf("par_worker_%02d", i)
		_, err := accMgr.AddAccount(ctx, account.AddAccountInput{
			Platform:     "instagram",
			Username:     uname,
			CookieString: fmt.Sprintf("sessionid=%d%%3Amock%%3A1; csrftoken=csrf%d", 70000+i, i),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, _ = eng.SyncServices(ctx)
	_, _ = eng.SyncAccountsWithPRSocial(ctx)
	for i := 1; i <= 6; i++ {
		uname := fmt.Sprintf("par_worker_%02d", i)
		prMock.MarkAccountConfirmed(uname)
		acc, err := st.GetAccountByUsername(ctx, "instagram", uname)
		if err != nil {
			t.Fatal(err)
		}
		acc.PRLinkStatus = "active"
		acc.IGConfirmState = "confirmed"
		acc.LocalStatus = "idle"
		acc.IGWarmup = false
		_ = st.UpdateAccount(ctx, acc)
	}

	// Execute 1 Fleets tick -> must run >= 5 accounts concurrently & settle via async micro-batch reporter!
	start := time.Now()
	eng.TickOnce(ctx)
	elapsed := time.Since(start)
	eng.Stop()

	if slowExec.doubleHit {
		t.Fatal("RACE VIOLATION: same account executed two assignments concurrently")
	}
	if slowExec.peak < 5 {
		t.Fatalf("expected >= 5 accounts executing in parallel simultaneously, got peak=%d (elapsed=%v)", slowExec.peak, elapsed)
	}
	snap := prMock.Snapshot()
	if snap.SettledTotal < 6 {
		t.Fatalf("expected >= 6 settled tasks flushed via micro-batch reporter, got %+v", snap)
	}
}
