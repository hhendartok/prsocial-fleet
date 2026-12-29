# ARCHITECTURE.md — `prsocial-fleet` System Blueprint

> **Target**: Production-grade modular Go worker fleet for PR.SOCIAL Official Worker API v1.
> **MVP Scope (Stage 1)**: Instagram HTTP/API + session cookie executor (`like` & `follow` only, per official API contract), SQLite (WAL) persistence, AES-256-GCM secret vault, UTC payout/freeze ledger, interactive mobile-first dark Web Dashboard, and full local PR.SOCIAL Mock Server.
> **Extensibility**: Clean `PlatformExecutor` plugin seam to add TikTok, X (Twitter), Telegram, or YouTube without modifying the core scheduler, ledger, or dashboard shell.

---

## 1. Repository & Package Layout

```text
/root/projects/prsocial-fleet/
├── AGENTS.md                         # Multi-role team & sub-agent delegation protocol
├── go.mod                            # Go 1.27+ module (prsocial-fleet)
├── .env.example                      # Safe template for runtime secrets (never commit .env)
├── .gitignore                        # Excludes .env, *.db*, binaries, logs
├── cmd/
│   └── prsocial-fleet/
│       └── main.go                   # Wiring: config, SQLite WAL, vault, worker engine, web server, graceful shutdown
├── docs/
│   ├── PRSOCIAL_API_SPEC.md          # Audited Official Worker API v1 contract
│   └── ARCHITECTURE.md               # This blueprint (interfaces, DB schema, REST/SSE API)
└── internal/
    ├── api/                          # Divisi 1: PR.SOCIAL Worker API v1 client, dual rate limiter, TTL & retry_after guard
    ├── account/                      # Divisi 2: AES-256-GCM vault, sticky proxy pool, TLS/JA3 profile, warmup & anti-ban FSM
    ├── executor/
    │   ├── executor.go               # Shared PlatformExecutor interface & canonical result/error types
    │   └── instagram/                # Divisi 3: Instagram HTTP + session cookie executor (like, follow, state verify)
    ├── ledger/                       # Divisi 4: UTC earning ledger, 24-48h frozen vs withdrawable, pre-withdraw health & return risk
    ├── web/                          # Divisi 5: REST API, SSE/WS live event hub, embedded mobile-first dark UI
    └── mock/                         # Divisi 6: Local PR.SOCIAL Worker API v1 + IG HTTP mock server for E2E & chaos tests
```

*(During Wave 1 implementation, shared domain models, SQLite migrations, and EventBus can live in `internal/store/` or `internal/core/` as a thin dependency-free leaf package imported by the 6 divisions.)*

---

## 2. Core Interfaces & Module Boundaries

### 2.1 `PlatformExecutor` (`internal/executor`)
```go
type ActionType string

const (
    ActionLike   ActionType = "like"
    ActionFollow ActionType = "follow"
    // Future: ActionView, ActionSubscribe, ...
)

type ExecStatus string

const (
    ExecVerified        ExecStatus = "verified"          // Action performed AND state verified -> safe to /report
    ExecAlreadyDone     ExecStatus = "already_done"      // Target already liked/followed -> safe to /ignore (never false-report unless verified)
    ExecTargetDead      ExecStatus = "target_dead"       // 404, deleted, private target -> call /cancel
    ExecAccountChallenge ExecStatus = "account_challenge"// Checkpoint/challenge/login_required -> /ignore + quarantine account
    ExecRateLimited     ExecStatus = "rate_limited"      // IG 429 / action block -> /ignore + local cooldown
    ExecTransientError  ExecStatus = "transient_error"   // Proxy/network timeout -> /ignore + proxy health strike
)

type ExecRequest struct {
    OrderID   int64
    Platform  string
    Action    ActionType
    TargetURL string
    Account   AccountRuntimeContext // Decrypted in-memory only for call duration
}

type ExecResult struct {
    Status        ExecStatus
    TargetID      string // Resolved IG media_id or user_id
    HTTPStatus    int
    LatencyMs     int64
    ErrorCode     string
    ErrorMessage  string // Sanitized — never contains cookies/proxies
    VerifiedState bool   // MUST be true before /report is allowed
}

type PlatformExecutor interface {
    Platform() string
    SupportedActions() []ActionType
    Execute(ctx context.Context, req ExecRequest) ExecResult
    CheckAccountHealth(ctx context.Context, acct AccountRuntimeContext) AccountHealthResult
}
```

