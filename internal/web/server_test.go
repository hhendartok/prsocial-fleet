package web_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/api"
	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
	"prsocial-fleet/internal/executor/instagram"
	"prsocial-fleet/internal/ledger"
	"prsocial-fleet/internal/mock"
	"prsocial-fleet/internal/web"
	"prsocial-fleet/internal/worker"
)

func TestDashboardSecuritySecretRedactionAndMockFlow(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	vault, _ := core.NewVault(key, 1)

	cfg := &core.BootstrapConfig{
		DBPath:             filepath.Join(t.TempDir(), "web.db"),
		WebListenAddr:      "127.0.0.1:8090",
		DashboardAdminUser: "admin",
		DashboardAdminPass: "SuperSecretAdminPass!99",
		VaultMasterKeyRaw:  hex.EncodeToString(key),
		InitialWorkerMode:  "mock",
	}
	st, err := core.OpenStore(cfg.DBPath, vault, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	bus := core.NewEventBus(64)
	logger := core.NewLogger("info", bus, st)
	igMock := mock.NewIGMockServer()
	defer igMock.Close()
	prMock := mock.NewPRSocialMockServer(igMock)
	defer prMock.Close()

	apiClient := api.NewClient(func() (string, string) {
		return prMock.BaseURL(), prMock.DefaultToken()
	}, api.NewRateGuard(55))

	reg := executor.NewRegistry()
	reg.Register(instagram.NewExecutor(func() (string, bool) {
		return igMock.BaseURL(), true
	}))

	accMgr := account.NewManager(st, logger)
	ledSvc := ledger.NewService(st, logger)
	eng := worker.NewEngine(st, apiClient, accMgr, reg, ledSvc, bus, logger, prMock, igMock)
	srv := web.NewServer(cfg, st, eng, accMgr, apiClient, ledSvc, bus, logger, prMock, igMock)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated call to protected endpoint must return 401
	resp, err := http.Get(ts.URL + "/api/v1/overview")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %v err=%v", resp, err)
	}
	resp.Body.Close()

	// 2. Login -> receive HttpOnly session cookie
	loginBody := bytes.NewBufferString(`{"username":"admin","password":"SuperSecretAdminPass!99"}`)
	lResp, err := http.Post(ts.URL+"/api/v1/auth/login", "application/json", loginBody)
	if err != nil || lResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: status=%d err=%v", lResp.StatusCode, err)
	}
	cookies := lResp.Cookies()
	lResp.Body.Close()
	if len(cookies) == 0 || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}

	doAuthed := func(method, path string, payload any) (int, string) {
		var rdr io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		req.Header.Set("Content-Type", "application/json")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}

	// 3. Hot-reload settings with secret PR.SOCIAL API token -> GET /settings must NEVER return plaintext token!
	secretToken := "prsa_SECRET_LIVE_TOKEN_XYZ9876"
	code, body := doAuthed("PATCH", "/api/v1/settings", map[string]any{
		"api_token":            secretToken,
		"min_action_delay_sec": 0,
		"max_action_delay_sec": 0,
	})
	if code != 200 || strings.Contains(body, secretToken) || !strings.Contains(body, "prsa_****9876") {
		t.Fatalf("settings secret masking failed: code=%d body=%s", code, body)
	}

	// 4. Add account with real-looking cookie & proxy password -> GET /accounts & /proxies must NEVER leak secrets!
	secretSess := "998877%3ASECRET_IG_SESSION%3A1"
	secretProxyPass := "ULTRA_SECRET_PROXY_PASS"
	code, body = doAuthed("POST", "/api/v1/accounts", map[string]any{
		"username":      "audit_ig_01",
		"cookie_string": "sessionid=" + secretSess + "; csrftoken=SECRET_CSRF_TOKEN",
		"proxy_string":  "10.0.0.1:8080:proxyusr:" + secretProxyPass,
	})
	if code != 201 || strings.Contains(body, secretSess) || strings.Contains(body, "SECRET_CSRF_TOKEN") {
		t.Fatalf("account creation leaked secret or failed: code=%d body=%s", code, body)
	}

	_, accListBody := doAuthed("GET", "/api/v1/accounts", nil)
	_, proxyListBody := doAuthed("GET", "/api/v1/proxies", nil)
	_, logsBody := doAuthed("GET", "/api/v1/logs", nil)
	for _, secret := range []string{secretToken, secretSess, "SECRET_CSRF_TOKEN", secretProxyPass} {
		if strings.Contains(accListBody, secret) || strings.Contains(proxyListBody, secret) || strings.Contains(logsBody, secret) {
			t.Fatalf("SECURITY AUDIT FAILURE: secret %q leaked in API response", secret)
		}
	}

	// 5. Mock seed + tick + Pre-Withdraw Health Check via REST API
	code, _ = doAuthed("POST", "/api/v1/mock/seed", nil)
	if code != 200 {
		t.Fatalf("mock seed failed: %d", code)
	}
	code, _ = doAuthed("POST", "/api/v1/worker/tick", nil)
	if code != 200 {
		t.Fatalf("worker tick failed: %d", code)
	}
	code, body = doAuthed("POST", "/api/v1/ledger/pre-withdraw-check", nil)
	if code != 200 || !strings.Contains(body, "recommendation") {
		t.Fatalf("pre-withdraw-check failed: code=%d body=%s", code, body)
	}

	// 6. Phase 3 Telemetry & Parallel Bulk Endpoints
	code, body = doAuthed("GET", "/api/v1/runtime/workers", nil)
	if code != 200 || !strings.Contains(body, "worker_threads") {
		t.Fatalf("runtime/workers failed: code=%d body=%s", code, body)
	}
	code, body = doAuthed("GET", "/api/v1/telemetry/timeseries", nil)
	if code != 200 || !strings.Contains(body, "summary_24h") {
		t.Fatalf("telemetry/timeseries failed: code=%d body=%s", code, body)
	}
	code, body = doAuthed("GET", "/api/v1/telemetry/alerts", nil)
	if code != 200 || !strings.Contains(body, "alerts") {
		t.Fatalf("telemetry/alerts failed: code=%d body=%s", code, body)
	}
	code, body = doAuthed("POST", "/api/v1/accounts/bulk-test", map[string]any{})
	if code != 200 || !strings.Contains(body, "tested") {
		t.Fatalf("accounts/bulk-test failed: code=%d body=%s", code, body)
	}
	code, body = doAuthed("POST", "/api/v1/proxies/bulk-test", map[string]any{})
	if code != 200 || !strings.Contains(body, "checked") {
		t.Fatalf("proxies/bulk-test failed: code=%d body=%s", code, body)
	}
}
