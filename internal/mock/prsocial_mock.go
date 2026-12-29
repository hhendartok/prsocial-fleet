package mock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"prsocial-fleet/internal/api"
)

// Scenario controls chaos/simulation behavior in MOCK mode (usable from both tests & Dashboard UI).
type Scenario string

const (
	ScenarioNormal                Scenario = "normal"
	ScenarioFlood                 Scenario = "flood"
	ScenarioHTTP429               Scenario = "http_429"
	ScenarioEmpty                 Scenario = "empty"
	ScenarioNotConfirmed          Scenario = "not_confirmed"
	ScenarioTTLExpire             Scenario = "ttl_expire"
	ScenarioDeadAccount           Scenario = "dead_account"
	ScenarioServiceNotForSoftware Scenario = "service_not_for_software"
	ScenarioRedisDown             Scenario = "redis_down"
)

type mockAccount struct {
	ID             int64
	Platform       string
	Username       string
	Country        string
	Status         string // active | unlinked | banned
	CheckStatus    string // passed | pending | failed
	ConfirmState   string // none | waiting | checking | confirmed | failed
	ConfirmPostURL string
	ConfirmUntil   time.Time
	ConfirmedAt    time.Time
	Warmup         bool
	LikeHourUsed   int
	LikeDayUsed    int
	FollowHourUsed int
	FollowDayUsed  int
	TasksCompleted int
	EarnedUSD      float64
	Dead           bool
	LinkedAt       time.Time
}

type mockAssignment struct {
	OrderID   int64
	ServiceID int64
	Account   string
	URL       string
	Action    string
	Reward    float64
	IssuedAt  time.Time
	ExpiresAt time.Time
	Settled   bool
	Released  bool
	Canceled  bool
}

type MockStateSnapshot struct {
	Scenario         Scenario `json:"scenario"`
	RedisUp          bool     `json:"redis_up"`
	FloodRetryAfter  int      `json:"flood_retry_after"`
	LinkedAccounts   int      `json:"linked_accounts"`
	ConfirmedCount   int      `json:"confirmed_count"`
	ActiveOrders     int      `json:"active_assignments"`
	SettledTotal     int      `json:"settled_total"`
	CanceledTotal    int      `json:"canceled_total"`
	IgnoredTotal     int      `json:"ignored_total"`
	DeadAccounts     []string `json:"dead_accounts"`
	ValidTokenHint   string   `json:"valid_token_hint"`
}

// PRSocialMockServer faithfully simulates https://api.pr.social/api/v1.
type PRSocialMockServer struct {
	mu               sync.Mutex
	server           *httptest.Server
	validTokens      map[string]bool
	scenario         Scenario
	redisUp          bool
	floodRetryAfter  int
	nextAccountID    int64
	nextOrderID      int64
	accounts         map[string]*mockAccount // key: platform:username
	assignments      map[string]*mockAssignment // key: orderID:username
	activeByAccount  map[string]int64
	settledTotal     int
	canceledTotal    int
	ignoredTotal     int
	services         []api.ServiceItem
	igMock           *IGMockServer
}

func NewPRSocialMockServer(igMock *IGMockServer) *PRSocialMockServer {
	m := &PRSocialMockServer{
		validTokens: map[string]bool{
			"prsa_mock_sandbox_token": true,
		},
		scenario:        ScenarioNormal,
		redisUp:         true,
		floodRetryAfter: 5,
		nextAccountID:   1000,
		nextOrderID:     500000,
		accounts:        make(map[string]*mockAccount),
		assignments:     make(map[string]*mockAssignment),
		activeByAccount: make(map[string]int64),
		igMock:          igMock,
		services: []api.ServiceItem{
			{ServiceID: 101, Name: "Instagram Likes (Real)", Platform: "instagram", Action: "like", Reward: 0.0012, Available: 120, Delay: 15},
			{ServiceID: 102, Name: "Instagram Followers (HQ)", Platform: "instagram", Action: "follow", Reward: 0.0025, Available: 80, Delay: 15},
			{ServiceID: 103, Name: "Instagram Comments (Unsupported Software)", Platform: "instagram", Action: "comment", Reward: 0.0050, Available: 25, Delay: 20},
		},
	}
	m.server = httptest.NewServer(m.Handler())
	return m
}

