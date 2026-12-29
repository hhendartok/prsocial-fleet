package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/api"
	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
	"prsocial-fleet/internal/ledger"
	"prsocial-fleet/internal/mock"
	"prsocial-fleet/internal/worker"
)

//go:embed static/*
var staticFS embed.FS

const sessionCookieName = "prsocial_fleet_sid"

type Server struct {
	store     *core.Store
	engine    *worker.Engine
	accounts  *account.Manager
	apiClient *api.Client
	ledger    *ledger.Service
	bus       *core.EventBus
	logger    *core.Logger
	prMock    *mock.PRSocialMockServer
	igMock    *mock.IGMockServer

	adminUser string
	adminPass string

	sessMu   sync.RWMutex
	sessions map[string]time.Time
}

func NewServer(
	cfg *core.BootstrapConfig,
	store *core.Store,
	engine *worker.Engine,
	accounts *account.Manager,
	apiClient *api.Client,
	ledgerSvc *ledger.Service,
	bus *core.EventBus,
	logger *core.Logger,
	prMock *mock.PRSocialMockServer,
	igMock *mock.IGMockServer,
) *Server {
	return &Server{
		store:     store,
		engine:    engine,
		accounts:  accounts,
		apiClient: apiClient,
		ledger:    ledgerSvc,
		bus:       bus,
		logger:    logger,
		prMock:    prMock,
		igMock:    igMock,
		adminUser: cfg.DashboardAdminUser,
		adminPass: cfg.DashboardAdminPass,
		sessions:  make(map[string]time.Time),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Public endpoints
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"running": s.engine.IsRunning(),
			"mode":    s.store.GetSettings().Mode,
		})
	})
	mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/v1/auth/me", s.handleMe)

	// Protected API endpoints
	mux.HandleFunc("GET /api/v1/overview", s.requireAuth(s.handleOverview))
	mux.HandleFunc("GET /api/v1/runtime/workers", s.requireAuth(s.handleRuntimeWorkers))
	mux.HandleFunc("GET /api/v1/telemetry/timeseries", s.requireAuth(s.handleTelemetryTimeseries))
	mux.HandleFunc("GET /api/v1/telemetry/alerts", s.requireAuth(s.handleTelemetryAlerts))
	mux.HandleFunc("GET /api/v1/api-health", s.requireAuth(s.handleAPIHealthProbe))
	mux.HandleFunc("POST /api/v1/worker/start", s.requireAuth(s.handleWorkerStart))
	mux.HandleFunc("POST /api/v1/worker/stop", s.requireAuth(s.handleWorkerStop))
	mux.HandleFunc("POST /api/v1/worker/tick", s.requireAuth(s.handleWorkerTick))

	mux.HandleFunc("GET /api/v1/settings", s.requireAuth(s.handleGetSettings))
	mux.HandleFunc("PATCH /api/v1/settings", s.requireAuth(s.handlePatchSettings))

	mux.HandleFunc("GET /api/v1/services", s.requireAuth(s.handleListServices))
	mux.HandleFunc("POST /api/v1/services/sync", s.requireAuth(s.handleSyncServices))
	mux.HandleFunc("PATCH /api/v1/services/{id}", s.requireAuth(s.handlePatchService))

	mux.HandleFunc("GET /api/v1/accounts", s.requireAuth(s.handleListAccounts))
	mux.HandleFunc("POST /api/v1/accounts", s.requireAuth(s.handleCreateAccount))
	mux.HandleFunc("POST /api/v1/accounts/bulk-import", s.requireAuth(s.handleBulkImportAccounts))
	mux.HandleFunc("POST /api/v1/accounts/bulk-test", s.requireAuth(s.handleBulkTestAccounts))
	mux.HandleFunc("POST /api/v1/accounts/bulk-action", s.requireAuth(s.handleBulkAccountAction))
	mux.HandleFunc("POST /api/v1/accounts/sync-prsocial", s.requireAuth(s.handleSyncAccountsPRSocial))
	mux.HandleFunc("PATCH /api/v1/accounts/{id}", s.requireAuth(s.handlePatchAccount))
	mux.HandleFunc("DELETE /api/v1/accounts/{id}", s.requireAuth(s.handleDeleteAccount))
	mux.HandleFunc("POST /api/v1/accounts/{id}/start", s.requireAuth(s.handleStartAccount))
	mux.HandleFunc("POST /api/v1/accounts/{id}/stop", s.requireAuth(s.handleStopAccount))
	mux.HandleFunc("POST /api/v1/accounts/{id}/test-session", s.requireAuth(s.handleTestAccountSession))
	mux.HandleFunc("POST /api/v1/accounts/{id}/confirm-post", s.requireAuth(s.handleConfirmAccountPost))

	mux.HandleFunc("GET /api/v1/proxies", s.requireAuth(s.handleListProxies))
	mux.HandleFunc("POST /api/v1/proxies", s.requireAuth(s.handleCreateProxy))
	mux.HandleFunc("POST /api/v1/proxies/bulk-import", s.requireAuth(s.handleBulkImportProxies))
	mux.HandleFunc("POST /api/v1/proxies/bulk-test", s.requireAuth(s.handleBulkTestProxies))
	mux.HandleFunc("POST /api/v1/proxies/{id}/test", s.requireAuth(s.handleTestSingleProxy))
	mux.HandleFunc("DELETE /api/v1/proxies/{id}", s.requireAuth(s.handleDeleteProxy))
	mux.HandleFunc("POST /api/v1/proxies/check-all", s.requireAuth(s.handleCheckAllProxies))

	mux.HandleFunc("GET /api/v1/assignments", s.requireAuth(s.handleListAssignments))
	mux.HandleFunc("GET /api/v1/logs", s.requireAuth(s.handleListLogs))
	mux.HandleFunc("GET /api/v1/stream", s.requireAuth(s.handleSSEStream))

	mux.HandleFunc("GET /api/v1/ledger/summary", s.requireAuth(s.handleLedgerSummary))
	mux.HandleFunc("GET /api/v1/ledger/accounts", s.requireAuth(s.handleLedgerAccounts))
	mux.HandleFunc("GET /api/v1/ledger/payouts", s.requireAuth(s.handleListPayouts))
	mux.HandleFunc("POST /api/v1/ledger/pre-withdraw-check", s.requireAuth(s.handlePreWithdrawCheck))
	mux.HandleFunc("POST /api/v1/ledger/return-account", s.requireAuth(s.handleReturnAccount))
	mux.HandleFunc("POST /api/v1/ledger/payouts", s.requireAuth(s.handleRecordWithdraw))

	// Mock Sandbox controls
	mux.HandleFunc("GET /api/v1/mock/state", s.requireAuth(s.handleMockState))
	mux.HandleFunc("POST /api/v1/mock/scenario", s.requireAuth(s.handleMockScenario))
	mux.HandleFunc("POST /api/v1/mock/seed", s.requireAuth(s.handleMockSeed))
	mux.HandleFunc("POST /api/v1/mock/ig-fault", s.requireAuth(s.handleMockIGFault))

	// Embedded UI static files
	sub, err := fs.Sub(staticFS, "static")
	if err == nil {
		fileServer := http.FileServer(http.FS(sub))
		mux.Handle("/", fileServer)
	}

	return securityHeadersMiddleware(mux)
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// --- Auth ---

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid login JSON")
		return
	}
	userOK := subtle.ConstantTimeCompare([]byte(req.Username), []byte(s.adminUser)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(req.Password), []byte(s.adminPass)) == 1
	if !userOK || !passOK {
		writeErr(w, http.StatusUnauthorized, "invalid_credentials", "Username atau password salah")
		return
	}

	b := make([]byte, 32)
	_, _ = rand.Read(b)
	sid := hex.EncodeToString(b)
	exp := time.Now().Add(24 * time.Hour)

	s.sessMu.Lock()
	s.sessions[sid] = exp
	s.sessMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": s.adminUser, "token": sid})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		s.sessMu.Lock()
		delete(s.sessions, c.Value)
		s.sessMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "username": s.adminUser})
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	var sid string
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		sid = c.Value
	} else if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		sid = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if sid == "" {
		return false
	}
	s.sessMu.RLock()
	exp, ok := s.sessions[sid]
	s.sessMu.RUnlock()
	if !ok || time.Now().After(exp) {
		return false
	}
	return true
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthenticated(r) {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "Login diperlukan")
			return
		}
		next(w, r)
	}
}

