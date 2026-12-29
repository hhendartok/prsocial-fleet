package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS app_settings (
    key            TEXT PRIMARY KEY,
    value          TEXT NOT NULL,
    is_secret      INTEGER NOT NULL DEFAULT 0,
    key_version    INTEGER NOT NULL DEFAULT 1,
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS proxies (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    label           TEXT NOT NULL DEFAULT '',
    scheme          TEXT NOT NULL DEFAULT 'http',
    host            TEXT NOT NULL,
    port            INTEGER NOT NULL,
    country         TEXT NOT NULL DEFAULT '',
    auth_enc        BLOB,
    key_version     INTEGER NOT NULL DEFAULT 1,
    max_accounts    INTEGER NOT NULL DEFAULT 1,
    status          TEXT NOT NULL DEFAULT 'active',
    fail_streak     INTEGER NOT NULL DEFAULT 0,
    last_check_at   DATETIME,
    last_latency_ms INTEGER NOT NULL DEFAULT 0,
    last_exit_ip    TEXT NOT NULL DEFAULT '',
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_proxies_endpoint ON proxies(scheme, host, port, label);

CREATE TABLE IF NOT EXISTS accounts (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    platform              TEXT NOT NULL DEFAULT 'instagram',
    username              TEXT NOT NULL,
    platform_uid          TEXT NOT NULL DEFAULT '',
    country               TEXT NOT NULL DEFAULT '',
    proxy_id              INTEGER REFERENCES proxies(id) ON DELETE SET NULL,
    cookies_enc           BLOB NOT NULL,
    key_version           INTEGER NOT NULL DEFAULT 1,
    tls_profile           TEXT NOT NULL DEFAULT 'chrome_131',
    user_agent            TEXT NOT NULL DEFAULT '',
    ig_www_claim          TEXT NOT NULL DEFAULT '0',
    account_age_days      INTEGER NOT NULL DEFAULT 0,
    is_private            INTEGER NOT NULL DEFAULT 0,
    enabled               INTEGER NOT NULL DEFAULT 1,
    local_status          TEXT NOT NULL DEFAULT 'PENDING_CONFIRM',
    pr_account_id         INTEGER NOT NULL DEFAULT 0,
    pr_link_status        TEXT NOT NULL DEFAULT 'unlinked',
    pr_check_status       TEXT NOT NULL DEFAULT 'none',
    pr_check_reason       TEXT NOT NULL DEFAULT '',
    ig_confirm_state      TEXT NOT NULL DEFAULT 'none',
    ig_confirm_how        TEXT NOT NULL DEFAULT '',
    ig_confirm_post_url   TEXT NOT NULL DEFAULT '',
    ig_confirm_until      DATETIME,
    ig_warmup             INTEGER NOT NULL DEFAULT 1,
    like_hour_used        INTEGER NOT NULL DEFAULT 0,
    like_hour_cap         INTEGER NOT NULL DEFAULT 10,
    like_day_used         INTEGER NOT NULL DEFAULT 0,
    like_day_cap          INTEGER NOT NULL DEFAULT 40,
    follow_hour_used      INTEGER NOT NULL DEFAULT 0,
    follow_hour_cap       INTEGER NOT NULL DEFAULT 5,
    follow_day_used       INTEGER NOT NULL DEFAULT 0,
    follow_day_cap        INTEGER NOT NULL DEFAULT 20,
    like_cooldown_until   DATETIME,
    follow_cooldown_until DATETIME,
    rest_until            DATETIME,
    last_action_at        DATETIME,
    last_health_check_at  DATETIME,
    last_seen_alive_at    DATETIME,
    unseen_streak         INTEGER NOT NULL DEFAULT 0,
    last_error            TEXT NOT NULL DEFAULT '',
    created_at            DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at            DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(platform, username)
);
CREATE INDEX IF NOT EXISTS idx_accounts_dispatch ON accounts(platform, enabled, local_status, pr_link_status, ig_confirm_state);
CREATE INDEX IF NOT EXISTS idx_accounts_proxy ON accounts(proxy_id);

CREATE TABLE IF NOT EXISTS services (
    service_id           INTEGER PRIMARY KEY,
    platform             TEXT NOT NULL,
    action               TEXT NOT NULL,
    name                 TEXT NOT NULL,
    reward_micro_usd     INTEGER NOT NULL DEFAULT 0,
    available            INTEGER NOT NULL DEFAULT 0,
    recommended_delay    INTEGER NOT NULL DEFAULT 15,
    enabled              INTEGER NOT NULL DEFAULT 0,
    software_allowed     INTEGER NOT NULL DEFAULT 1,
    empty_cooldown_until DATETIME,
    updated_at           DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS assignments (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    order_id            INTEGER NOT NULL,
    service_id          INTEGER NOT NULL,
    account_id          INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    platform            TEXT NOT NULL,
    action              TEXT NOT NULL,
    target_url          TEXT NOT NULL,
    target_resolved_id  TEXT NOT NULL DEFAULT '',
    reward_micro_usd    INTEGER NOT NULL DEFAULT 0,
    mode                TEXT NOT NULL DEFAULT 'batch',
    state               TEXT NOT NULL DEFAULT 'assigned',
    issued_at           DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at          DATETIME NOT NULL,
    executed_at         DATETIME,
    reported_at         DATETIME,
    report_attempts     INTEGER NOT NULL DEFAULT 0,
    last_error          TEXT NOT NULL DEFAULT '',
    UNIQUE(order_id, account_id)
);
CREATE INDEX IF NOT EXISTS idx_assignments_state_exp ON assignments(state, expires_at);
CREATE INDEX IF NOT EXISTS idx_assignments_account ON assignments(account_id, state);

CREATE TABLE IF NOT EXISTS payout_cycles (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    kind                TEXT NOT NULL,
    requested_micro_usd INTEGER NOT NULL DEFAULT 0,
    settled_micro_usd   INTEGER NOT NULL DEFAULT 0,
    status              TEXT NOT NULL DEFAULT 'recorded',
    risk_accounts_json  TEXT NOT NULL DEFAULT '[]',
    note                TEXT NOT NULL DEFAULT '',
    created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at        DATETIME
);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    assignment_id    INTEGER UNIQUE REFERENCES assignments(id) ON DELETE SET NULL,
    account_id       INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    utc_date         TEXT NOT NULL,
    platform         TEXT NOT NULL,
    action           TEXT NOT NULL,
    amount_micro_usd INTEGER NOT NULL,
    status           TEXT NOT NULL DEFAULT 'on_check',
    payout_cycle_id  INTEGER REFERENCES payout_cycles(id) ON DELETE SET NULL,
    created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_ledger_utc_status ON ledger_entries(utc_date, status);
CREATE INDEX IF NOT EXISTS idx_ledger_account_cycle ON ledger_entries(account_id, payout_cycle_id, status);

CREATE TABLE IF NOT EXISTS event_logs (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    ts         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    level      TEXT NOT NULL,
    component  TEXT NOT NULL,
    account_id INTEGER,
    order_id   INTEGER,
    event_code TEXT NOT NULL,
    message    TEXT NOT NULL,
    meta_json  TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_event_logs_ts ON event_logs(ts DESC);
`

// Store wraps SQLite WAL database operations with concurrency safety and hot-reload settings cache.
type Store struct {
	db            *sql.DB
	vault         *Vault
	settingsMu    sync.RWMutex
	settings      RuntimeSettings
	apiToken      string // decrypted in-memory cache; never serialized to JSON
	telegramToken string // decrypted optional Telegram alert bot token
}

// OpenStore opens/creates a SQLite WAL database, runs migrations, and initializes hot-reload settings.
func OpenStore(dbPath string, vault *Vault, bootstrap *BootstrapConfig) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	dsn := dbPath
	if dsn != ":memory:" && !strings.Contains(dsn, "?") {
		dsn += "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)"
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single-connection writer pool eliminates SQLITE_BUSY races under heavy worker + SSE concurrency.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA synchronous=NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pragma %s: %w", p, err)
		}
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	// Idempotent column migrations for existing SQLite databases.
	_, _ = db.Exec(`ALTER TABLE accounts ADD COLUMN ig_www_claim TEXT NOT NULL DEFAULT '0'`)
	_, _ = db.Exec(`ALTER TABLE proxies ADD COLUMN last_exit_ip TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE proxies ADD COLUMN last_error TEXT NOT NULL DEFAULT ''`)

	s := &Store{
		db:       db,
		vault:    vault,
		settings: DefaultRuntimeSettings(bootstrap),
	}

	if err := s.initSettings(context.Background(), bootstrap); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init settings: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) Vault() *Vault {
	return s.vault
}

// --- Hot-Reload Runtime Settings ---

const (
	settingKeyRuntime       = "runtime_settings"
	settingKeyAPIToken      = "prsocial_api_token"
	settingKeyTelegramToken = "telegram_bot_token"
)

func (s *Store) initSettings(ctx context.Context, cfg *BootstrapConfig) error {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, settingKeyRuntime).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		def := DefaultRuntimeSettings(cfg)
		if err := s.saveRuntimeSettingsLocked(ctx, def); err != nil {
			return err
		}
		s.settings = def
	} else if err != nil {
		return err
	} else {
		loaded := DefaultRuntimeSettings(cfg)
		if err := json.Unmarshal([]byte(raw), &loaded); err != nil {
			return fmt.Errorf("unmarshal runtime_settings: %w", err)
		}
		if loaded.WorkerThreads <= 0 {
			loaded.WorkerThreads = maxInt(loaded.MaxConcurrency, 10)
		}
		loaded.MaxConcurrency = loaded.WorkerThreads
		if loaded.HealthcheckThreads <= 0 {
			loaded.HealthcheckThreads = 15
		}
		if loaded.ReportFlushSize <= 0 {
			loaded.ReportFlushSize = 25
		}
		if loaded.ReportFlushSec <= 0 {
			loaded.ReportFlushSec = 4
		}
		if loaded.CooldownMinutes <= 0 {
			loaded.CooldownMinutes = 15
		}
		if loaded.ProxyTimeoutSec <= 0 {
			loaded.ProxyTimeoutSec = 10
		}
		if loaded.DefaultProxyScheme == "" {
			loaded.DefaultProxyScheme = "http"
		}
		if loaded.ProxyFailThreshold <= 0 {
			loaded.ProxyFailThreshold = 3
		}
		s.settings = loaded
	}

	var encToken string
	err = s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, settingKeyAPIToken).Scan(&encToken)
	if errors.Is(err, sql.ErrNoRows) {
		if cfg != nil && cfg.InitialPRSocialToken != "" && !strings.Contains(cfg.InitialPRSocialToken, "REPLACE_WITH") {
			if err := s.SetAPIToken(ctx, cfg.InitialPRSocialToken); err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	} else if encToken != "" {
		dec, err := s.vault.DecryptString(encToken)
		if err != nil {
			return fmt.Errorf("decrypt stored api token: %w", err)
		}
		s.apiToken = dec
	}

	var encTG string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, settingKeyTelegramToken).Scan(&encTG); err == nil && encTG != "" {
		if dec, err := s.vault.DecryptString(encTG); err == nil {
			s.telegramToken = dec
		}
	}

	s.syncTokenMaskLocked()
	return nil
}

func (s *Store) syncTokenMaskLocked() {
	s.settings.HasAPIToken = s.apiToken != ""
	s.settings.APITokenMasked = MaskToken(s.apiToken)
	s.settings.HasTelegramToken = s.telegramToken != ""
}

func (s *Store) saveRuntimeSettingsLocked(ctx context.Context, st RuntimeSettings) error {
	st.HasAPIToken = false
	st.APITokenMasked = ""
	st.HasTelegramToken = false
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO app_settings(key, value, is_secret, key_version, updated_at)
		VALUES(?, ?, 0, 1, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP
	`, settingKeyRuntime, string(b))
	return err
}

func (s *Store) GetTelegramBotToken() string {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.telegramToken
}

func (s *Store) SetTelegramBotToken(ctx context.Context, plainToken string) error {
	tok := strings.TrimSpace(plainToken)
	enc := ""
	if tok != "" {
		var err error
		enc, err = s.vault.EncryptString(tok)
		if err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO app_settings(key, value, is_secret, key_version, updated_at)
		VALUES(?, ?, 1, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, key_version = excluded.key_version, updated_at = CURRENT_TIMESTAMP
	`, settingKeyTelegramToken, enc, s.vault.KeyVersion())
	if err != nil {
		return err
	}
	s.settingsMu.Lock()
	s.telegramToken = tok
	s.syncTokenMaskLocked()
	s.settingsMu.Unlock()
	return nil
}

func (s *Store) GetSettings() RuntimeSettings {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.settings
}

func (s *Store) GetAPIToken() string {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.apiToken
}

func (s *Store) SetAPIToken(ctx context.Context, plainToken string) error {
	tok := strings.TrimSpace(plainToken)
	enc := ""
	if tok != "" {
		var err error
		enc, err = s.vault.EncryptString(tok)
		if err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO app_settings(key, value, is_secret, key_version, updated_at)
		VALUES(?, ?, 1, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, key_version = excluded.key_version, updated_at = CURRENT_TIMESTAMP
	`, settingKeyAPIToken, enc, s.vault.KeyVersion())
	if err != nil {
		return err
	}
	s.settingsMu.Lock()
	s.apiToken = tok
	s.syncTokenMaskLocked()
	s.settingsMu.Unlock()
	return nil
}

func (s *Store) UpdateSettings(ctx context.Context, mutator func(*RuntimeSettings)) (RuntimeSettings, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	next := s.settings
	mutator(&next)
	// Clamp sane safety bounds
	if next.Mode != "mock" && next.Mode != "live" {
		next.Mode = "mock"
	}
	if next.WorkMode != "fleets" && next.WorkMode != "single" {
		next.WorkMode = "fleets"
	}
	if next.PollIntervalSec < 1 {
		next.PollIntervalSec = 1
	}
	if next.MinActionDelaySec < 0 {
		next.MinActionDelaySec = 0
	}
	if next.MaxActionDelaySec < next.MinActionDelaySec {
		next.MaxActionDelaySec = next.MinActionDelaySec
	}
	if next.WorkerThreads < 1 {
		next.WorkerThreads = maxInt(next.MaxConcurrency, 1)
	}
	if next.WorkerThreads > 100 {
		next.WorkerThreads = 100
	}
	if next.MaxConcurrency != next.WorkerThreads {
		// Keep legacy MaxConcurrency synced when caller mutated either field
		if next.MaxConcurrency != s.settings.MaxConcurrency && next.WorkerThreads == s.settings.WorkerThreads {
			next.WorkerThreads = next.MaxConcurrency
		}
		if next.WorkerThreads < 1 {
			next.WorkerThreads = 1
		}
		if next.WorkerThreads > 100 {
			next.WorkerThreads = 100
		}
		next.MaxConcurrency = next.WorkerThreads
	}
	if next.HealthcheckThreads < 1 {
		next.HealthcheckThreads = 15
	}
	if next.HealthcheckThreads > 50 {
		next.HealthcheckThreads = 50
	}
	if next.ReportFlushSize < 1 {
		next.ReportFlushSize = 25
	}
	if next.ReportFlushSize > 500 {
		next.ReportFlushSize = 500
	}
	if next.ReportFlushSec < 1 {
		next.ReportFlushSec = 4
	}
	if next.ReportFlushSec > 60 {
		next.ReportFlushSec = 60
	}
	if next.CooldownMinutes < 1 {
		next.CooldownMinutes = 15
	}
	if next.ProxyTimeoutSec < 2 {
		next.ProxyTimeoutSec = 10
	}
	if next.ProxyTimeoutSec > 60 {
		next.ProxyTimeoutSec = 60
	}
	if next.DefaultProxyScheme != "http" && next.DefaultProxyScheme != "https" && next.DefaultProxyScheme != "socks5" {
		next.DefaultProxyScheme = "http"
	}
	if next.ProxyFailThreshold < 1 {
		next.ProxyFailThreshold = 3
	}
	if next.BatchSize < 1 {
		next.BatchSize = 1
	}
	if next.BatchSize > 200 {
		next.BatchSize = 200
	}
	if next.WarmupFactorPercent < 10 || next.WarmupFactorPercent > 100 {
		next.WarmupFactorPercent = 50
	}
	if next.LikeVerifyMinutes < 1 {
		next.LikeVerifyMinutes = 15
	}
	if next.FollowVerifyHours < 1 {
		next.FollowVerifyHours = 4
	}
	if next.GlobalPerSecLimit < 1 {
		next.GlobalPerSecLimit = 5
	}
	if err := s.saveRuntimeSettingsLocked(ctx, next); err != nil {
		return s.settings, err
	}
	s.settings = next
	s.syncTokenMaskLocked()
	return s.settings, nil
}

// --- Event Logs ---

func (s *Store) InsertEventLog(ctx context.Context, entry EventLog) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO event_logs(ts, level, component, account_id, order_id, event_code, message, meta_json)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
	`, entry.TS.UTC(), entry.Level, entry.Component, entry.AccountID, entry.OrderID, entry.EventCode, Sanitize(entry.Message), Sanitize(entry.MetaJSON))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) ListEventLogs(ctx context.Context, level, component string, accountID *int64, limit int) ([]EventLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT id, ts, level, component, account_id, order_id, event_code, message, meta_json FROM event_logs WHERE 1=1`
	var args []any
	if level != "" {
		q += ` AND level = ?`
		args = append(args, level)
	}
	if component != "" {
		q += ` AND component = ?`
		args = append(args, component)
	}
	if accountID != nil {
		q += ` AND account_id = ?`
		args = append(args, *accountID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EventLog, 0, limit)
	for rows.Next() {
		var e EventLog
		var accID, ordID sql.NullInt64
		if err := rows.Scan(&e.ID, &e.TS, &e.Level, &e.Component, &accID, &ordID, &e.EventCode, &e.Message, &e.MetaJSON); err != nil {
			return nil, err
		}
		if accID.Valid {
			v := accID.Int64
			e.AccountID = &v
		}
		if ordID.Valid {
			v := ordID.Int64
			e.OrderID = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- Proxies ---

func (s *Store) CreateProxy(ctx context.Context, p *Proxy) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO proxies(label, scheme, host, port, country, auth_enc, key_version, max_accounts, status)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.Label, p.Scheme, p.Host, p.Port, strings.ToUpper(p.Country), p.AuthEnc, p.KeyVersion, maxInt(p.MaxAccounts, 1), emptyDefault(p.Status, "active"))
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	p.ID = id
	return id, nil
}

func (s *Store) GetProxy(ctx context.Context, id int64) (*Proxy, error) {
	var p Proxy
	var lastCheck sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT p.id, p.label, p.scheme, p.host, p.port, p.country, p.auth_enc, p.key_version,
		       p.max_accounts, p.status, p.fail_streak, p.last_check_at, p.last_latency_ms,
		       COALESCE(p.last_exit_ip, ''), COALESCE(p.last_error, ''),
		       p.created_at, p.updated_at,
		       (SELECT COUNT(*) FROM accounts a WHERE a.proxy_id = p.id) AS assigned_count
		FROM proxies p WHERE p.id = ?
	`, id).Scan(&p.ID, &p.Label, &p.Scheme, &p.Host, &p.Port, &p.Country, &p.AuthEnc, &p.KeyVersion,
		&p.MaxAccounts, &p.Status, &p.FailStreak, &lastCheck, &p.LastLatencyMs, &p.LastExitIP, &p.LastError,
		&p.CreatedAt, &p.UpdatedAt, &p.AssignedCount)
	if err != nil {
		return nil, err
	}
	if lastCheck.Valid {
		t := lastCheck.Time
		p.LastCheckAt = &t
	}
	p.HasAuth = len(p.AuthEnc) > 0
	return &p, nil
}

func (s *Store) ListProxies(ctx context.Context) ([]Proxy, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.label, p.scheme, p.host, p.port, p.country, p.auth_enc, p.key_version,
		       p.max_accounts, p.status, p.fail_streak, p.last_check_at, p.last_latency_ms,
		       COALESCE(p.last_exit_ip, ''), COALESCE(p.last_error, ''),
		       p.created_at, p.updated_at,
		       (SELECT COUNT(*) FROM accounts a WHERE a.proxy_id = p.id) AS assigned_count
		FROM proxies p ORDER BY p.id DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Proxy, 0)
	for rows.Next() {
		var p Proxy
		var lastCheck sql.NullTime
		if err := rows.Scan(&p.ID, &p.Label, &p.Scheme, &p.Host, &p.Port, &p.Country, &p.AuthEnc, &p.KeyVersion,
			&p.MaxAccounts, &p.Status, &p.FailStreak, &lastCheck, &p.LastLatencyMs, &p.LastExitIP, &p.LastError,
			&p.CreatedAt, &p.UpdatedAt, &p.AssignedCount); err != nil {
			return nil, err
		}
		if lastCheck.Valid {
			t := lastCheck.Time
			p.LastCheckAt = &t
		}
		p.HasAuth = len(p.AuthEnc) > 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) UpdateProxyHealth(ctx context.Context, id int64, status string, failStreak int, latencyMs int64) error {
	return s.UpdateProxyHealthFull(ctx, id, status, failStreak, latencyMs, "", "")
}

func (s *Store) UpdateProxyHealthFull(ctx context.Context, id int64, status string, failStreak int, latencyMs int64, exitIP, lastErr string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE proxies
		SET status = ?, fail_streak = ?, last_latency_ms = ?,
		    last_exit_ip = CASE WHEN ? != '' THEN ? ELSE last_exit_ip END,
		    last_error = ?, last_check_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, status, failStreak, latencyMs, exitIP, exitIP, Sanitize(lastErr), id)
	return err
}

func (s *Store) DeleteProxy(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM proxies WHERE id = ?`, id)
	return err
}

// --- Accounts ---

const accountSelectCols = `
	a.id, a.platform, a.username, a.platform_uid, a.country, a.proxy_id,
	COALESCE(p.label, CASE WHEN p.host IS NOT NULL THEN p.host || ':' || p.port ELSE '' END, '') AS proxy_label,
	COALESCE(p.scheme, '') AS proxy_scheme,
	COALESCE(p.last_exit_ip, '') AS proxy_exit_ip,
	COALESCE(p.last_latency_ms, 0) AS proxy_latency_ms,
	a.cookies_enc, a.key_version, a.tls_profile, a.user_agent, COALESCE(a.ig_www_claim, '0'), a.account_age_days, a.is_private,
	a.enabled, a.local_status, a.pr_account_id, a.pr_link_status, a.pr_check_status, a.pr_check_reason,
	a.ig_confirm_state, a.ig_confirm_how, a.ig_confirm_post_url, a.ig_confirm_until, a.ig_warmup,
	a.like_hour_used, a.like_hour_cap, a.like_day_used, a.like_day_cap,
	a.follow_hour_used, a.follow_hour_cap, a.follow_day_used, a.follow_day_cap,
	a.like_cooldown_until, a.follow_cooldown_until, a.rest_until,
	a.last_action_at, a.last_health_check_at, a.last_seen_alive_at,
	a.unseen_streak, a.last_error,
	(SELECT COUNT(*) FROM assignments t WHERE t.account_id = a.id) AS total_tasks,
	(SELECT COUNT(*) FROM assignments t WHERE t.account_id = a.id AND t.state IN ('settled','reported_on_check','verified_pending_report')) AS success_tasks,
	(SELECT COALESCE(SUM(l.amount_micro_usd), 0) FROM ledger_entries l WHERE l.account_id = a.id AND l.status IN ('on_check','accrued','paid_out')) AS earned_micro_usd,
	a.created_at, a.updated_at
`

func scanAccount(scanner interface{ Scan(dest ...any) error }) (*Account, error) {
	var a Account
	var proxyID sql.NullInt64
	var isPriv, enabled, igWarmup int
	var confirmUntil, likeCD, followCD, restUntil, lastAct, lastHealth, lastAlive sql.NullTime

	err := scanner.Scan(
		&a.ID, &a.Platform, &a.Username, &a.PlatformUID, &a.Country, &proxyID,
		&a.ProxyLabel, &a.ProxyScheme, &a.ProxyExitIP, &a.ProxyLatencyMs,
		&a.CookiesEnc, &a.KeyVersion, &a.TLSProfile, &a.UserAgent, &a.IGWWWClaim, &a.AccountAgeDays, &isPriv,
		&enabled, &a.LocalStatus, &a.PRAccountID, &a.PRLinkStatus, &a.PRCheckStatus, &a.PRCheckReason,
		&a.IGConfirmState, &a.IGConfirmHow, &a.IGConfirmPostURL, &confirmUntil, &igWarmup,
		&a.LikeHourUsed, &a.LikeHourCap, &a.LikeDayUsed, &a.LikeDayCap,
		&a.FollowHourUsed, &a.FollowHourCap, &a.FollowDayUsed, &a.FollowDayCap,
		&likeCD, &followCD, &restUntil, &lastAct, &lastHealth, &lastAlive,
		&a.UnseenStreak, &a.LastError,
		&a.TotalTasks, &a.SuccessTasks, &a.EarnedMicroUSD,
		&a.CreatedAt, &a.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if a.IGWWWClaim == "" {
		a.IGWWWClaim = "0"
	}
	if proxyID.Valid {
		v := proxyID.Int64
		a.ProxyID = &v
	}
	a.IsPrivate = isPriv != 0
	a.Enabled = enabled != 0
	a.IGWarmup = igWarmup != 0
	a.HasCookies = len(a.CookiesEnc) > 0
	a.IGConfirmUntil = nullTimePtr(confirmUntil)
	a.LikeCooldownUntil = nullTimePtr(likeCD)
	a.FollowCooldownUntil = nullTimePtr(followCD)
	a.RestUntil = nullTimePtr(restUntil)
	a.LastActionAt = nullTimePtr(lastAct)
	a.LastHealthCheckAt = nullTimePtr(lastHealth)
	a.LastSeenAliveAt = nullTimePtr(lastAlive)
	return &a, nil
}

func (s *Store) CreateAccount(ctx context.Context, a *Account) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO accounts(
			platform, username, platform_uid, country, proxy_id, cookies_enc, key_version,
			tls_profile, user_agent, ig_www_claim, account_age_days, is_private, enabled, local_status,
			pr_link_status, pr_check_status, ig_confirm_state, ig_warmup,
			like_hour_cap, like_day_cap, follow_hour_cap, follow_day_cap
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		emptyDefault(a.Platform, "instagram"),
		a.Username,
		a.PlatformUID,
		strings.ToUpper(a.Country),
		a.ProxyID,
		a.CookiesEnc,
		maxInt(a.KeyVersion, 1),
		emptyDefault(a.TLSProfile, "chrome_131"),
		a.UserAgent,
		emptyDefault(a.IGWWWClaim, "0"),
		a.AccountAgeDays,
		boolToInt(a.IsPrivate),
		boolToInt(a.Enabled),
		emptyDefault(a.LocalStatus, "PENDING_CONFIRM"),
		emptyDefault(a.PRLinkStatus, "unlinked"),
		emptyDefault(a.PRCheckStatus, "none"),
		emptyDefault(a.IGConfirmState, "none"),
		boolToInt(a.IGWarmup),
		maxInt(a.LikeHourCap, 10),
		maxInt(a.LikeDayCap, 40),
		maxInt(a.FollowHourCap, 5),
		maxInt(a.FollowDayCap, 20),
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	a.ID = id
	return id, nil
}

func (s *Store) GetAccount(ctx context.Context, id int64) (*Account, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountSelectCols+` FROM accounts a LEFT JOIN proxies p ON p.id = a.proxy_id WHERE a.id = ?`, id)
	return scanAccount(row)
}

func (s *Store) GetAccountByUsername(ctx context.Context, platform, username string) (*Account, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountSelectCols+` FROM accounts a LEFT JOIN proxies p ON p.id = a.proxy_id WHERE a.platform = ? AND a.username = ?`, platform, strings.ToLower(strings.TrimSpace(username)))
	return scanAccount(row)
}

func (s *Store) ListAccounts(ctx context.Context, platform string) ([]Account, error) {
	q := `SELECT ` + accountSelectCols + ` FROM accounts a LEFT JOIN proxies p ON p.id = a.proxy_id`
	var args []any
	if platform != "" {
		q += ` WHERE a.platform = ?`
		args = append(args, platform)
	}
	q += ` ORDER BY a.id DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Account, 0)
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAccount(ctx context.Context, a *Account) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE accounts SET
			platform_uid = ?, country = ?, proxy_id = ?, cookies_enc = ?, key_version = ?,
			tls_profile = ?, user_agent = ?, ig_www_claim = ?, account_age_days = ?, is_private = ?, enabled = ?,
			local_status = ?, pr_account_id = ?, pr_link_status = ?, pr_check_status = ?, pr_check_reason = ?,
			ig_confirm_state = ?, ig_confirm_how = ?, ig_confirm_post_url = ?, ig_confirm_until = ?, ig_warmup = ?,
			like_hour_used = ?, like_hour_cap = ?, like_day_used = ?, like_day_cap = ?,
			follow_hour_used = ?, follow_hour_cap = ?, follow_day_used = ?, follow_day_cap = ?,
			like_cooldown_until = ?, follow_cooldown_until = ?, rest_until = ?,
			last_action_at = ?, last_health_check_at = ?, last_seen_alive_at = ?,
			unseen_streak = ?, last_error = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`,
		a.PlatformUID, strings.ToUpper(a.Country), a.ProxyID, a.CookiesEnc, maxInt(a.KeyVersion, 1),
		a.TLSProfile, a.UserAgent, emptyDefault(a.IGWWWClaim, "0"), a.AccountAgeDays, boolToInt(a.IsPrivate), boolToInt(a.Enabled),
		a.LocalStatus, a.PRAccountID, a.PRLinkStatus, a.PRCheckStatus, a.PRCheckReason,
		a.IGConfirmState, a.IGConfirmHow, a.IGConfirmPostURL, a.IGConfirmUntil, boolToInt(a.IGWarmup),
		a.LikeHourUsed, a.LikeHourCap, a.LikeDayUsed, a.LikeDayCap,
		a.FollowHourUsed, a.FollowHourCap, a.FollowDayUsed, a.FollowDayCap,
		a.LikeCooldownUntil, a.FollowCooldownUntil, a.RestUntil,
		a.LastActionAt, a.LastHealthCheckAt, a.LastSeenAliveAt,
		a.UnseenStreak, Sanitize(a.LastError), a.ID,
	)
	return err
}

// UpdateAccountSession atomically updates only the encrypted cookies and x-ig-www-claim without overwriting other columns.
func (s *Store) UpdateAccountSession(ctx context.Context, accountID int64, cookiesEnc []byte, keyVersion int, igWWWClaim string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE accounts
		SET cookies_enc = ?, key_version = ?, ig_www_claim = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, cookiesEnc, maxInt(keyVersion, 1), emptyDefault(igWWWClaim, "0"), accountID)
	return err
}