func (m *PRSocialMockServer) BaseURL() string {
	return m.server.URL + "/api/v1"
}

func (m *PRSocialMockServer) DefaultToken() string {
	return "prsa_mock_sandbox_token"
}

func (m *PRSocialMockServer) Close() {
	if m.server != nil {
		m.server.Close()
	}
}

func (m *PRSocialMockServer) AllowToken(tok string) {
	if strings.TrimSpace(tok) == "" {
		return
	}
	m.mu.Lock()
	m.validTokens[strings.TrimSpace(tok)] = true
	m.mu.Unlock()
}

func (m *PRSocialMockServer) SetScenario(sc Scenario, retryAfter int, deadUsernames []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scenario = sc
	m.redisUp = sc != ScenarioRedisDown
	if retryAfter > 0 {
		m.floodRetryAfter = retryAfter
	}
	if sc == ScenarioNormal {
		for _, acc := range m.accounts {
			acc.Dead = false
			if acc.Status == "banned" {
				acc.Status = "active"
			}
		}
		if m.igMock != nil {
			m.igMock.ClearAccountFaults()
		}
	}
	if sc == ScenarioNotConfirmed {
		for _, acc := range m.accounts {
			acc.ConfirmState = "none"
		}
	}
	if sc == ScenarioDeadAccount {
		targets := deadUsernames
		if len(targets) == 0 {
			for _, acc := range m.accounts {
				targets = append(targets, acc.Username)
				break
			}
		}
		for _, u := range targets {
			norm := strings.ToLower(strings.TrimSpace(u))
			if acc, ok := m.accounts["instagram:"+norm]; ok {
				acc.Dead = true
				acc.Status = "banned"
				if acc.EarnedUSD <= 0 {
					acc.EarnedUSD = 0.035
				}
			}
			if m.igMock != nil {
				m.igMock.SetAccountFault(norm, IGFaultBanned)
			}
		}
	}
}

func (m *PRSocialMockServer) MarkAccountConfirmed(username string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if acc, ok := m.accounts["instagram:"+strings.ToLower(strings.TrimSpace(username))]; ok {
		acc.ConfirmState = "confirmed"
		acc.ConfirmedAt = time.Now().UTC()
	}
}

func (m *PRSocialMockServer) ExpireAllAssignments() {
	m.mu.Lock()
	defer m.mu.Unlock()
	past := time.Now().UTC().Add(-15 * time.Minute)
	for _, asgn := range m.assignments {
		if !asgn.Settled && !asgn.Released {
			asgn.ExpiresAt = past
		}
	}
	m.activeByAccount = make(map[string]int64)
}

func (m *PRSocialMockServer) Snapshot() MockStateSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	confirmed := 0
	dead := make([]string, 0)
	for _, acc := range m.accounts {
		if acc.ConfirmState == "confirmed" {
			confirmed++
		}
		if acc.Dead || acc.Status == "banned" {
			dead = append(dead, acc.Username)
		}
	}
	return MockStateSnapshot{
		Scenario:        m.scenario,
		RedisUp:         m.redisUp,
		FloodRetryAfter: m.floodRetryAfter,
		LinkedAccounts:  len(m.accounts),
		ConfirmedCount:  confirmed,
		ActiveOrders:    len(m.activeByAccount),
		SettledTotal:    m.settledTotal,
		CanceledTotal:   m.canceledTotal,
		IgnoredTotal:    m.ignoredTotal,
		DeadAccounts:    dead,
		ValidTokenHint:  "prsa_mock_sandbox_token",
	}
}

func (m *PRSocialMockServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", m.handleHealth)
	mux.HandleFunc("/api/v1/services", m.withAuth(m.handleServices))
	mux.HandleFunc("/api/v1/accounts/add", m.withAuth(m.handleAccountsAdd))
	mux.HandleFunc("/api/v1/accounts/confirm", m.withAuth(m.handleAccountsConfirm))
	mux.HandleFunc("/api/v1/accounts/limits", m.withAuth(m.handleAccountsLimits))
	mux.HandleFunc("/api/v1/accounts/unlink", m.withAuth(m.handleAccountsUnlink))
	mux.HandleFunc("/api/v1/accounts", m.withAuth(m.handleAccountsList))
	mux.HandleFunc("/api/v1/getOrders", m.withAuth(m.handleGetOrders))
	mux.HandleFunc("/api/v1/report", m.withAuth(m.handleReport))
	mux.HandleFunc("/api/v1/getOrder", m.withAuth(m.handleGetOrder))
	mux.HandleFunc("/api/v1/check", m.withAuth(m.handleCheck))
	mux.HandleFunc("/api/v1/ignore", m.withAuth(m.handleIgnore))
	mux.HandleFunc("/api/v1/cancel", m.withAuth(m.handleCancel))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
	})
	return mux
}

