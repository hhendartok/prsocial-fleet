package account

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"prsocial-fleet/internal/api"
	"prsocial-fleet/internal/core"
)

// AddAccountInput represents single account onboarding input (write-only secrets).
type AddAccountInput struct {
	Platform           string `json:"platform"`
	Username           string `json:"username"`
	CookieString       string `json:"cookie_string"`
	ProxyString        string `json:"proxy_string,omitempty"`
	DefaultProxyScheme string `json:"default_proxy_scheme,omitempty"`
	ProxyID            *int64 `json:"proxy_id,omitempty"`
	Country            string `json:"country,omitempty"`
	AccountAgeDays     int    `json:"account_age_days,omitempty"`
}

// BulkImportLineResult reports validation/import result for one bulk line.
type BulkImportLineResult struct {
	Line          int    `json:"line"`
	Username      string `json:"username"`
	PlatformID    string `json:"platform_uid,omitempty"`
	HasCSRF       bool   `json:"has_csrf"`
	HasSession    bool   `json:"has_session"`
	ProxyProtocol string `json:"proxy_protocol,omitempty"`
	ProxyLabel    string `json:"proxy_label,omitempty"`
	OK            bool   `json:"ok"`
	AccountID     int64  `json:"account_id,omitempty"`
	Error         string `json:"error,omitempty"`
}

// EffectiveCaps represents warmup-adjusted hourly & daily action caps for one account.
type EffectiveCaps struct {
	WarmupActive  bool
	LikeHourCap   int
	LikeDayCap    int
	FollowHourCap int
	FollowDayCap  int
}

// Manager owns encrypted account/proxy lifecycle, warmup math, persistent TLS pool, and per-account session/execution locks.
type Manager struct {
	store  *core.Store
	logger *core.Logger
	pool   *ClientPool

	busyMu sync.Mutex
	busy   map[int64]bool

	sessMuMapLock sync.Mutex
	sessMuMap     map[int64]*sync.Mutex
}

func NewManager(store *core.Store, logger *core.Logger) *Manager {
	return &Manager{
		store:     store,
		logger:    logger,
		pool:      NewClientPool(),
		busy:      make(map[int64]bool),
		sessMuMap: make(map[int64]*sync.Mutex),
	}
}

func (m *Manager) TLSPool() *ClientPool {
	return m.pool
}

func (m *Manager) InvalidateAccountClient(accountID int64) {
	if m.pool != nil {
		m.pool.Invalidate(accountID)
	}
}

func (m *Manager) InvalidateAllClients() {
	if m.pool != nil {
		m.pool.InvalidateAll()
	}
}

func (m *Manager) accountSessionMutex(accountID int64) *sync.Mutex {
	m.sessMuMapLock.Lock()
	defer m.sessMuMapLock.Unlock()
	mu, ok := m.sessMuMap[accountID]
	if !ok {
		mu = &sync.Mutex{}
		m.sessMuMap[accountID] = mu
	}
	return mu
}

// PersistSessionUpdate thread-safely encrypts rotated IG cookies & x-ig-www-claim back into SQLite AES-256-GCM vault.
func (m *Manager) PersistSessionUpdate(ctx context.Context, accountID int64, cookies *IGCookies, igWWWClaim string) error {
	if accountID <= 0 || cookies == nil {
		return nil
	}
	mu := m.accountSessionMutex(accountID)
	mu.Lock()
	defer mu.Unlock()

	b, err := json.Marshal(cookies)
	if err != nil {
		return fmt.Errorf("marshal rotated cookies: %w", err)
	}
	enc, err := m.store.Vault().EncryptBytes(b)
	if err != nil {
		return fmt.Errorf("encrypt rotated cookies: %w", err)
	}
	claim := strings.TrimSpace(igWWWClaim)
	if claim == "" {
		claim = "0"
	}
	return m.store.UpdateAccountSession(ctx, accountID, enc, m.store.Vault().KeyVersion(), claim)
}

// TryLockAccount enforces strictly 1 active assignment per account locally.
func (m *Manager) TryLockAccount(accountID int64) bool {
	m.busyMu.Lock()
	defer m.busyMu.Unlock()
	if m.busy[accountID] {
		return false
	}
	m.busy[accountID] = true
	return true
}

func (m *Manager) UnlockAccount(accountID int64) {
	m.busyMu.Lock()
	delete(m.busy, accountID)
	m.busyMu.Unlock()
}

func (m *Manager) IsAccountBusy(accountID int64) bool {
	m.busyMu.Lock()
	defer m.busyMu.Unlock()
	return m.busy[accountID]
}