// --- Overview & Worker Control ---

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := s.store.GetSettings()
	accs, _ := s.store.ListAccounts(ctx, "")
	proxies, _ := s.store.ListProxies(ctx)
	ledSum, _ := s.ledger.GetSummary(ctx, 14)
	ts24, _ := s.store.GetHourlyTelemetry24h(ctx)
	alerts, _ := s.store.ListRecentAlerts(ctx, 15)
	todayTasks, _ := s.store.CountTodayTasks(ctx)

	var totalAcc, readyAcc, confirmAcc, warmingAcc, cooldownAcc, quarantinedAcc, disabledAcc, privateAcc int
	for _, a := range accs {
		totalAcc++
		if a.IsPrivate {
			privateAcc++
		}
		switch a.LocalStatus {
		case "PENDING_CONFIRM":
			confirmAcc++
		case "WARMING":
			warmingAcc++
			readyAcc++
		case "idle", "working":
			readyAcc++
		case "cooldown":
			cooldownAcc++
		case "disabled":
			disabledAcc++
		case "checkpoint", "challenge", "logged_out", "banned":
			quarantinedAcc++
		}
	}

	// Fleet Health Score (0-100) weighted by healthy/warming/confirm vs quarantined/private
	healthScore := 100
	if totalAcc > 0 {
		healthyWeight := float64(readyAcc)*1.0 + float64(confirmAcc)*0.65 + float64(cooldownAcc)*0.5
		raw := int((healthyWeight / float64(totalAcc)) * 100)
		raw -= privateAcc * 5
		if raw < 0 {
			raw = 0
		}
		if raw > 100 {
			raw = 100
		}
		healthScore = raw
	}

	var likes24, follows24, failed24, rl24 int
	for _, p := range ts24 {
		likes24 += p.LikesOK
		follows24 += p.FollowsOK
		failed24 += p.Failed
		rl24 += p.RateLimited
	}
	total24 := likes24 + follows24 + failed24
	successRate24 := 100.0
	if total24 > 0 {
		successRate24 = (float64(likes24+follows24) / float64(total24)) * 100
	}

	var mockSnap *mock.MockStateSnapshot
	if s.prMock != nil {
		sn := s.prMock.Snapshot()
		mockSnap = &sn
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"running":            s.engine.IsRunning(),
		"settings":           st,
		"pr_health":          s.engine.LastHealth(),
		"rate_guard":         s.apiClient.Guard().Stats(),
		"sse_clients":        s.bus.SubscriberCount(),
		"active_threads":     s.engine.ActiveThreads(),
		"fleet_health_score": healthScore,
		"today_tasks":        todayTasks,
		"daily_task_cap":     25000,
		"summary_24h": map[string]any{
			"likes_ok":         likes24,
			"follows_ok":       follows24,
			"failed":           failed24,
			"rate_limited":     rl24,
			"success_rate_pct": successRate24,
		},
		"timeseries_24h": ts24,
		"recent_alerts":  alerts,
		"accounts_stats": map[string]int{
			"total":           totalAcc,
			"ready":           readyAcc,
			"pending_confirm": confirmAcc,
			"warming":         warmingAcc,
			"cooldown":        cooldownAcc,
			"quarantined":     quarantinedAcc,
			"disabled":        disabledAcc,
			"private_warning": privateAcc,
		},
		"proxies_total": len(proxies),
		"ledger":        ledSum,
		"mock":          mockSnap,
	})
}