func (s *Store) SetAccountEnabled(ctx context.Context, id int64, enabled bool) error {
	status := "disabled"
	if enabled {
		// Restore to PENDING_CONFIRM or idle based on ig_confirm_state
		_, err := s.db.ExecContext(ctx, `
			UPDATE accounts
			SET enabled = 1,
			    local_status = CASE
			        WHEN local_status = 'disabled' AND ig_confirm_state != 'confirmed' THEN 'PENDING_CONFIRM'
			        WHEN local_status = 'disabled' AND ig_warmup = 1 THEN 'WARMING'
			        WHEN local_status = 'disabled' THEN 'idle'
			        ELSE local_status
			    END,
			    updated_at = CURRENT_TIMESTAMP
			WHERE id = ?
		`, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE accounts SET enabled = 0, local_status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, status, id)
	return err
}

func (s *Store) DeleteAccount(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, id)
	return err
}

// --- Services ---

func (s *Store) UpsertService(ctx context.Context, svc Service) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO services(service_id, platform, action, name, reward_micro_usd, available, recommended_delay, enabled, software_allowed, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(service_id) DO UPDATE SET
			platform = excluded.platform,
			action = excluded.action,
			name = excluded.name,
			reward_micro_usd = excluded.reward_micro_usd,
			available = excluded.available,
			recommended_delay = excluded.recommended_delay,
			software_allowed = CASE WHEN services.software_allowed = 0 THEN 0 ELSE excluded.software_allowed END,
			updated_at = CURRENT_TIMESTAMP
	`, svc.ServiceID, svc.Platform, svc.Action, svc.Name, svc.RewardMicroUSD, svc.Available, svc.RecommendedDelay, boolToInt(svc.Enabled), boolToInt(svc.SoftwareAllowed))
	return err
}

func (s *Store) ListServices(ctx context.Context) ([]Service, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT service_id, platform, action, name, reward_micro_usd, available, recommended_delay,
		       enabled, software_allowed, empty_cooldown_until, updated_at
		FROM services ORDER BY platform, service_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Service, 0)
	for rows.Next() {
		var sv Service
		var en, allowed int
		var cd sql.NullTime
		if err := rows.Scan(&sv.ServiceID, &sv.Platform, &sv.Action, &sv.Name, &sv.RewardMicroUSD,
			&sv.Available, &sv.RecommendedDelay, &en, &allowed, &cd, &sv.UpdatedAt); err != nil {
			return nil, err
		}
		sv.Enabled = en != 0
		sv.SoftwareAllowed = allowed != 0
		sv.EmptyCooldownUntil = nullTimePtr(cd)
		out = append(out, sv)
	}
	return out, rows.Err()
}

func (s *Store) SetServiceEnabled(ctx context.Context, serviceID int64, enabled bool) error {
	if enabled {
		var allowed int
		if err := s.db.QueryRowContext(ctx, `SELECT software_allowed FROM services WHERE service_id = ?`, serviceID).Scan(&allowed); err != nil {
			return err
		}
		if allowed == 0 {
			return errors.New("service is marked service_not_for_software and cannot be enabled")
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE services SET enabled = ?, updated_at = CURRENT_TIMESTAMP WHERE service_id = ?`, boolToInt(enabled), serviceID)
	return err
}