### 2.2 Anti-False-Report & Anti-Undo Invariants
1. **Strict Gate Before `/report` or `/check`**: The dispatcher ONLY enqueues an assignment to `/report` if `ExecResult.Status == ExecVerified && ExecResult.VerifiedState == true`.
2. **Exact Release Routing**:
   - `ExecTargetDead` → `GET /api/v1/cancel` (tells PR.SOCIAL target link is dead/private).
   - `ExecAccountChallenge | ExecRateLimited | ExecTransientError | ExecAlreadyDone` → `GET /api/v1/ignore` (releases slot without falsely flagging healthy buyer links).
3. **Zero Undo Codepath**: `internal/executor/instagram` MUST NOT implement or expose `unlike` or `unfollow` methods.

---

## 3. Concurrency, Scheduling & Rate-Limit Architecture

### 3.1 Dual Rate-Limiter (Matching PR.SOCIAL Server Buckets)
- **Bucket A — Work & Management** (`<= 55 req/min` safety margin below 60/min): `/services`, `/getOrders`, `/getOrder`, `/accounts/*`.
- **Bucket B — Finish & Release** (`<= 55 req/min` safety margin below 60/min): `/report`, `/check`, `/ignore`, `/cancel`.
- **Global IP 429 Circuit Breaker**: Any `HTTP 429` sets an atomic `globalPauseUntil` timestamp (`max(body.retry_after, Retry-After header)`), pausing both buckets immediately.

### 3.2 Fleet Execution Loop
1. **Health & Service Sync Loop** (every 60s):
   - Poll `GET /api/v1/health` (pause dispatching if `redis == false`).
   - Poll `GET /api/v1/services`; filter only `platform == "instagram"` AND `action IN ("like", "follow")`. Any service returning `service_not_for_software` is auto-disabled.
2. **Account Confirmation Loop (IG Exam)**:
   - Unconfirmed IG accounts (`confirm_state != "confirmed"`) are excluded from follow services and batch follow pulls.
   - Polls `GET /api/v1/accounts/confirm` (and optionally `post=1` when no like orders exist) and routes `like_task` / `post` execution via single mode until `state == "confirmed"`.
3. **Proactive Limits Sync Loop**:
   - Periodically calls `GET /api/v1/accounts/limits` to update server-side `warmup`, `like/follow` hour/day usage, `wait`, and `rest_until` in SQLite.
4. **Batch Dispatcher (`POST /getOrders`)**:
   - Checks local eligible account count (active + confirmed + healthy + not busy + not in local/server cooldown + valid proxy).
   - Respects per-`service_id` `empty` cooldown (60s).
   - Pulls `count = min(eligibleCount, config.BatchSize, 200)`.
   - Persists every assignment immediately in `assignments` with `expires_at = issued_at + ttl (600s)`.
5. **Per-Account Worker Pool**:
   - Bounded worker goroutines (configurable global concurrency, strict **1 active assignment per account** mutex + DB constraint).
   - Injects human-like randomized jitter delay (`>= max(service.delay, config.MinActionDelaySec)`).
   - Aborts execution if remaining assignment TTL `< 30s` (calls `/ignore` instead of risking expired report).
6. **Batch Reporter (`POST /report`)**:
   - Flushes verified completions every 3–5 seconds OR when batch reaches 50 (capped at 500) OR urgently when any pending report has `< 60s` TTL remaining.
   - Because `/report` is idempotent, transient network/`server_error` failures retry safely until settled or TTL expires.

---

## 4. Security & Cryptography Design

- **Database**: SQLite 3 in **WAL mode** (`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON; PRAGMA synchronous=NORMAL;`), pure-Go driver (`modernc.org/sqlite`) to keep builds reproducible and CGO-free (or evaluated during Wave 1).
- **Secret Vault (AES-256-GCM)**:
  - Master key: 32-byte key loaded from `VAULT_MASTER_KEY` env var (base64/hex encoded, never stored in SQLite).
  - Encrypted fields: Instagram cookies JSON (`sessionid`, `csrftoken`, `ds_user_id`, `mid`, `ig_did`, `rur`), proxy auth credentials, and PR.SOCIAL `api_token` (if updated via dashboard).
  - Storage format: `nonce (12B) || ciphertext || tag (16B)` + `key_version` column to support future key rotation.