func (m *PRSocialMockServer) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(r.URL.Query().Get("api_token"))
		m.mu.Lock()
		// Accept any prsa_* token in sandbox mode so user tests work effortlessly, reject empty/malformed.
		ok := strings.HasPrefix(tok, "prsa_") && len(tok) >= 8
		sc := m.scenario
		ra := m.floodRetryAfter
		redisUp := m.redisUp
		m.mu.Unlock()

		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"error": "api_token_invalid"})
			return
		}
		if sc == ScenarioHTTP429 {
			w.Header().Set("Retry-After", strconv.Itoa(ra))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "ip_flood", "retry_after": ra})
			return
		}
		if !redisUp && (r.URL.Path == "/api/v1/getOrders" || r.URL.Path == "/api/v1/getOrder" || r.URL.Path == "/api/v1/report" || r.URL.Path == "/api/v1/check") {
			writeJSON(w, http.StatusOK, map[string]any{"error": "service_unavailable"})
			return
		}
		if sc == ScenarioFlood && (r.URL.Path == "/api/v1/getOrders" || r.URL.Path == "/api/v1/getOrder") {
			writeJSON(w, http.StatusOK, map[string]any{"error": "flood", "retry_after": ra})
			return
		}
		next(w, r)
	}
}

func (m *PRSocialMockServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	redisUp := m.redisUp
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, api.HealthResponse{
		OK:      true,
		Service: "PR.SOCIAL Worker API (Mock Sandbox)",
		Version: "2.1.0-mock",
		Redis:   redisUp,
	})
}

func (m *PRSocialMockServer) handleServices(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	svcs := append([]api.ServiceItem(nil), m.services...)
	m.mu.Unlock()
	// Strictly omit "ok" field matching real PR.SOCIAL spec!
	writeJSON(w, http.StatusOK, map[string]any{"services": svcs})
}