func (s *Store) DisableSoftwareService(ctx context.Context, serviceID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE services SET software_allowed = 0, enabled = 0, updated_at = CURRENT_TIMESTAMP WHERE service_id = ?`, serviceID)
	return err
}

func (s *Store) SetServiceEmptyCooldown(ctx context.Context, serviceID int64, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE services SET empty_cooldown_until = ?, updated_at = CURRENT_TIMESTAMP WHERE service_id = ?`, until.UTC(), serviceID)
	return err
}

// --- Assignments & Crash Recovery ---

func (s *Store) CreateAssignment(ctx context.Context, a *Assignment) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO assignments(
			order_id, service_id, account_id, platform, action, target_url, target_resolved_id,
			reward_micro_usd, mode, state, issued_at, expires_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(order_id, account_id) DO UPDATE SET
			state = excluded.state,
			expires_at = excluded.expires_at,
			last_error = ''
	`, a.OrderID, a.ServiceID, a.AccountID, a.Platform, a.Action, a.TargetURL, a.TargetResolvedID,
		a.RewardMicroUSD, emptyDefault(a.Mode, "batch"), emptyDefault(a.State, "assigned"),
		a.IssuedAt.UTC(), a.ExpiresAt.UTC())
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	a.ID = id
	return id, nil
}

func (s *Store) UpdateAssignmentState(ctx context.Context, id int64, state, resolvedID, lastErr string, executedAt, reportedAt *time.Time, incAttempts bool) error {
	inc := 0
	if incAttempts {
		inc = 1
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE assignments SET
			state = ?,
			target_resolved_id = CASE WHEN ? != '' THEN ? ELSE target_resolved_id END,
			last_error = ?,
			executed_at = COALESCE(?, executed_at),
			reported_at = COALESCE(?, reported_at),
			report_attempts = report_attempts + ?
		WHERE id = ?
	`, state, resolvedID, resolvedID, Sanitize(lastErr), executedAt, reportedAt, inc, id)
	return err
}