func (s *Server) handleRuntimeWorkers(w http.ResponseWriter, r *http.Request) {
	st := s.store.GetSettings()
	writeJSON(w, http.StatusOK, map[string]any{
		"running":        s.engine.IsRunning(),
		"worker_threads": st.WorkerThreads,
		"active":         s.engine.ActiveThreads(),
	})
}

func (s *Server) handleTelemetryTimeseries(w http.ResponseWriter, r *http.Request) {
	pts, err := s.store.GetHourlyTelemetry24h(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "telemetry_error", err.Error())
		return
	}
	var likes, follows, failed, rl int
	var earned int64
	for _, p := range pts {
		likes += p.LikesOK
		follows += p.FollowsOK
		failed += p.Failed
		rl += p.RateLimited
		earned += p.EarnedMicroUSD
	}
	sr := 100.0
	if likes+follows+failed > 0 {
		sr = float64(likes+follows) / float64(likes+follows+failed) * 100
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"points": pts,
		"summary_24h": map[string]any{
			"likes_ok":         likes,
			"follows_ok":       follows,
			"failed":           failed,
			"rate_limited":     rl,
			"earned_micro_usd": earned,
			"success_rate_pct": sr,
		},
	})
}

func (s *Server) handleTelemetryAlerts(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	alerts, err := s.store.ListRecentAlerts(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "alerts_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"alerts": alerts})
}

func (s *Server) handleAPIHealthProbe(w http.ResponseWriter, r *http.Request) {
	h, err := s.apiClient.Health(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "health_probe_failed", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func (s *Server) handleWorkerStart(w http.ResponseWriter, r *http.Request) {
	s.engine.Start(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "running": s.engine.IsRunning()})
}

func (s *Server) handleWorkerStop(w http.ResponseWriter, r *http.Request) {
	s.engine.Stop()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "running": s.engine.IsRunning()})
}