// ComputeEffectiveCaps enforces PR.SOCIAL week-1 50% warmup curve & local settings caps.
func (m *Manager) ComputeEffectiveCaps(acc core.Account, st core.RuntimeSettings) EffectiveCaps {
	warmup := acc.IGWarmup || (acc.AccountAgeDays > 0 && acc.AccountAgeDays < st.WarmupDays) || acc.AccountAgeDays == 0
	factor := 100
	if warmup {
		factor = st.WarmupFactorPercent
		if factor < 10 || factor > 100 {
			factor = 50
		}
	}
	scale := func(base, serverCap int) int {
		v := (base * factor) / 100
		if v < 1 {
			v = 1
		}
		if serverCap > 0 && serverCap < v {
			v = serverCap
		}
		return v
	}
	return EffectiveCaps{
		WarmupActive:  warmup,
		LikeHourCap:   scale(st.LikeHourCap, acc.LikeHourCap),
		LikeDayCap:    scale(st.LikeDayCap, acc.LikeDayCap),
		FollowHourCap: scale(st.FollowHourCap, acc.FollowHourCap),
		FollowDayCap:  scale(st.FollowDayCap, acc.FollowDayCap),
	}
}

// CreateProxyFromString parses and encrypts proxy auth into SQLite (supports HTTP, HTTPS, SOCKS5).
func (m *Manager) CreateProxyFromString(ctx context.Context, raw, country, label string, maxAccounts int) (*core.Proxy, error) {
	return m.CreateProxyFromStringWithScheme(ctx, raw, m.store.GetSettings().DefaultProxyScheme, country, label, maxAccounts)
}