func (s *Store) ListAssignmentsByStates(ctx context.Context, states []string, limit int) ([]Assignment, error) {
	if len(states) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	placeholders := make([]string, len(states))
	args := make([]any, 0, len(states)+1)
	for i, st := range states {
		placeholders[i] = "?"
		args = append(args, st)
	}
	args = append(args, limit)
	q := fmt.Sprintf(`
		SELECT t.id, t.order_id, t.service_id, t.account_id, COALESCE(a.username, ''),
		       t.platform, t.action, t.target_url, t.target_resolved_id, t.reward_micro_usd,
		       t.mode, t.state, t.issued_at, t.expires_at, t.executed_at, t.reported_at,
		       t.report_attempts, t.last_error
		FROM assignments t
		LEFT JOIN accounts a ON a.id = t.account_id
		WHERE t.state IN (%s)
		ORDER BY t.id DESC LIMIT ?
	`, strings.Join(placeholders, ","))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAssignments(rows)
}

func (s *Store) ListRecentAssignments(ctx context.Context, limit int) ([]Assignment, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id, t.order_id, t.service_id, t.account_id, COALESCE(a.username, ''),
		       t.platform, t.action, t.target_url, t.target_resolved_id, t.reward_micro_usd,
		       t.mode, t.state, t.issued_at, t.expires_at, t.executed_at, t.reported_at,
		       t.report_attempts, t.last_error
		FROM assignments t
		LEFT JOIN accounts a ON a.id = t.account_id
		ORDER BY t.id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAssignments(rows)
}