- **Log Redaction Middleware**: Structured logger (`log/slog`) strips/redacts `api_token=prsa_*`, `sessionid=`, proxy `user:pass@`, and `Authorization` headers across stdout, DB logs, and SSE streams.
- **Dashboard Security**:
  - Default bind `127.0.0.1:8090` (configurable via `WEB_LISTEN_ADDR`, avoiding code-server and Hermes Webapp on port 9120).
  - Admin auth via `DASHBOARD_ADMIN_TOKEN` / session cookie (`HttpOnly`, `SameSite=Strict`).
  - Secret fields are write-only on REST API: GET endpoints return masked indicators (`has_cookie: true`, `cookie_updated_at`, `proxy_host_masked`) — never raw cookies or API tokens.

---

## 5. SQLite Database Schema (WAL)

```sql
-- 1. Runtime configuration (non-secret settings + encrypted secrets with is_secret=1)
CREATE TABLE app_settings (
    key            TEXT PRIMARY KEY,
    value          TEXT NOT NULL,            -- Plain JSON/string or base64 AES-256-GCM blob if is_secret=1
    is_secret      INTEGER NOT NULL DEFAULT 0,
    key_version    INTEGER NOT NULL DEFAULT 1,
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 2. Proxies (sticky assignment pool)
CREATE TABLE proxies (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    label          TEXT NOT NULL DEFAULT '',
    scheme         TEXT NOT NULL DEFAULT 'http', -- http | https | socks5
    host           TEXT NOT NULL,
    port           INTEGER NOT NULL,
    country        TEXT NOT NULL DEFAULT '',     -- ISO-2 (e.g. US, ID)
    auth_enc       BLOB,                         -- AES-256-GCM encrypted {"user":"...","pass":"..."}
    key_version    INTEGER NOT NULL DEFAULT 1,
    max_accounts   INTEGER NOT NULL DEFAULT 1,   -- Recommended 1:1 sticky mapping
    status         TEXT NOT NULL DEFAULT 'active', -- active | degraded | dead | disabled
    fail_streak    INTEGER NOT NULL DEFAULT 0,
    last_check_at  DATETIME,
    last_latency_ms INTEGER,
    created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX idx_proxies_endpoint ON proxies(scheme, host, port, label);

-- 3. Social accounts fleet (platform-agnostic; MVP = instagram)
CREATE TABLE accounts (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    platform            TEXT NOT NULL DEFAULT 'instagram',
    username            TEXT NOT NULL,           -- Normalized lowercase (a-z0-9._)
    platform_uid        TEXT NOT NULL DEFAULT '',-- IG numeric ds_user_id (immutable across renames)
    country             TEXT NOT NULL DEFAULT '',-- ISO-2 sent to /accounts/add
    proxy_id            INTEGER REFERENCES proxies(id) ON DELETE SET NULL,
    cookies_enc         BLOB NOT NULL,           -- AES-256-GCM encrypted session cookies JSON
    key_version         INTEGER NOT NULL DEFAULT 1,
    tls_profile         TEXT NOT NULL DEFAULT 'chrome_131', -- Sticky JA3/TLS fingerprint profile
    user_agent          TEXT NOT NULL DEFAULT '',
    account_age_days    INTEGER NOT NULL DEFAULT 0, -- Operator-entered age for local warmup curve

    -- Operational & local control flags
    enabled             INTEGER NOT NULL DEFAULT 1, -- Operator Start/Stop toggle per account
    local_status        TEXT NOT NULL DEFAULT 'idle',
    -- idle | working | cooldown | checkpoint | challenge | logged_out | banned | disabled

    -- PR.SOCIAL synced state
    pr_account_id       INTEGER,
    pr_link_status      TEXT NOT NULL DEFAULT 'unlinked', -- unlinked | active | banned
    pr_check_status     TEXT NOT NULL DEFAULT 'none',     -- none | pending | passed | failed | skipped
    pr_check_reason     TEXT NOT NULL DEFAULT '',
    ig_confirm_state    TEXT NOT NULL DEFAULT 'none',     -- none | waiting | checking | failed | confirmed
    ig_confirm_how      TEXT NOT NULL DEFAULT '',         -- like_task | post
    ig_confirm_post_url TEXT NOT NULL DEFAULT '',
    ig_confirm_until    DATETIME,
    ig_warmup           INTEGER NOT NULL DEFAULT 1,       -- 1 during first week (50% cap)

    -- Local + server pacing counters & cooldowns
    like_hour_used      INTEGER NOT NULL DEFAULT 0,
    like_hour_cap       INTEGER NOT NULL DEFAULT 10,
    like_day_used       INTEGER NOT NULL DEFAULT 0,
    like_day_cap        INTEGER NOT NULL DEFAULT 40,
    follow_hour_used    INTEGER NOT NULL DEFAULT 0,
    follow_hour_cap     INTEGER NOT NULL DEFAULT 5,
    follow_day_used     INTEGER NOT NULL DEFAULT 0,
    follow_day_cap      INTEGER NOT NULL DEFAULT 20,
    like_cooldown_until DATETIME,
    follow_cooldown_until DATETIME,
    rest_until          DATETIME,
    last_action_at      DATETIME,
    last_health_check_at DATETIME,
    last_seen_alive_at  DATETIME,                -- Used for Pre-Withdraw Health Check
    unseen_streak       INTEGER NOT NULL DEFAULT 0,
    last_error          TEXT NOT NULL DEFAULT '',

    created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(platform, username)
);
CREATE INDEX idx_accounts_dispatch ON accounts(platform, enabled, local_status, pr_link_status, ig_confirm_state);
CREATE INDEX idx_accounts_proxy ON accounts(proxy_id);

-- 4. PR.SOCIAL services catalog & cooldowns
CREATE TABLE services (
    service_id          INTEGER PRIMARY KEY,
    platform            TEXT NOT NULL,
    action              TEXT NOT NULL,           -- like | follow | ...
    name                TEXT NOT NULL,
    reward_micro_usd    INTEGER NOT NULL DEFAULT 0, -- Reference payout (1 USD = 1,000,000)
    available           INTEGER NOT NULL DEFAULT 0,
    recommended_delay   INTEGER NOT NULL DEFAULT 15,
    enabled             INTEGER NOT NULL DEFAULT 0, -- Operator toggle
    software_allowed    INTEGER NOT NULL DEFAULT 1, -- 0 if service_not_for_software returned
    empty_cooldown_until DATETIME,
    updated_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- 5. Active & historical task assignments (600s TTL tracking + idempotent report queue)
CREATE TABLE assignments (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    order_id            INTEGER NOT NULL,
    service_id          INTEGER NOT NULL,
    account_id          INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    platform            TEXT NOT NULL,
    action              TEXT NOT NULL,
    target_url          TEXT NOT NULL,
    target_resolved_id  TEXT NOT NULL DEFAULT '',
    reward_micro_usd    INTEGER NOT NULL DEFAULT 0,
    mode                TEXT NOT NULL DEFAULT 'batch', -- batch | single | confirm_post

    state               TEXT NOT NULL DEFAULT 'assigned',
    -- assigned | executing | verified_pending_report | reported_on_check | settled |
    -- ignored | canceled | expired | report_failed

    issued_at           DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at          DATETIME NOT NULL,       -- issued_at + 600s
    executed_at         DATETIME,
    reported_at         DATETIME,
    report_attempts     INTEGER NOT NULL DEFAULT 0,
    last_error          TEXT NOT NULL DEFAULT '',
    UNIQUE(order_id, account_id)
);
CREATE INDEX idx_assignments_state_exp ON assignments(state, expires_at);
CREATE INDEX idx_assignments_account ON assignments(account_id, state);

-- 6. Earning ledger per account per UTC date (24-48h freeze & return-risk source of truth)
CREATE TABLE ledger_entries (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    assignment_id       INTEGER UNIQUE REFERENCES assignments(id) ON DELETE SET NULL,
    account_id          INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    utc_date            TEXT NOT NULL,           -- 'YYYY-MM-DD' in UTC (determines 24-48h SOFTWARE_HOLD)
    platform            TEXT NOT NULL,
    action              TEXT NOT NULL,
    amount_micro_usd    INTEGER NOT NULL,        -- Positive for earning, negative for return adjustment
    status              TEXT NOT NULL DEFAULT 'on_check',
    -- on_check | accrued | voided | returned | paid_out
    payout_cycle_id     INTEGER REFERENCES payout_cycles(id) ON DELETE SET NULL,
    created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_ledger_utc_status ON ledger_entries(utc_date, status);
CREATE INDEX idx_ledger_account_cycle ON ledger_entries(account_id, payout_cycle_id, status);

-- 7. Payout & return audit trail (tracks "since last payout" boundary for SOFTWARE_RETURN_NEEDED)
CREATE TABLE payout_cycles (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    kind                TEXT NOT NULL,           -- withdraw | return_deduction
    requested_micro_usd INTEGER NOT NULL DEFAULT 0,
    settled_micro_usd   INTEGER NOT NULL DEFAULT 0,
    status              TEXT NOT NULL DEFAULT 'recorded', -- precheck_ok | checking | return_needed | recorded
    risk_accounts_json  TEXT NOT NULL DEFAULT '[]',
    note                TEXT NOT NULL DEFAULT '',
    created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at        DATETIME
);

-- 8. Operational event logs (capped / rotated ring buffer in DB + pushed to SSE/WS)
CREATE TABLE event_logs (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    ts                  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    level               TEXT NOT NULL,           -- info | warn | error
    component           TEXT NOT NULL,           -- api | scheduler | account | ig_exec | ledger | web
    account_id          INTEGER,
    order_id            INTEGER,
    event_code          TEXT NOT NULL,
    message             TEXT NOT NULL,           -- Strictly sanitized (zero secrets)
    meta_json           TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX idx_event_logs_ts ON event_logs(ts DESC);
```