func (m *Manager) CreateProxyFromStringWithScheme(ctx context.Context, raw, defaultScheme, country, label string, maxAccounts int) (*core.Proxy, error) {
	parsed, err := ParseProxyStringWithDefault(raw, defaultScheme)
	if err != nil {
		return nil, err
	}
	var authEnc []byte
	if parsed.User != "" || parsed.Pass != "" {
		b, err := json.Marshal(core.ProxyAuth{User: parsed.User, Pass: parsed.Pass})
		if err != nil {
			return nil, err
		}
		authEnc, err = m.store.Vault().EncryptBytes(b)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(label) == "" {
		label = parsed.Label
	}
	p := &core.Proxy{
		Label:       label,
		Scheme:      parsed.Scheme,
		Host:        parsed.Host,
		Port:        parsed.Port,
		Country:     strings.ToUpper(strings.TrimSpace(country)),
		AuthEnc:     authEnc,
		HasAuth:     len(authEnc) > 0,
		KeyVersion:  m.store.Vault().KeyVersion(),
		MaxAccounts: maxAccounts,
		Status:      "active",
	}
	if _, err := m.store.CreateProxy(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

// AddAccount validates username, auto-extracts IG cookies (ds_user_id/csrftoken/sessionid), encrypts secrets, and binds sticky proxy & TLS profile.
func (m *Manager) AddAccount(ctx context.Context, in AddAccountInput) (*core.Account, error) {
	platform := strings.ToLower(strings.TrimSpace(in.Platform))
	if platform == "" {
		platform = "instagram"
	}
	normUser, err := api.NormalizeUsername(platform, in.Username)
	if err != nil {
		return nil, err
	}
	parsedCookies, err := ParseIGCookies(in.CookieString)
	if err != nil {
		return nil, err
	}
	cookieJSON, err := json.Marshal(parsedCookies)
	if err != nil {
		return nil, err
	}
	cookiesEnc, err := m.store.Vault().EncryptBytes(cookieJSON)
	if err != nil {
		return nil, err
	}

	proxyID := in.ProxyID
	if proxyID == nil && strings.TrimSpace(in.ProxyString) != "" {
		scheme := in.DefaultProxyScheme
		if scheme == "" {
			scheme = m.store.GetSettings().DefaultProxyScheme
		}
		p, err := m.CreateProxyFromStringWithScheme(ctx, in.ProxyString, scheme, in.Country, "", 1)
		if err != nil {
			return nil, fmt.Errorf("proxy parse/create: %w", err)
		}
		id := p.ID
		proxyID = &id
	}

	spec := PickStickyTLSProfile(normUser)
	st := m.store.GetSettings()
	isWarmup := in.AccountAgeDays < st.WarmupDays

	acc := &core.Account{
		Platform:       platform,
		Username:       normUser,
		PlatformUID:    parsedCookies.DSUserID,
		Country:        strings.ToUpper(strings.TrimSpace(in.Country)),
		ProxyID:        proxyID,
		CookiesEnc:     cookiesEnc,
		HasCookies:     true,
		KeyVersion:     m.store.Vault().KeyVersion(),
		TLSProfile:     spec.Name,
		UserAgent:      spec.UserAgent,
		AccountAgeDays: in.AccountAgeDays,
		IsPrivate:      false,
		Enabled:        true,
		LocalStatus:    "PENDING_CONFIRM",
		PRLinkStatus:   "unlinked",
		PRCheckStatus:  "none",
		IGConfirmState: "none",
		IGWarmup:       isWarmup,
		LikeHourCap:    st.LikeHourCap,
		LikeDayCap:     st.LikeDayCap,
		FollowHourCap:  st.FollowHourCap,
		FollowDayCap:   st.FollowDayCap,
	}
	if _, err := m.store.CreateAccount(ctx, acc); err != nil {
		return nil, err
	}
	if m.logger != nil {
		m.logger.Emit(ctx, "info", "account", "account_added",
			fmt.Sprintf("Added %s account @%s (uid=%s, status=PENDING_CONFIRM)", platform, normUser, acc.PlatformUID),
			&acc.ID, nil, map[string]any{"tls_profile": spec.Name, "has_proxy": proxyID != nil})
	}
	return m.store.GetAccount(ctx, acc.ID)
}

// BulkImport parses lines of `username|cookie_string|proxy_string|country|age_days` (proxy, country, age optional).
func (m *Manager) BulkImport(ctx context.Context, rawText string, dryRun bool) []BulkImportLineResult {
	return m.BulkImportWithScheme(ctx, rawText, m.store.GetSettings().DefaultProxyScheme, dryRun)
}

func (m *Manager) BulkImportWithScheme(ctx context.Context, rawText, defaultScheme string, dryRun bool) []BulkImportLineResult {
	lines := strings.Split(rawText, "\n")
	results := make([]BulkImportLineResult, 0, len(lines))
	for i, rawLine := range lines {
		lineNum := i + 1
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 2 {
			results = append(results, BulkImportLineResult{
				Line:  lineNum,
				OK:    false,
				Error: "expected at least 'username|cookie_string'",
			})
			continue
		}
		usernameRaw := strings.TrimSpace(parts[0])
		cookieRaw := strings.TrimSpace(parts[1])
		proxyRaw := ""
		country := ""
		ageDays := 0
		if len(parts) >= 3 {
			proxyRaw = strings.TrimSpace(parts[2])
			// Handle optional "username|cookie|socks5|host:port:user:pass|US|10" syntax cleanly
			lowP := strings.ToLower(proxyRaw)
			if (lowP == "http" || lowP == "https" || lowP == "socks5" || lowP == "socks5h") && len(parts) >= 4 {
				proxyRaw = lowP + "|" + strings.TrimSpace(parts[3])
				if len(parts) >= 5 {
					country = strings.TrimSpace(parts[4])
				}
				if len(parts) >= 6 {
					_, _ = fmt.Sscanf(strings.TrimSpace(parts[5]), "%d", &ageDays)
				}
			} else {
				if len(parts) >= 4 {
					country = strings.TrimSpace(parts[3])
				}
				if len(parts) >= 5 {
					_, _ = fmt.Sscanf(strings.TrimSpace(parts[4]), "%d", &ageDays)
				}
			}
		}

		normUser, err := api.NormalizeUsername("instagram", usernameRaw)
		if err != nil {
			results = append(results, BulkImportLineResult{Line: lineNum, Username: usernameRaw, OK: false, Error: err.Error()})
			continue
		}
		parsedCookies, err := ParseIGCookies(cookieRaw)
		if err != nil {
			results = append(results, BulkImportLineResult{Line: lineNum, Username: normUser, OK: false, Error: err.Error()})
			continue
		}
		proxyLabel := ""
		proxyProto := ""
		if proxyRaw != "" {
			pp, err := ParseProxyStringWithDefault(proxyRaw, defaultScheme)
			if err != nil {
				results = append(results, BulkImportLineResult{Line: lineNum, Username: normUser, OK: false, Error: "proxy: " + err.Error()})
				continue
			}
			proxyLabel = pp.Label
			proxyProto = pp.Scheme
		}
		if dryRun {
			results = append(results, BulkImportLineResult{
				Line:          lineNum,
				Username:      normUser,
				PlatformID:    parsedCookies.DSUserID,
				HasCSRF:       parsedCookies.CSRFToken != "",
				HasSession:    parsedCookies.SessionID != "",
				ProxyProtocol: proxyProto,
				ProxyLabel:    proxyLabel,
				OK:            true,
			})
			continue
		}
		acc, err := m.AddAccount(ctx, AddAccountInput{
			Platform:           "instagram",
			Username:           normUser,
			CookieString:       cookieRaw,
			ProxyString:        proxyRaw,
			DefaultProxyScheme: defaultScheme,
			Country:            country,
			AccountAgeDays:     ageDays,
		})
		if err != nil {
			results = append(results, BulkImportLineResult{Line: lineNum, Username: normUser, OK: false, Error: core.Sanitize(err.Error())})
			continue
		}
		results = append(results, BulkImportLineResult{
			Line:          lineNum,
			Username:      acc.Username,
			PlatformID:    acc.PlatformUID,
			HasCSRF:       true,
			HasSession:    true,
			ProxyProtocol: acc.ProxyScheme,
			ProxyLabel:    acc.ProxyLabel,
			OK:            true,
			AccountID:     acc.ID,
		})
	}
	return results
}

// DecryptCookies decrypts an account's cookies into memory for a single execution call.
func (m *Manager) DecryptCookies(acc *core.Account) (*IGCookies, error) {
	plain, err := m.store.Vault().DecryptBytes(acc.CookiesEnc)
	if err != nil {
		return nil, err
	}
	var c IGCookies
	if err := json.Unmarshal(plain, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// TestProxyByID tests one stored proxy (HTTP/HTTPS/SOCKS5) and saves exit_ip, latency_ms, and status.
func (m *Manager) TestProxyByID(ctx context.Context, proxyID int64, opts ProxyTestOptions) (ProxyTestResult, error) {
	p, err := m.store.GetProxy(ctx, proxyID)
	if err != nil {
		return ProxyTestResult{}, err
	}
	proxyURL, err := BuildProxyURL(m.store.Vault(), p)
	if err != nil {
		return ProxyTestResult{}, err
	}
	st := m.store.GetSettings()
	if opts.Timeout <= 0 {
		opts.Timeout = time.Duration(st.ProxyTimeoutSec) * time.Second
	}
	res := TestProxy(ctx, proxyURL, opts)
	res.ProxyID = p.ID

	status := "active"
	failStreak := 0
	if !res.OK {
		failStreak = p.FailStreak + 1
		thresh := st.ProxyFailThreshold
		if thresh < 1 {
			thresh = 3
		}
		if failStreak >= thresh {
			status = "dead"
		} else {
			status = "degraded"
		}
	}
	_ = m.store.UpdateProxyHealthFull(ctx, p.ID, status, failStreak, res.LatencyMs, res.ExitIP, res.ErrorCode)
	if !res.OK && status == "dead" && m.logger != nil {
		m.logger.Warn(ctx, "account", "proxy_dead", fmt.Sprintf("Proxy %s://%s:%d marked DEAD (%s)", p.Scheme, p.Host, p.Port, res.ErrorCode), nil)
	}
	return res, nil
}

// CheckAllProxies checks all stored proxies concurrently using healthcheck_threads and persists exit IP & latency.
func (m *Manager) CheckAllProxies(ctx context.Context) (checked, active, dead int, err error) {
	results, err := m.CheckProxiesParallel(ctx, nil, ProxyTestOptions{}, nil)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, r := range results {
		checked++
		if r.OK {
			active++
		} else {
			dead++
		}
	}
	return checked, active, dead, nil
}

// CheckProxiesParallel tests selected (or all if ids empty) proxies concurrently using healthcheck_threads.
func (m *Manager) CheckProxiesParallel(ctx context.Context, ids []int64, opts ProxyTestOptions, onProgress func(done, total int, res ProxyTestResult)) ([]ProxyTestResult, error) {
	all, err := m.store.ListProxies(ctx)
	if err != nil {
		return nil, err
	}
	idSet := make(map[int64]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	targets := make([]core.Proxy, 0, len(all))
	for _, p := range all {
		if len(idSet) == 0 || idSet[p.ID] {
			targets = append(targets, p)
		}
	}
	total := len(targets)
	if total == 0 {
		return nil, nil
	}

	threads := m.store.GetSettings().HealthcheckThreads
	if threads < 1 {
		threads = 15
	}
	sem := make(chan struct{}, threads)
	results := make([]ProxyTestResult, total)
	var wg sync.WaitGroup
	var mu sync.Mutex
	doneCount := 0

	for i, p := range targets {
		i, p := i, p
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			res, err := m.TestProxyByID(ctx, p.ID, opts)
			if err != nil {
				res = ProxyTestResult{ProxyID: p.ID, OK: false, Protocol: p.Scheme, ErrorCode: "proxy_error", Error: core.Sanitize(err.Error())}
			}
			results[i] = res
			mu.Lock()
			doneCount++
			d := doneCount
			mu.Unlock()
			if onProgress != nil {
				onProgress(d, total, res)
			}
		}()
	}
	wg.Wait()
	return results, nil
}