func scanAssignments(rows *sql.Rows) ([]Assignment, error) {
	out := make([]Assignment, 0)
	for rows.Next() {
		var a Assignment
		var execAt, repAt sql.NullTime
		if err := rows.Scan(
			&a.ID, &a.OrderID, &a.ServiceID, &a.AccountID, &a.AccountUsername,
			&a.Platform, &a.Action, &a.TargetURL, &a.TargetResolvedID, &a.RewardMicroUSD,
			&a.Mode, &a.State, &a.IssuedAt, &a.ExpiresAt, &execAt, &repAt,
			&a.ReportAttempts, &a.LastError,
		); err != nil {
			return nil, err
		}
		a.ExecutedAt = nullTimePtr(execAt)
		a.ReportedAt = nullTimePtr(repAt)
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- Ledger & Payout Cycles ---

func (s *Store) InsertLedgerEntry(ctx context.Context, e *LedgerEntry) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO ledger_entries(assignment_id, account_id, utc_date, platform, action, amount_micro_usd, status, payout_cycle_id)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(assignment_id) DO NOTHING
	`, e.AssignmentID, e.AccountID, e.UTCDate, e.Platform, e.Action, e.AmountMicroUSD, emptyDefault(e.Status, "on_check"), e.PayoutCycleID)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	e.ID = id
	return id, nil
}

func (s *Store) ListPayoutCycles(ctx context.Context, limit int) ([]PayoutCycle, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, requested_micro_usd, settled_micro_usd, status, risk_accounts_json, note, created_at, completed_at
		FROM payout_cycles ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PayoutCycle, 0)
	for rows.Next() {
		var pc PayoutCycle
		var comp sql.NullTime
		if err := rows.Scan(&pc.ID, &pc.Kind, &pc.RequestedMicroUSD, &pc.SettledMicroUSD, &pc.Status, &pc.RiskAccountsJSON, &pc.Note, &pc.CreatedAt, &comp); err != nil {
			return nil, err
		}
		pc.CompletedAt = nullTimePtr(comp)
		out = append(out, pc)
	}
	return out, rows.Err()
}

// --- Telemetry & Alerts (Command Center) ---

func (s *Store) CountTodayTasks(ctx context.Context) (int, error) {
	todayUTC := time.Now().UTC().Format("2006-01-02")
	var cnt int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM ledger_entries
		WHERE utc_date = ? AND status IN ('on_check', 'accrued', 'paid_out')
	`, todayUTC).Scan(&cnt)
	return cnt, err
}