func (s *Server) handleWorkerTick(w http.ResponseWriter, r *http.Request) {
	s.engine.TickOnce(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Hot-Reload Settings ---

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.GetSettings())
}

func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode                *string `json:"mode"`
		WorkMode            *string `json:"work_mode"`
		PRSocialBaseURL     *string `json:"prsocial_base_url"`
		APIToken            *string `json:"api_token"` // write-only!
		TelegramBotToken    *string `json:"telegram_bot_token"` // write-only!
		TelegramChatID      *string `json:"telegram_chat_id"`
		PollIntervalSec     *int    `json:"poll_interval_sec"`
		MinActionDelaySec   *int    `json:"min_action_delay_sec"`
		MaxActionDelaySec   *int    `json:"max_action_delay_sec"`
		MaxConcurrency      *int    `json:"max_concurrency"`
		WorkerThreads       *int    `json:"worker_threads"`
		HealthcheckThreads  *int    `json:"healthcheck_threads"`
		ReportFlushSize     *int    `json:"report_flush_size"`
		ReportFlushSec      *int    `json:"report_flush_sec"`
		BatchSize           *int    `json:"batch_size"`
		LikeHourCap         *int    `json:"like_hour_cap"`
		LikeDayCap          *int    `json:"like_day_cap"`
		FollowHourCap       *int    `json:"follow_hour_cap"`
		FollowDayCap        *int    `json:"follow_day_cap"`
		WarmupDays          *int    `json:"warmup_days"`
		WarmupFactorPercent *int    `json:"warmup_factor_percent"`
		CooldownMinutes     *int    `json:"cooldown_minutes"`
		LikeVerifyMinutes   *int    `json:"like_verify_minutes"`
		FollowVerifyHours   *int    `json:"follow_verify_hours"`
		AutoConfirmIG       *bool   `json:"auto_confirm_ig"`
		GlobalPerSecLimit   *int    `json:"global_per_sec_limit"`
		ProxyTimeoutSec     *int    `json:"proxy_timeout_sec"`
		DefaultProxyScheme  *string `json:"default_proxy_scheme"`
		ProxyFailThreshold  *int    `json:"proxy_fail_threshold"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid settings payload")
		return
	}
	ctx := r.Context()
	if req.APIToken != nil && strings.TrimSpace(*req.APIToken) != "" {
		if err := s.store.SetAPIToken(ctx, *req.APIToken); err != nil {
			writeErr(w, http.StatusInternalServerError, "token_save_error", core.Sanitize(err.Error()))
			return
		}
		if s.prMock != nil {
			s.prMock.AllowToken(*req.APIToken)
		}
	}
	if req.TelegramBotToken != nil && strings.TrimSpace(*req.TelegramBotToken) != "" {
		if err := s.store.SetTelegramBotToken(ctx, *req.TelegramBotToken); err != nil {
			writeErr(w, http.StatusInternalServerError, "telegram_token_error", core.Sanitize(err.Error()))
			return
		}
	}
	updated, err := s.store.UpdateSettings(ctx, func(rs *core.RuntimeSettings) {
		if req.Mode != nil {
			rs.Mode = strings.ToLower(strings.TrimSpace(*req.Mode))
		}
		if req.WorkMode != nil {
			rs.WorkMode = strings.ToLower(strings.TrimSpace(*req.WorkMode))
		}
		if req.PRSocialBaseURL != nil && strings.TrimSpace(*req.PRSocialBaseURL) != "" {
			rs.PRSocialBaseURL = strings.TrimSpace(*req.PRSocialBaseURL)
		}
		if req.TelegramChatID != nil {
			rs.TelegramChatID = strings.TrimSpace(*req.TelegramChatID)
		}
		if req.PollIntervalSec != nil {
			rs.PollIntervalSec = *req.PollIntervalSec
		}
		if req.MinActionDelaySec != nil {
			rs.MinActionDelaySec = *req.MinActionDelaySec
		}
		if req.MaxActionDelaySec != nil {
			rs.MaxActionDelaySec = *req.MaxActionDelaySec
		}
		if req.WorkerThreads != nil {
			rs.WorkerThreads = *req.WorkerThreads
			rs.MaxConcurrency = *req.WorkerThreads
		} else if req.MaxConcurrency != nil {
			rs.MaxConcurrency = *req.MaxConcurrency
			rs.WorkerThreads = *req.MaxConcurrency
		}
		if req.HealthcheckThreads != nil {
			rs.HealthcheckThreads = *req.HealthcheckThreads
		}
		if req.ReportFlushSize != nil {
			rs.ReportFlushSize = *req.ReportFlushSize
		}
		if req.ReportFlushSec != nil {
			rs.ReportFlushSec = *req.ReportFlushSec
		}
		if req.BatchSize != nil {
			rs.BatchSize = *req.BatchSize
		}
		if req.LikeHourCap != nil {
			rs.LikeHourCap = *req.LikeHourCap
		}
		if req.LikeDayCap != nil {
			rs.LikeDayCap = *req.LikeDayCap
		}
		if req.FollowHourCap != nil {
			rs.FollowHourCap = *req.FollowHourCap
		}
		if req.FollowDayCap != nil {
			rs.FollowDayCap = *req.FollowDayCap
		}
		if req.WarmupDays != nil {
			rs.WarmupDays = *req.WarmupDays
		}
		if req.WarmupFactorPercent != nil {
			rs.WarmupFactorPercent = *req.WarmupFactorPercent
		}
		if req.CooldownMinutes != nil {
			rs.CooldownMinutes = *req.CooldownMinutes
		}
		if req.LikeVerifyMinutes != nil {
			rs.LikeVerifyMinutes = *req.LikeVerifyMinutes
		}
		if req.FollowVerifyHours != nil {
			rs.FollowVerifyHours = *req.FollowVerifyHours
		}
		if req.AutoConfirmIG != nil {
			rs.AutoConfirmIG = *req.AutoConfirmIG
		}
		if req.GlobalPerSecLimit != nil {
			rs.GlobalPerSecLimit = *req.GlobalPerSecLimit
		}
		if req.ProxyTimeoutSec != nil {
			rs.ProxyTimeoutSec = *req.ProxyTimeoutSec
		}
		if req.DefaultProxyScheme != nil {
			rs.DefaultProxyScheme = strings.ToLower(strings.TrimSpace(*req.DefaultProxyScheme))
		}
		if req.ProxyFailThreshold != nil {
			rs.ProxyFailThreshold = *req.ProxyFailThreshold
		}
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "settings_error", core.Sanitize(err.Error()))
		return
	}
	if req.Mode != nil {
		s.accounts.InvalidateAllClients()
	}
	if s.logger != nil {
		s.logger.Info(ctx, "web", "settings_hot_reloaded",
			fmt.Sprintf("Settings hot-reloaded (mode=%s, work_mode=%s, concurrency=%d)", updated.Mode, updated.WorkMode, updated.MaxConcurrency), nil)
	}
	writeJSON(w, http.StatusOK, updated)
}

// --- Services ---

func (s *Server) handleListServices(w http.ResponseWriter, r *http.Request) {
	svcs, err := s.store.ListServices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": svcs})
}

func (s *Server) handleSyncServices(w http.ResponseWriter, r *http.Request) {
	svcs, err := s.engine.SyncServices(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "sync_failed", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": svcs})
}

func (s *Server) handlePatchService(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_id", "invalid service id")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid payload")
		return
	}
	if err := s.store.SetServiceEnabled(r.Context(), id, req.Enabled); err != nil {
		writeErr(w, http.StatusBadRequest, "service_update_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Accounts ---

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accs, err := s.store.ListAccounts(r.Context(), r.URL.Query().Get("platform"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accs})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var in account.AddAccountInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid account payload")
		return
	}
	acc, err := s.accounts.AddAccount(r.Context(), in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "account_create_error", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, acc)
}

func (s *Server) handleBulkImportAccounts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text               string `json:"text"`
		DefaultProxyScheme string `json:"default_proxy_scheme"`
		DryRun             bool   `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid bulk payload")
		return
	}
	scheme := req.DefaultProxyScheme
	if scheme == "" || scheme == "auto" {
		scheme = s.store.GetSettings().DefaultProxyScheme
	}
	results := s.accounts.BulkImportWithScheme(r.Context(), req.Text, scheme, req.DryRun)
	okCount, failCount := 0, 0
	for _, r := range results {
		if r.OK {
			okCount++
		} else {
			failCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dry_run": req.DryRun,
		"ok":      okCount,
		"failed":  failCount,
		"results": results,
	})
}