### UTC Freeze & Return Risk Formula (`internal/ledger`)
- Let `T_utc = time.Now().UTC().Format("2006-01-02")` and `Y_utc = time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")`.
- **Frozen Balance (`SOFTWARE_HOLD`)**: `SUM(amount_micro_usd)` where `status IN ('on_check', 'accrued')` AND `utc_date IN (T_utc, Y_utc)` AND `payout_cycle_id IS NULL`.
- **Withdrawable Estimate**: `SUM(amount_micro_usd)` where `status IN ('on_check', 'accrued')` AND `utc_date < Y_utc` AND `payout_cycle_id IS NULL` (minus `SOFTWARE_RETURN_NEEDED` exposure).
- **Return Risk Exposure (`SOFTWARE_RETURN_NEEDED`)**: For every account with `local_status IN ('banned', 'logged_out', 'checkpoint')` OR `pr_check_status == 'failed'` OR failed Pre-Withdraw Health Check, sum all unpaid earnings since last completed payout (`payout_cycle_id IS NULL`).
- **Pre-Withdraw Health Check**: Queries all distinct `account_id`s with unpaid earnings since last payout where `last_seen_alive_at < NOW() - 24h`, runs lightweight non-mutating profile/session liveness checks, and emits a clear Go/No-Go report before the operator clicks Withdraw on PR.SOCIAL.