func (s *Store) GetHourlyTelemetry24h(ctx context.Context) ([]HourlyTelemetryPoint, error) {
	now := time.Now().UTC().Truncate(time.Hour)
	points := make([]HourlyTelemetryPoint, 24)
	byHour := make(map[string]*HourlyTelemetryPoint, 24)
	for i := 0; i < 24; i++ {
		t := now.Add(-time.Duration(23-i) * time.Hour)
		key := t.Format("2006-01-02 15:00")
		points[i] = HourlyTelemetryPoint{
			HourUTC: key,
			Label:   t.Format("15:00"),
		}
		byHour[key] = &points[i]
	}

	since := now.Add(-23 * time.Hour)
	rows, err := s.db.QueryContext(ctx, `
		SELECT issued_at, action, state, reward_micro_usd
		FROM assignments
		WHERE issued_at >= ?
	`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var issuedAt time.Time
		var action, state string
		var reward int64
		if err := rows.Scan(&issuedAt, &action, &state, &reward); err != nil {
			return nil, err
		}
		hr := issuedAt.UTC().Format("2006-01-02 15:00")
		pt, ok := byHour[hr]
		if !ok {
			continue
		}
		switch state {
		case "settled", "reported_on_check", "verified_pending_report":
			if action == "like" {
				pt.LikesOK++
			} else if action == "follow" {
				pt.FollowsOK++
			}
			pt.EarnedMicroUSD += reward
		case "canceled", "ignored", "expired", "report_failed":
			pt.Failed++
		}
	}

	// Count rate_limited / cooldown / flood events per hour from event_logs
	r2, err := s.db.QueryContext(ctx, `
		SELECT ts
		FROM event_logs
		WHERE ts >= ? AND event_code IN ('account_cooldown', 'rate_flood', 'service_empty_cooldown')
	`, since)
	if err == nil {
		defer r2.Close()
		for r2.Next() {
			var ts time.Time
			if err := r2.Scan(&ts); err == nil {
				if pt, ok := byHour[ts.UTC().Format("2006-01-02 15:00")]; ok {
					pt.RateLimited++
				}
			}
		}
	}
	return points, nil
}