func (s *Server) handleBulkTestAccounts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountIDs []int64 `json:"account_ids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	results, err := s.engine.BulkTestAccountsParallel(r.Context(), req.AccountIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "bulk_test_error", core.Sanitize(err.Error()))
		return
	}
	alive, dead, priv := 0, 0, 0
	for _, r := range results {
		if r.Result.Alive {
			alive++
			if r.Result.IsPrivate {
				priv++
			}
		} else {
			dead++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tested":          len(results),
		"alive":           alive,
		"dead":            dead,
		"private_warning": priv,
		"results":         results,
	})
}

func (s *Server) handleBulkAccountAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountIDs []int64 `json:"account_ids"`
		Action     string  `json:"action"` // pause | resume | assign_proxy
		ProxyID    *int64  `json:"proxy_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.AccountIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "bad_json", "account_ids and action required")
		return
	}
	ctx := r.Context()
	updated := 0
	for _, id := range req.AccountIDs {
		switch req.Action {
		case "pause":
			if err := s.store.SetAccountEnabled(ctx, id, false); err == nil {
				s.accounts.InvalidateAccountClient(id)
				updated++
			}
		case "resume":
			if err := s.store.SetAccountEnabled(ctx, id, true); err == nil {
				updated++
			}
		case "assign_proxy":
			if acc, err := s.store.GetAccount(ctx, id); err == nil {
				if req.ProxyID != nil && *req.ProxyID > 0 {
					pid := *req.ProxyID
					acc.ProxyID = &pid
				} else {
					acc.ProxyID = nil
				}
				if err := s.store.UpdateAccount(ctx, acc); err == nil {
					s.accounts.InvalidateAccountClient(id)
					updated++
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": updated})
}

func (s *Server) handlePatchAccount(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_id", "invalid account id")
		return
	}
	acc, err := s.store.GetAccount(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "account not found")
		return
	}
	var req struct {
		CookieString   *string `json:"cookie_string"`
		ProxyID        *int64  `json:"proxy_id"`
		Country        *string `json:"country"`
		AccountAgeDays *int    `json:"account_age_days"`
		Enabled        *bool   `json:"enabled"`
		LocalStatus    *string `json:"local_status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid patch payload")
		return
	}
	if req.CookieString != nil && strings.TrimSpace(*req.CookieString) != "" {
		parsed, err := account.ParseIGCookies(*req.CookieString)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_cookie", err.Error())
			return
		}
		b, _ := json.Marshal(parsed)
		enc, err := s.store.Vault().EncryptBytes(b)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "vault_error", err.Error())
			return
		}
		acc.CookiesEnc = enc
		acc.KeyVersion = s.store.Vault().KeyVersion()
		if parsed.DSUserID != "" {
			acc.PlatformUID = parsed.DSUserID
		}
	}
	if req.ProxyID != nil {
		if *req.ProxyID <= 0 {
			acc.ProxyID = nil
		} else {
			pid := *req.ProxyID
			acc.ProxyID = &pid
		}
	}
	if req.Country != nil {
		acc.Country = strings.ToUpper(strings.TrimSpace(*req.Country))
	}
	if req.AccountAgeDays != nil {
		acc.AccountAgeDays = *req.AccountAgeDays
		acc.IGWarmup = *req.AccountAgeDays < s.store.GetSettings().WarmupDays
	}
	if req.Enabled != nil {
		acc.Enabled = *req.Enabled
	}
	if req.LocalStatus != nil && *req.LocalStatus != "" {
		acc.LocalStatus = *req.LocalStatus
	}
	if err := s.store.UpdateAccount(r.Context(), acc); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	// Invalidate pooled TLS client whenever proxy, cookies, or account status is modified.
	s.accounts.InvalidateAccountClient(id)
	updated, _ := s.store.GetAccount(r.Context(), id)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_id", "invalid account id")
		return
	}
	if err := s.store.DeleteAccount(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.accounts.InvalidateAccountClient(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStartAccount(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.store.SetAccountEnabled(r.Context(), id, true); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStopAccount(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.store.SetAccountEnabled(r.Context(), id, false); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.accounts.InvalidateAccountClient(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleTestAccountSession(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_id", "invalid account id")
		return
	}
	res, err := s.engine.TestAccountSession(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "test_session_error", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleConfirmAccountPost(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_id", "invalid account id")
		return
	}
	acc, err := s.engine.TriggerAccountConfirm(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "confirm_error", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, acc)
}

func (s *Server) handleSyncAccountsPRSocial(w http.ResponseWriter, r *http.Request) {
	res, err := s.engine.SyncAccountsWithPRSocial(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "sync_error", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Proxies ---

func (s *Server) handleListProxies(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListProxies(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proxies": list})
}

func (s *Server) handleCreateProxy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProxyString   string `json:"proxy_string"`
		DefaultScheme string `json:"default_scheme"`
		Country       string `json:"country"`
		Label         string `json:"label"`
		MaxAccounts   int    `json:"max_accounts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid proxy payload")
		return
	}
	scheme := req.DefaultScheme
	if scheme == "" || scheme == "auto" {
		scheme = s.store.GetSettings().DefaultProxyScheme
	}
	p, err := s.accounts.CreateProxyFromStringWithScheme(r.Context(), req.ProxyString, scheme, req.Country, req.Label, req.MaxAccounts)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "proxy_create_error", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) handleBulkImportProxies(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text          string `json:"text"`
		DefaultScheme string `json:"default_scheme"`
		Country       string `json:"country"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid payload")
		return
	}
	scheme := req.DefaultScheme
	if scheme == "" || scheme == "auto" {
		scheme = s.store.GetSettings().DefaultProxyScheme
	}
	added, failed := 0, 0
	for _, line := range strings.Split(req.Text, "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if _, err := s.accounts.CreateProxyFromStringWithScheme(r.Context(), l, scheme, req.Country, "", 1); err != nil {
			failed++
		} else {
			added++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "failed": failed})
}

func (s *Server) handleDeleteProxy(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.store.DeleteProxy(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	// Proxy removed -> invalidate pooled TLS clients so no stale proxy dialer remains active.
	s.accounts.InvalidateAllClients()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleTestSingleProxy(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_id", "invalid proxy id")
		return
	}
	res, err := s.accounts.TestProxyByID(r.Context(), id, account.ProxyTestOptions{})
	if err != nil {
		writeErr(w, http.StatusNotFound, "proxy_test_error", core.Sanitize(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBulkTestProxies(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProxyIDs []int64 `json:"proxy_ids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	results, err := s.engine.BulkTestProxiesParallel(r.Context(), req.ProxyIDs, account.ProxyTestOptions{})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "check_error", core.Sanitize(err.Error()))
		return
	}
	active, dead := 0, 0
	for _, res := range results {
		if res.OK {
			active++
		} else {
			dead++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"checked": len(results),
		"active":  active,
		"dead":    dead,
		"results": results,
	})
}