---

## 6. Web Dashboard REST & Realtime API (`internal/web`)

All `/api/v1/*` dashboard endpoints require admin authentication (session cookie or `Authorization: Bearer <token>`), except `/api/v1/auth/login` and `/healthz`.

### 6.1 Auth & System Control
| Method | Endpoint | Purpose |
| --- | --- | --- |
| `POST` | `/api/v1/auth/login` | Admin login → sets `HttpOnly` session cookie |
| `POST` | `/api/v1/auth/logout` | Clear admin session |
| `GET` | `/api/v1/overview` | Live KPIs: worker status, active/healthy/quarantined accounts, rate-limit buckets, today/frozen/withdrawable USD, return risk USD, PR.SOCIAL Redis health |
| `POST` | `/api/v1/worker/start` | Start global fleet dispatcher & reporter |
| `POST` | `/api/v1/worker/stop` | Graceful pause (stops fetching new orders, flushes pending `/report`s cleanly) |
| `GET` | `/api/v1/settings` | Read live runtime config (delays, concurrency, limits, mode, masked API key status) |
| `PATCH` | `/api/v1/settings` | Live-update config parameters & encrypted PR.SOCIAL API key without restart |

### 6.2 Services Management
| Method | Endpoint | Purpose |
| --- | --- | --- |
| `GET` | `/api/v1/services` | List synced PR.SOCIAL services with open count, reward, cooldown, enabled flag |
| `POST` | `/api/v1/services/sync` | Force refresh from PR.SOCIAL `GET /services` |
| `PATCH` | `/api/v1/services/{service_id}` | Enable/disable a service (blocks enabling `software_allowed=0` services) |