func (m *PRSocialMockServer) handleAccountsAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Platform  string `json:"platform"`
		Usernames []any  `json:"usernames"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
		return
	}
	if len(req.Usernames) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"error": "usernames_required"})
		return
	}
	if len(req.Usernames) > 1000 {
		writeJSON(w, http.StatusOK, map[string]any{"error": "too_many_accounts", "max": 1000})
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	res := api.AddAccountsResponse{
		OK:          true,
		Platform:    req.Platform,
		MaxAccounts: 500,
		CheckMode:   1,
	}
	for _, raw := range req.Usernames {
		var uStr, country string
		switch v := raw.(type) {
		case string:
			uStr = v
		case map[string]any:
			if s, ok := v["username"].(string); ok {
				uStr = s
			}
			if c, ok := v["country"].(string); ok {
				country = c
			}
		}
		norm, err := api.NormalizeUsername(req.Platform, uStr)
		if err != nil {
			res.Invalid = append(res.Invalid, uStr)
			continue
		}
		key := req.Platform + ":" + norm
		acc, exists := m.accounts[key]
		if !exists {
			m.nextAccountID++
			acc = &mockAccount{
				ID:           m.nextAccountID,
				Platform:     req.Platform,
				Username:     norm,
				Country:      country,
				Status:       "active",
				CheckStatus:  "passed",
				ConfirmState: "none",
				Warmup:       true,
				LinkedAt:     time.Now().UTC(),
			}
			m.accounts[key] = acc
			res.Added++
			res.CheckQueued++
		} else if acc.Status == "unlinked" {
			acc.Status = "active"
			res.Reactivated++
		} else {
			res.AlreadyYours++
		}
		if req.Platform == "instagram" {
			res.Confirm = append(res.Confirm, api.ConfirmInfo{
				Username: norm,
				State:    acc.ConfirmState,
				How:      "like_task",
			})
		}
	}
	res.TotalActive = len(m.accounts)
	writeJSON(w, http.StatusOK, res)
}

func (m *PRSocialMockServer) handleAccountsConfirm(w http.ResponseWriter, r *http.Request) {
	postFlag := r.URL.Query().Get("post") == "1"
	freshFlag := r.URL.Query().Get("fresh") == "1"
	rawUsers := strings.TrimSpace(r.URL.Query().Get("usernames"))

	m.mu.Lock()
	defer m.mu.Unlock()

	var targetUsers []string
	if rawUsers != "" {
		for _, u := range strings.Split(rawUsers, ",") {
			if s := strings.ToLower(strings.TrimSpace(u)); s != "" {
				targetUsers = append(targetUsers, s)
			}
		}
	} else {
		for _, acc := range m.accounts {
			if acc.Platform == "instagram" && acc.Status == "active" && acc.ConfirmState != "confirmed" {
				targetUsers = append(targetUsers, acc.Username)
			}
		}
	}

	out := api.ConfirmAccountsResponse{Required: true}
	now := time.Now().UTC()

	for _, u := range targetUsers {
		acc, ok := m.accounts["instagram:"+u]
		if !ok || acc.Status != "active" {
			out.NotLinked = append(out.NotLinked, u)
			continue
		}
		// Check if IG mock already saw the confirmation like on the assigned post!
		if acc.ConfirmState == "waiting" && m.igMock != nil && acc.ConfirmPostURL != "" {
			if m.igMock.HasLikedURL(u, acc.ConfirmPostURL) {
				acc.ConfirmState = "confirmed"
				acc.ConfirmedAt = now
			}
		}
		if postFlag && (acc.ConfirmState == "none" || acc.ConfirmState == "failed" || (freshFlag && acc.ConfirmState == "waiting")) {
			acc.ConfirmState = "waiting"
			acc.ConfirmPostURL = "https://www.instagram.com/p/CONFIRMEXAM1/"
			acc.ConfirmUntil = now.Add(15 * time.Minute)
		}
		info := api.ConfirmInfo{
			Username: u,
			State:    acc.ConfirmState,
			How:      "like_task",
		}
		if acc.ConfirmState == "waiting" {
			info.How = "post"
			info.PostURL = acc.ConfirmPostURL
			info.Until = acc.ConfirmUntil.Format("2006-01-02 15:04:05")
			info.RetryAfter = 5
		} else if acc.ConfirmState == "confirmed" {
			info.ConfirmedAt = acc.ConfirmedAt.Format("2006-01-02 15:04:05")
		}
		out.Accounts = append(out.Accounts, info)
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *PRSocialMockServer) handleAccountsLimits(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := api.AccountLimitsResponse{Limited: true, More: false}
	for _, acc := range m.accounts {
		if acc.Platform != "instagram" || acc.Status != "active" {
			continue
		}
		lCapH, lCapD := 20, 100
		fCapH, fCapD := 10, 50
		if acc.Warmup {
			lCapH, lCapD = 10, 50
			fCapH, fCapD = 5, 25
		}
		out.Accounts = append(out.Accounts, api.AccountLimitInfo{
			Username: acc.Username,
			Warmup:   acc.Warmup,
			Like: api.ActionLimit{
				Hour: api.LimitCounter{Used: acc.LikeHourUsed, Cap: lCapH},
				Day:  api.LimitCounter{Used: acc.LikeDayUsed, Cap: lCapD},
			},
			Follow: api.ActionLimit{
				Hour: api.LimitCounter{Used: acc.FollowHourUsed, Cap: fCapH},
				Day:  api.LimitCounter{Used: acc.FollowDayUsed, Cap: fCapD},
			},
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *PRSocialMockServer) handleAccountsList(w http.ResponseWriter, r *http.Request) {
	platform := r.URL.Query().Get("platform")
	status := r.URL.Query().Get("status")
	m.mu.Lock()
	defer m.mu.Unlock()
	out := api.ListAccountsResponse{OK: true, Page: 1, Limit: 100}
	for _, acc := range m.accounts {
		if platform != "" && acc.Platform != platform {
			continue
		}
		if status != "" && acc.Status != status {
			continue
		}
		followers, posts := 145, 18
		out.Accounts = append(out.Accounts, api.RemoteAccount{
			ID:             acc.ID,
			Platform:       acc.Platform,
			Username:       acc.Username,
			Status:         acc.Status,
			CheckStatus:    acc.CheckStatus,
			Followers:      &followers,
			Posts:          &posts,
			TasksCompleted: acc.TasksCompleted,
			LinkedAt:       acc.LinkedAt.Format("2006-01-02 15:04:05"),
		})
	}
	out.Total = len(out.Accounts)
	writeJSON(w, http.StatusOK, out)
}

func (m *PRSocialMockServer) handleAccountsUnlink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Platform  string   `json:"platform"`
		Usernames []string `json:"usernames"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	res := api.UnlinkAccountsResponse{OK: true, Platform: req.Platform}
	for _, u := range req.Usernames {
		norm := strings.ToLower(strings.TrimSpace(u))
		key := req.Platform + ":" + norm
		acc, ok := m.accounts[key]
		if !ok || acc.Status == "unlinked" {
			res.NotFound = append(res.NotFound, u)
			continue
		}
		if acc.Dead && acc.EarnedUSD > 0 {
			res.ReturnNeeded = append(res.ReturnNeeded, api.ReturnNeededItem{Username: norm, Sum: acc.EarnedUSD})
			continue
		}
		acc.Status = "unlinked"
		res.Unlinked++
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *PRSocialMockServer) findServiceLocked(serviceID int64) *api.ServiceItem {
	for i := range m.services {
		if m.services[i].ServiceID == serviceID {
			return &m.services[i]
		}
	}
	return nil
}