func (s *Server) handleCheckAllProxies(w http.ResponseWriter, r *http.Request) {
	results, err := s.engine.BulkTestProxiesParallel(r.Context(), nil, account.ProxyTestOptions{})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "check_error", err.Error())
		return
	}
	active, dead := 0, 0
	for _, res := range results {
		if res.OK {
			active++
		} else {
			dead++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"checked": len(results), "active": active, "dead": dead, "results": results})
}

// --- Assignments, Logs & SSE ---

func (s *Server) handleListAssignments(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.store.ListRecentAssignments(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"assignments": list})
}

func (s *Server) handleListLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	var accID *int64
	if raw := q.Get("account_id"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			accID = &n
		}
	}
	list, err := s.store.ListEventLogs(r.Context(), q.Get("level"), q.Get("component"), accID, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": list})
}

func (s *Server) handleSSEStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "no_flusher", "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.bus.Subscribe()
	defer unsub()

	_, _ = fmt.Fprintf(w, "event: connected\ndata: {\"ok\":true}\n\n")
	flusher.Flush()

	hb := time.NewTicker(20 * time.Second)
	defer hb.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-hb.C:
			_, _ = fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, string(b))
			flusher.Flush()
		}
	}
}

// --- Finance, Ledger & Withdrawal Guard ---