func (s *Store) ListRecentAlerts(ctx context.Context, limit int) ([]AlertItem, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ts, level, component, event_code, account_id, message
		FROM event_logs
		WHERE level IN ('warn', 'error')
		   OR event_code IN ('account_quarantined', 'account_cooldown', 'rate_flood', 'redis_down', 'proxy_dead', 'private_warning', 'pre_withdraw_check')
		ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AlertItem, 0, limit)
	for rows.Next() {
		var it AlertItem
		var lvl string
		var accID sql.NullInt64
		if err := rows.Scan(&it.ID, &it.TS, &lvl, &it.Component, &it.EventCode, &accID, &it.Message); err != nil {
			return nil, err
		}
		if accID.Valid {
			v := accID.Int64
			it.AccountID = &v
		}
		switch {
		case lvl == "error" || it.EventCode == "account_quarantined" || it.EventCode == "redis_down":
			it.Severity = "CRITICAL"
		case lvl == "warn":
			it.Severity = "WARN"
		default:
			it.Severity = "INFO"
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// --- Helpers ---

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func maxInt(v, min int) int {
	if v < min {
		return min
	}
	return v
}

func emptyDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func nullTimePtr(nt sql.NullTime) *time.Time {
	if !nt.Valid {
		return nil
	}
	t := nt.Time.UTC()
	return &t
}