func (m *PRSocialMockServer) handleGetOrders(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServiceID int64 `json:"service_id"`
		Count     int   `json:"count"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
		return
	}
	if req.Count <= 0 {
		req.Count = 1
	}
	if req.Count > 200 {
		req.Count = 200
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	svc := m.findServiceLocked(req.ServiceID)
	if svc == nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": "service_id_invalid"})
		return
	}
	if svc.Action == "comment" || m.scenario == ScenarioServiceNotForSoftware {
		writeJSON(w, http.StatusOK, map[string]any{"error": "service_not_for_software"})
		return
	}
	if m.scenario == ScenarioEmpty {
		writeJSON(w, http.StatusOK, map[string]any{"error": "empty", "retry_after": 60})
		return
	}

	eligible := make([]*mockAccount, 0)
	notConfirmed := 0
	for _, acc := range m.accounts {
		if acc.Platform != svc.Platform || acc.Status != "active" || acc.Dead {
			continue
		}
		if _, busy := m.activeByAccount[acc.Username]; busy {
			continue
		}
		if svc.Platform == "instagram" && acc.ConfirmState != "confirmed" {
			// New IG account cannot get follows; can take 1 like exam only in normal mode
			if svc.Action == "follow" || m.scenario == ScenarioNotConfirmed {
				notConfirmed++
				continue
			}
		}
		eligible = append(eligible, acc)
	}

	if len(eligible) == 0 {
		if notConfirmed > 0 {
			writeJSON(w, http.StatusOK, map[string]any{
				"error":         "account_not_confirmed",
				"not_confirmed": notConfirmed,
				"checking":      0,
			})
			return
		}
		if len(m.accounts) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"error": "account_not_linked"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"error": "empty", "retry_after": 60})
		return
	}

	ttlSec := 600
	now := time.Now().UTC()
	orders := make([]api.BatchOrderItem, 0, req.Count)
	for i := 0; i < len(eligible) && len(orders) < req.Count; i++ {
		acc := eligible[i]
		m.nextOrderID++
		oid := m.nextOrderID
		targetURL := fmt.Sprintf("https://www.instagram.com/p/MOCKPOST%d/", oid)
		if svc.Action == "follow" {
			targetURL = fmt.Sprintf("https://www.instagram.com/target_creator_%d/", oid)
		}
		exp := now.Add(time.Duration(ttlSec) * time.Second)
		if m.scenario == ScenarioTTLExpire {
			exp = now.Add(-1 * time.Second)
		}
		m.assignments[fmt.Sprintf("%d:%s", oid, acc.Username)] = &mockAssignment{
			OrderID:   oid,
			ServiceID: svc.ServiceID,
			Account:   acc.Username,
			URL:       targetURL,
			Action:    svc.Action,
			Reward:    svc.Reward,
			IssuedAt:  now,
			ExpiresAt: exp,
		}
		m.activeByAccount[acc.Username] = oid
		orders = append(orders, api.BatchOrderItem{
			OrderID: oid,
			URL:     targetURL,
			Account: acc.Username,
			Reward:  svc.Reward,
		})
	}

	writeJSON(w, http.StatusOK, api.GetOrdersResponse{
		OK:        true,
		Issued:    len(orders),
		TTL:       ttlSec,
		ServiceID: svc.ServiceID,
		Platform:  svc.Platform,
		Action:    svc.Action,
		Orders:    orders,
	})
}

func (m *PRSocialMockServer) handleReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reports []api.ReportItem `json:"reports"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_json"})
		return
	}
	if len(req.Reports) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"error": "reports_required"})
		return
	}
	if len(req.Reports) > 500 {
		writeJSON(w, http.StatusOK, map[string]any{"error": "too_many_reports", "max": 500})
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	res := api.ReportResponse{OK: true, Results: make([]api.ReportResultItem, 0, len(req.Reports))}
	for _, it := range req.Reports {
		norm := strings.ToLower(strings.TrimSpace(it.Account))
		if it.OrderID <= 0 || norm == "" {
			res.Results = append(res.Results, api.ReportResultItem{OrderID: it.OrderID, Account: it.Account, Error: "invalid_item"})
			continue
		}
		key := fmt.Sprintf("%d:%s", it.OrderID, norm)
		asgn, ok := m.assignments[key]
		if !ok || asgn.Released {
			res.Results = append(res.Results, api.ReportResultItem{OrderID: it.OrderID, Account: norm, Error: "order_not_taken"})
			continue
		}
		if asgn.Settled {
			// Idempotent re-report returns ok without double pay
			res.Results = append(res.Results, api.ReportResultItem{OrderID: it.OrderID, Account: norm, OK: true, Reward: asgn.Reward, Status: "on_check"})
			continue
		}
		if now.After(asgn.ExpiresAt) {
			delete(m.activeByAccount, norm)
			res.Results = append(res.Results, api.ReportResultItem{OrderID: it.OrderID, Account: norm, Error: "order_not_taken"})
			continue
		}
		acc := m.accounts["instagram:"+norm]
		if acc == nil || acc.Status != "active" {
			delete(m.activeByAccount, norm)
			res.Results = append(res.Results, api.ReportResultItem{OrderID: it.OrderID, Account: norm, Error: "account_not_linked"})
			continue
		}
		asgn.Settled = true
		delete(m.activeByAccount, norm)
		m.settledTotal++
		res.Settled++
		acc.TasksCompleted++
		acc.EarnedUSD += asgn.Reward
		if asgn.Action == "like" {
			acc.LikeHourUsed++
			acc.LikeDayUsed++
			if acc.ConfirmState != "confirmed" {
				acc.ConfirmState = "confirmed"
				acc.ConfirmedAt = now
			}
		} else {
			acc.FollowHourUsed++
			acc.FollowDayUsed++
		}
		res.Results = append(res.Results, api.ReportResultItem{
			OrderID: it.OrderID,
			Account: norm,
			OK:      true,
			Reward:  asgn.Reward,
			Status:  "on_check",
		})
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *PRSocialMockServer) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	sid, _ := strconv.ParseInt(r.URL.Query().Get("service_id"), 10, 64)
	accNorm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("account_identity")), "@"))

	m.mu.Lock()
	defer m.mu.Unlock()
	svc := m.findServiceLocked(sid)
	if svc == nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": "service_id_invalid"})
		return
	}
	if svc.Action == "comment" || m.scenario == ScenarioServiceNotForSoftware {
		writeJSON(w, http.StatusOK, map[string]any{"error": "service_not_for_software"})
		return
	}
	if m.scenario == ScenarioEmpty {
		writeJSON(w, http.StatusOK, map[string]any{"error": "empty", "retry_after": 60})
		return
	}
	acc, ok := m.accounts[svc.Platform+":"+accNorm]
	if !ok || acc.Status != "active" {
		writeJSON(w, http.StatusOK, map[string]any{"error": "account_not_linked"})
		return
	}
	if _, busy := m.activeByAccount[accNorm]; busy {
		writeJSON(w, http.StatusOK, map[string]any{"error": "flood", "retry_after": 300})
		return
	}
	if svc.Platform == "instagram" && acc.ConfirmState != "confirmed" && (svc.Action == "follow" || m.scenario == ScenarioNotConfirmed) {
		writeJSON(w, http.StatusOK, map[string]any{
			"error":   "account_not_confirmed",
			"confirm": api.ConfirmInfo{State: acc.ConfirmState, How: "like_task", RetryAfter: 5},
		})
		return
	}
	m.nextOrderID++
	oid := m.nextOrderID
	targetURL := fmt.Sprintf("https://www.instagram.com/p/SINGLE%d/", oid)
	if svc.Action == "follow" {
		targetURL = fmt.Sprintf("https://www.instagram.com/single_target_%d/", oid)
	}
	now := time.Now().UTC()
	exp := now.Add(600 * time.Second)
	if m.scenario == ScenarioTTLExpire {
		exp = now.Add(-1 * time.Second)
	}
	m.assignments[fmt.Sprintf("%d:%s", oid, accNorm)] = &mockAssignment{
		OrderID: oid, ServiceID: svc.ServiceID, Account: accNorm, URL: targetURL, Action: svc.Action, Reward: svc.Reward, IssuedAt: now, ExpiresAt: exp,
	}
	m.activeByAccount[accNorm] = oid
	writeJSON(w, http.StatusOK, api.GetOrderResponse{
		Response: &api.SingleOrderPayload{
			ID: oid, URL: targetURL, ServiceID: svc.ServiceID, Platform: svc.Platform, Action: svc.Action, Reward: svc.Reward, RetryAfter: svc.Delay,
		},
	})
}