### 6.3 Accounts, Cookies & Confirmation Exam
| Method | Endpoint | Purpose |
| --- | --- | --- |
| `GET` | `/api/v1/accounts` | Paginated list with filters (`status`, `confirm_state`, `search`), masked secret flags, pace caps, today earning |
| `POST` | `/api/v1/accounts` | Add single account (username, country, cookie JSON/string, proxy_id, age_days) |
| `POST` | `/api/v1/accounts/bulk-import` | Bulk import CSV/newline (`username\|cookie\|proxy\|country\|age_days`) with dry-run preview & validation |
| `PATCH` | `/api/v1/accounts/{id}` | Update proxy, cookies (re-encrypted), age_days, custom limits, or enabled toggle |
| `DELETE` | `/api/v1/accounts/{id}` | Safe delete (warns if account has post-payout earnings / return risk) |
| `POST` | `/api/v1/accounts/{id}/start` | Enable/resume single account worker |
| `POST` | `/api/v1/accounts/{id}/stop` | Pause single account worker |
| `POST` | `/api/v1/accounts/sync-prsocial` | Link/sync accounts with PR.SOCIAL (`/accounts/add`, `/accounts`, `/accounts/limits`, `/accounts/confirm`) |
| `POST` | `/api/v1/accounts/{id}/confirm-post` | Trigger IG confirmation exam via `GET /accounts/confirm?post=1` |
| `POST` | `/api/v1/accounts/{id}/health-check` | On-demand session/profile health probe |

### 6.4 Proxies Management
| Method | Endpoint | Purpose |
| --- | --- | --- |
| `GET` | `/api/v1/proxies` | List proxies with assigned account count, latency, status (credentials masked) |
| `POST` | `/api/v1/proxies` | Add single proxy (`host:port:user:pass` parser supported) |
| `POST` | `/api/v1/proxies/bulk-import` | Bulk import proxies + optional auto-assign sticky to unassigned accounts |
| `DELETE` | `/api/v1/proxies/{id}` | Remove proxy |
| `POST` | `/api/v1/proxies/check-all` | Run concurrent proxy connectivity/latency check |

### 6.5 Finance, Ledger & Pre-Withdraw Guard
| Method | Endpoint | Purpose |
| --- | --- | --- |
| `GET` | `/api/v1/ledger/summary` | Frozen (24–48h UTC), withdrawable, on_check, return-risk USD, and per-day UTC chart series (14d/30d) |
| `GET` | `/api/v1/ledger/accounts` | Per-account earning breakdown since last payout + alive/dead status + return liability |
| `POST` | `/api/v1/ledger/pre-withdraw-check` | Trigger automated Pre-Withdraw Health Check across all earning accounts since last payout |
| `POST` | `/api/v1/ledger/payouts` | Record a completed PR.SOCIAL payout or Dashboard → Return deduction (advances payout boundary) |

### 6.6 Assignments & Realtime Streaming
| Method | Endpoint | Purpose |
| --- | --- | --- |
| `GET` | `/api/v1/assignments` | Recent & active assignments with TTL countdown and state |
| `GET` | `/api/v1/logs` | Paginated historical operational logs with filter (`level`, `component`, `account_id`) |
| `GET` | `/api/v1/stream` | **SSE** (`text/event-stream`) pushing live logs, assignment transitions, KPI ticks, and account health alerts (auto-reconnect friendly, works cleanly over Cloudflare Tunnel) |

---

## 7. Phased Implementation Roadmap (Post-Review)

- **Phase 2 (Wave 1 — Core Foundation)**: SQLite WAL store + migrations, AES-256-GCM vault, config loader, `PlatformExecutor` interfaces, EventBus.
- **Phase 3 (Wave 2 — Protocol, Hygiene, Executor & Mock)**: PR.SOCIAL Worker API client + Mock Server + Account Lifecycle Manager + Instagram HTTP Executor + full `-race` test suite.
- **Phase 4 (Wave 3 — Ledger & Dashboard)**: UTC Ledger + Pre-Withdraw Guard + Mobile-First Dark Dashboard (REST + SSE + embedded UI).
- **Phase 5 (Wave 4 — Integration & Sandbox QA)**: End-to-end soak test against local Mock Server (simulating `flood`, `empty`, TTL timeout, checkpoint, dead account `return_needed`) before any live credential is touched.