func (s *Server) handleLedgerSummary(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	sum, err := s.ledger.GetSummary(r.Context(), days)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "ledger_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleLedgerAccounts(w http.ResponseWriter, r *http.Request) {
	list, err := s.ledger.ListAccountLiabilities(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "ledger_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": list})
}

func (s *Server) handleListPayouts(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListPayoutCycles(r.Context(), 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"payouts": list})
}

func (s *Server) handlePreWithdrawCheck(w http.ResponseWriter, r *http.Request) {
	threads := s.store.GetSettings().HealthcheckThreads
	rep, err := s.ledger.RunPreWithdrawHealthCheckParallel(r.Context(), threads, func(ctx context.Context, accountID int64) executor.AccountHealthResult {
		res, err := s.engine.TestAccountSession(ctx, accountID)
		if err != nil {
			return executor.AccountHealthResult{Alive: false, Status: "error", Error: core.Sanitize(err.Error())}
		}
		return res
	}, func(done, total int, al ledger.AccountLiability) {
		if s.bus != nil {
			s.bus.Publish(core.StreamEvent{
				Type:      "bulk_progress",
				Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"op":            "pre_withdraw",
					"done":          done,
					"total":         total,
					"account_id":    al.AccountID,
					"username":      al.Username,
					"risk_category": al.RiskCategory,
				},
			})
		}
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "precheck_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleReturnAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID int64  `json:"account_id"`
		Note      string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AccountID <= 0 {
		writeErr(w, http.StatusBadRequest, "bad_json", "account_id required")
		return
	}
	pc, err := s.ledger.RecordAccountReturn(r.Context(), req.AccountID, req.Note)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "return_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pc)
}

func (s *Server) handleRecordWithdraw(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AmountUSD float64 `json:"amount_usd"`
		Note      string  `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid payload")
		return
	}
	pc, err := s.ledger.RecordWithdrawCompleted(r.Context(), api.USDToMicro(req.AmountUSD), req.Note)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "withdraw_record_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pc)
}

// --- MOCK Sandbox Controls ---

func (s *Server) handleMockState(w http.ResponseWriter, r *http.Request) {
	if s.prMock == nil {
		writeErr(w, http.StatusNotFound, "mock_unavailable", "mock server disabled")
		return
	}
	writeJSON(w, http.StatusOK, s.prMock.Snapshot())
}

func (s *Server) handleMockScenario(w http.ResponseWriter, r *http.Request) {
	if s.prMock == nil {
		writeErr(w, http.StatusNotFound, "mock_unavailable", "mock server disabled")
		return
	}
	var req struct {
		Scenario      string   `json:"scenario"`
		RetryAfter    int      `json:"retry_after"`
		DeadUsernames []string `json:"dead_usernames"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid scenario payload")
		return
	}
	sc := mock.Scenario(strings.TrimSpace(req.Scenario))
	s.prMock.SetScenario(sc, req.RetryAfter, req.DeadUsernames)
	if s.logger != nil {
		s.logger.Warn(r.Context(), "mock", "scenario_changed", fmt.Sprintf("MOCK scenario switched to %q (retry_after=%ds)", sc, req.RetryAfter), nil)
	}
	writeJSON(w, http.StatusOK, s.prMock.Snapshot())
}

func (s *Server) handleMockSeed(w http.ResponseWriter, r *http.Request) {
	created, err := s.engine.SeedMockFleet(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadRequest, "seed_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "created": created})
}

func (s *Server) handleMockIGFault(w http.ResponseWriter, r *http.Request) {
	if s.igMock == nil {
		writeErr(w, http.StatusNotFound, "mock_unavailable", "ig mock disabled")
		return
	}
	var req struct {
		Username string `json:"username"`
		Fault    string `json:"fault"` // "" | private_account | checkpoint_required | login_wall_html_200 | banned
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "invalid fault payload")
		return
	}
	s.igMock.SetAccountFault(req.Username, mock.IGFault(req.Fault))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": req.Username, "fault": req.Fault})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]any{
		"error":  code,
		"detail": core.Sanitize(detail),
	})
}