func (m *PRSocialMockServer) handleCheck(w http.ResponseWriter, r *http.Request) {
	oid, _ := strconv.ParseInt(r.URL.Query().Get("order_id"), 10, 64)
	accNorm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("account_identity")), "@"))
	m.mu.Lock()
	defer m.mu.Unlock()
	asgn, ok := m.assignments[fmt.Sprintf("%d:%s", oid, accNorm)]
	if !ok || asgn.Released {
		writeJSON(w, http.StatusOK, map[string]any{"error": "order_not_taken"})
		return
	}
	if !asgn.Settled {
		if time.Now().UTC().After(asgn.ExpiresAt) {
			delete(m.activeByAccount, accNorm)
			writeJSON(w, http.StatusOK, map[string]any{"error": "order_not_taken"})
			return
		}
		asgn.Settled = true
		delete(m.activeByAccount, accNorm)
		m.settledTotal++
		if acc := m.accounts["instagram:"+accNorm]; acc != nil {
			acc.TasksCompleted++
			acc.EarnedUSD += asgn.Reward
		}
	}
	writeJSON(w, http.StatusOK, api.CheckResponse{OK: true, Reward: asgn.Reward, Status: "on_check"})
}

func (m *PRSocialMockServer) handleIgnore(w http.ResponseWriter, r *http.Request) {
	m.releaseAssignment(w, r, false)
}

func (m *PRSocialMockServer) handleCancel(w http.ResponseWriter, r *http.Request) {
	m.releaseAssignment(w, r, true)
}

func (m *PRSocialMockServer) releaseAssignment(w http.ResponseWriter, r *http.Request, isCancel bool) {
	oid, _ := strconv.ParseInt(r.URL.Query().Get("order_id"), 10, 64)
	accNorm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("account_identity")), "@"))
	m.mu.Lock()
	defer m.mu.Unlock()
	asgn, ok := m.assignments[fmt.Sprintf("%d:%s", oid, accNorm)]
	if !ok || asgn.Released || asgn.Settled {
		writeJSON(w, http.StatusOK, map[string]any{"error": "order_not_taken"})
		return
	}
	asgn.Released = true
	asgn.Canceled = isCancel
	delete(m.activeByAccount, accNorm)
	if isCancel {
		m.canceledTotal++
	} else {
		m.ignoredTotal++
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
