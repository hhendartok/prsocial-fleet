# PR.SOCIAL Official Worker API v1 Specification

> **Source audited**: `https://api.pr.social/docs/worker` (audited 2026-12-18; live probe verified on `GET /api/v1/health` → `{"ok":true,"service":"PR.SOCIAL Worker API","version":"2.1.0","redis":true}`).
> **Note on sibling docs**: `https://api.pr.social/docs` is the **Partner API v2** (SMM panel buyer API: `services`, `add`, `status`, `balance`) — NOT the Worker API. All worker automation MUST use Worker API v1 documented below.

---

## 1. Base URL, Transport & Authentication

- **Base URL**: `https://api.pr.social/api/v1`
- **Currency**: USD (floating point in JSON; store internally as integer micro-USD / scaled integers or exact decimals in ledger to avoid float drift).
- **Forward Compatibility**: PR.SOCIAL may add new JSON response fields at any time. Clients MUST parse tolerantly (do NOT use `DisallowUnknownFields()`). Breaking changes ship only under `/api/v2`.
- **Authentication**:
  - Every endpoint **except** `GET /api/v1/health` requires the query parameter `api_token=prsa_...`.
  - API keys are issued manually by PR.SOCIAL Support (no self-service key generation) and viewed in the Developer area (`https://pr.social/worker/key`).
  - Keep tokens strictly server-side (never in client JS, URLs logged in plaintext, or git).
  - Optional Market header: `X-PR-Program: <code>/<version>` (e.g. `fleetbox/1.3.0`) — only for paid software distributed via PR.SOCIAL Market; omit for private/internal fleet deployments.
- **HTTP Status vs Business Errors**:
  - **CRITICAL**: All business errors return **HTTP 200** with `{"error": "<code>", ...}` (often with extra fields such as `retry_after`, `max`, `limit`, `confirm`, `platforms`). ALWAYS inspect the `error` field before checking payload fields!
  - **Non-200 Transport Errors**:
    - `HTTP 400`: `{"error": "bad_json"}` — malformed JSON body or missing `Content-Type: application/json`.
    - `HTTP 404`: `{"error": "not_found"}` — unknown endpoint path.
    - `HTTP 429`: IP-level flood with `{"error": "...", "retry_after": N}` AND `Retry-After` header. Wait `N` seconds before retrying.
    - `HTTP 500`: `{"error": "server_error"}` — unexpected crash on PR.SOCIAL side (note: `server_error` can also appear in HTTP 200; safe to retry after 30–60s backoff).

---

## 2. Operating Modes (Shared Order Pool)

| Mode | Endpoints | Use Case |
| --- | --- | --- |
| **Batch / Fleets (Recommended)** | `POST /getOrders` + `POST /report` (+ `GET /ignore`, `GET /cancel` per assignment) | Fleet operations. Pulls up to **200** orders per call across free eligible accounts (server selects least-recently-worked accounts), settles up to **500** completions per `/report`. |
| **Single (Classic)** | `GET /getOrder` + `GET /check` (+ `GET /ignore`, `GET /cancel`) | Targeted single-account execution (ideal for Instagram confirmation exam or per-account debugging). |

> **Important**: Worker API v1 has **NO `/balance`, `/status`, or `/withdraw` endpoint**. Earnings settle directly to the PR.SOCIAL user balance (instantly for non-Instagram platforms; after verification for Instagram `status: "on_check"`). Withdrawals and `SOFTWARE_RETURN_NEEDED` returns are executed via the PR.SOCIAL web dashboard (`https://pr.social/worker`).

---

## 3. Rate Limits, Quotas & Pacing Discipline

| Limit | Default | Behavior on Exceed |
| --- | --- | --- |
| Requests per key (per minute) | **60 / min** | `{"error":"flood","retry_after":N}` |
| Requests per key (daily) | **50,000 / day** | `flood` with `retry_after` = seconds remaining until `00:00 UTC` |
| Task completions per key (daily) | **25,000 / day** | `flood` (`retry_after: 60` on `/getOrder`, `retry_after: 3600` on `/getOrders`) |
| Linked active accounts per key | **500** (note: `/accounts/add` response doc also notes default `100`; per-key configurable via Support) | Per-username entry in `limit_reached` on `/accounts/add` |
| Usernames per `/accounts/add` or `/accounts/unlink` | **1,000** | `{"error":"too_many_accounts"}` |
| Orders per `/getOrders` call | **200** | Silently capped at 200 |
| Items per `/report` call | **500** | `{"error":"too_many_reports"}` |
| Requests per IP (all keys) | >= key rate | `HTTP 429` + `{"error":"...","retry_after":N}` + `Retry-After` header |

### Two Independent Rate-Limit Buckets
Calls that **finish or release** work (`/check`, `/report`, `/ignore`, `/cancel`) are counted in a **separate 60 req/min bucket** from work-fetching/management calls (`/services`, `/getOrder`, `/getOrders`, `/accounts/*`). Polling for orders can never starve completion reports.

### Core Pacing Rules
1. **Assignment TTL = 600 seconds (10 minutes)**: Every issued assignment (`order_id + account`) expires after 600s. Report or release (`/ignore` / `/cancel`) before TTL expires, otherwise reporting returns `order_not_taken`.
2. **Global One-Assignment Lock**: An account can hold **only 1 active assignment at a time globally across all API keys**. Calling `/getOrder` for a busy account returns `flood` with remaining TTL; `/getOrders` automatically skips busy accounts.
3. **Cooldown After `empty` (60s per `service_id`)**:
   - `POST /getOrders` returning `{"error":"empty","retry_after":60}` triggers a **60s whole-key cooldown** on that `service_id`. Polling earlier returns `flood` with remaining wait. Other `service_id`s are unaffected.
   - `GET /getOrder` returning `empty` triggers a per-account 60s cooldown if open orders exist that this account cannot take (already done, wrong country, ignored/canceled in last 24h), OR a whole-key 60s cooldown if zero open orders exist for that service.
4. **Action Delay**: `delay` from `GET /services` (typically `15` seconds) is the recommended minimum pause between actions on one account.

---

## 4. Identity Normalization & Account Quality Checks

### Username Normalization
- Accepted formats: `Some_User`, `@Some_User`, `https://www.tiktok.com/@Some_User` (last path segment).
- General rule: lowercase, strip leading `@`, allowed `a-z 0-9 . _ -`, must start with `[a-z0-9]`, max 100 chars.
- **Instagram rule**: `a-z 0-9 . _`, max **30 characters** (no hyphens).
- Invalid usernames fail with `invalid` (bulk) or `account_identity_invalid` (single).
- Global uniqueness: 1 normalized username = 1 account globally across all operators (`taken` if active/banned under another key).

### Account Quality Gate (`check_mode`)
- When `check_mode == 1` on the API key, newly linked accounts enter automatic quality checks; orders are only issued to accounts with `check_status` = `passed` or `skipped`.
- When `check_mode == 0`, only `failed` accounts are excluded.
- **Re-queueing checks**: Re-POSTing usernames to `/accounts/add` re-queues checks for any `none` or `pending` accounts (`already_yours` + `check_queued`).

| `check_status` | Meaning | Eligible (`check_mode=1`) |
| --- | --- | --- |
| `none` | Never checked | No |
| `pending` | Queued for checker | No |
| `passed` | Exists & passes quality thresholds | Yes |
| `failed` | Missing, suspended, or below quality bar (excluded even if `check_mode=0`) | No |
| `skipped` | Platform has no auto-checker (e.g. Facebook, Telegram) | Yes |

`check_reason` values: `account_not_found`, `account_suspended`, `quality:<ids>` (followers, posts, avatar, privacy...), `admin_force_approve`, `platform_not_checkable`.

---

## 5. Instagram-Specific Protocol & Payout Rules (CRITICAL FOR MVP)

### 5.1 Supported Actions
- **ONLY `like` and `follow` are supported for Instagram software workers.**
- **Comments, shares, and other uncheckable actions are NOT given to software** — requesting them returns `{"error": "service_not_for_software"}`.

### 5.2 Account Ownership & Visibility Constraints
- Account MUST be **public** (private accounts cannot be verified and receive no tasks until set public and re-added).
- Tracked by **Instagram numeric user ID** — renaming a username does NOT bypass ownership or history.
- An account linked by a human user on the PR.SOCIAL website cannot be linked to an API key (returned in `on_site`).
- An account confirmed under another API key stays locked (`taken`) until unlinked; unconfirmed names are held at most 24 hours.

### 5.3 Confirmation Exam ("Confirm by a Like")
A new Instagram account receives **NO follows and NO likes beyond its first** until confirmed.
1. Take a normal like order (`how: "like_task"`) OR call `GET /api/v1/accounts/confirm?post=1` (`how: "post"`) when no like orders are available.
2. Execute the like genuinely (before `until` if `how: "post"`).
3. While PR.SOCIAL checks the first like (`state: "checking"`), the account receives no other tasks; poll after `retry_after` (60s).
4. If seen → `state: "confirmed"` (and if via `like_task`, the task is paid). Account unlocks all Instagram services.
5. If not seen → `state: "failed"`, retry after `retry_after`.

| `state` | Meaning | Required Action |
| --- | --- | --- |
| `none` | Not confirmed yet | Take a like task (`like_task`) or request `GET /accounts/confirm?post=1` |
| `waiting` | Assigned PR.SOCIAL post (`post_url`, `until`) | Like `post_url` before `until` |
| `checking` | First like under verification | Wait `retry_after` (60s) and re-check |
| `failed` | Last exam like not seen | Retry after `retry_after` |
| `confirmed` | Verified (`confirmed_at` set) | Ready for full like + follow workload |

### 5.4 Deferred Verification (`status: "on_check"`)
- Reporting an Instagram like or follow returns `{"ok": true, "reward": ..., "status": "on_check"}`.
- The order slot stays reserved; PR.SOCIAL verifies the action asynchronously (**minutes** for likes, **a few hours** for follows).
- **Seen** → reward credited to balance.
- **Not seen** → unpaid, slot returns to order pool. Repeated consecutive unseen actions trigger `account_paused` (automatic rest window).
- **High-volume post exemption**: If a post receives too many likes for the checker to observe all of them, the task closes unpaid *without* penalizing the account.
- **Anti-undo invariant**: Keep every like and follow permanently. Never unfollow or unlike.
- Posts get capped software likes/minute so verification can observe each action; an account is never assigned the same post/profile twice across orders.

### 5.5 Server-Enforced Per-Account Pacing & Warmup
- PR.SOCIAL enforces per-account pace (seconds between actions), hourly cap, and daily cap — with **HALF caps during the first week (`warmup`)**.
- Exceeding limits returns `account_limit` (`limit: "pace" | "hour" | "day"`, `retry_after`) or `account_paused` (`retry_after`). In `POST /getOrders`, held-back accounts appear in `skipped: [{account, error, limit, retry_after}]`.
- **Best Practice**: Query `GET /api/v1/accounts/limits` proactively to schedule only eligible accounts instead of blindly hammering `/getOrder(s)`.

### 5.6 Payout Freeze, Pre-Withdraw Checks & Unlinking Liability
An Instagram account that gets banned or deleted removes its likes and follows; therefore earnings since the last payout remain contingent on account survival:

1. **`SOFTWARE_HOLD` (24–48h UTC Freeze)**:
   - Earnings accrued **today (UTC)** and **yesterday (UTC)** remain on balance but **cannot be withdrawn**.
   - Earnings of day `D` (UTC) become withdrawable at `00:00:00 UTC` on day `D + 2` (i.e. once the next UTC day ends → 24h to 48h lock depending on time of day).
   - Error returns the currently withdrawable amount alongside `SOFTWARE_HOLD`.
   - **Critical Risk**: An API key blocked for bad work forfeits all frozen earnings.
2. **`SOFTWARE_CHECKING`**:
   - Upon payout request, PR.SOCIAL inspects every Instagram account that earned since the last payout.
   - Accounts observed working by PR.SOCIAL's checker within the last 24h are considered alive; all others are queued for a live check first → payout request responds `SOFTWARE_CHECKING` (retry in a few minutes).
3. **`SOFTWARE_RETURN_NEEDED`**:
   - If any earning account since the last payout is dead/banned/deleted, payout fails with `SOFTWARE_RETURN_NEEDED` listing the dead accounts and total sum earned since the last payout.
   - Operator must execute **Dashboard → Return** in the Developer area: deducts that sum from balance, unlinks dead accounts, and unlocks payout.
4. **Unlinking Rules (`POST /accounts/unlink`)**:
   - Alive accounts OR accounts with `$0` earned since last payout unlink immediately (`unlinked`).
   - Accounts not recently checked return in `checking` (retry in a few minutes).
   - Dead accounts with post-payout earnings return in `return_needed: [{username, sum}]` and can only be unlinked via Dashboard → Return.

---

## 6. Complete Endpoint Reference

### 6.1 `GET /api/v1/health` (No Auth)
Liveness & Redis order-engine probe.
```json
// Response (200)
{ "ok": true, "service": "PR.SOCIAL Worker API", "version": "2.1.0", "redis": true }
```
If `redis == false`, all order endpoints return `{"error": "service_unavailable"}`.

---

### 6.2 `GET /api/v1/services`
Query: `api_token` (required).
> **Quirk**: Returns `{"services":[...]}` **without** an `"ok"` field.
```json
// Response (200)
{
  "services": [
    {
      "service_id": 12,
      "name": "TikTok Followers",
      "platform": "tiktok",
      "action": "follow",
      "reward": 0.001,
      "available": 8,
      "delay": 15
    }
  ]
}
```
Note: `reward` is a reference rate; exact payout per order is fixed at assignment time (orders in a service come from multiple buyers at different rates, dispatched FIFO oldest-first).

---

### 6.3 `POST /api/v1/accounts/add`
Query: `api_token` (required). Body (`application/json`):
```json
{
  "platform": "instagram",
  "usernames": [
    "user_one",
    "@user_two",
    {"username": "user_three", "country": "US"}
  ]
}
```
- `usernames`: 1–1,000 items (strings or `{"username": "...", "country": "ISO-2"}`).
```json
// Response (200)
{
  "ok": true,
  "platform": "instagram",
  "max_accounts": 500,
  "check_mode": 1,
  "check_queued": 3,
  "added": 2,
  "reactivated": 1,
  "already_yours": 0,
  "taken": ["someone_elses_acc"],
  "invalid": ["***bad***"],
  "limit_reached": [],
  "on_site": ["human_linked_acc"],
  "confirm": [{"username": "user_one", "state": "none", "how": "like_task"}],
  "total_active": 54
}
```
Errors: `platform_invalid`, `platform_not_allowed`, `usernames_required`, `too_many_accounts`.

---

### 6.4 `GET /api/v1/accounts/confirm` (Instagram Only)
Query:
- `api_token` (required)
- `usernames` (optional, comma-separated, max 500; omitted → all unconfirmed IG accounts up to 500)
- `post` (optional, `"1"` → assign PR.SOCIAL's own post for unconfirmed accounts not currently waiting)
- `fresh` (optional, `"1"` with `post=1` → issue fresh window for waiting accounts too)
```json
// Response (200)
{
  "required": true,
  "accounts": [
    {
      "username": "ig_worker_01",
      "state": "waiting",
      "how": "post",
      "retry_after": 60,
      "post_url": "https://www.instagram.com/p/...",
      "until": "2026-12-18 21:00:00",
      "confirmed_at": null
    }
  ],
  "not_linked": []
}
```
Errors: `platform_not_allowed`, `confirm_unavailable`.

---

### 6.5 `GET /api/v1/accounts/limits` (Instagram Only)
Query:
- `api_token` (required)
- `usernames` (optional, comma-separated, max 500)
- `page` (optional int `1, 2, ...`, used when `usernames` omitted; response has `more: true` if more pages exist)
```json
// Response (200)
{
  "limited": true,
  "more": false,
  "accounts": [
    {
      "username": "ig_worker_01",
      "warmup": true,
      "rest_until": null,
      "like":   { "hour": {"used": 3, "cap": 10}, "day": {"used": 12, "cap": 40}, "wait": 0,  "limit": null },
      "follow": { "hour": {"used": 5, "cap": 5},  "day": {"used": 10, "cap": 20}, "wait": 840, "limit": "hour" }
    }
  ],
  "not_linked": []
}
```
`limit` values: `null | "pace" | "hour" | "day" | "rest"`. `wait`: seconds (`0` = ready now).
Errors: `platform_not_allowed`.

---

### 6.6 `GET /api/v1/accounts`
Query: `api_token` (required), `platform` (optional), `status` (`active` | `unlinked` | `banned`, default active), `page` (default 1), `limit` (default 100, max 500).
```json
// Response (200)
{
  "ok": true,
  "total": 54,
  "page": 1,
  "limit": 100,
  "accounts": [
    {
      "id": 311,
      "platform": "instagram",
      "username": "user_one",
      "status": "active",
      "check_status": "passed",
      "check_reason": null,
      "checked_at": "2026-07-10 08:12:44",
      "followers": 120,
      "posts": 14,
      "tasks_completed": 87,
      "last_task_at": "2026-07-14 02:11:09",
      "linked_at": "2026-06-30 19:04:12"
    }
  ]
}
```

---

### 6.7 `POST /api/v1/accounts/unlink`
Query: `api_token` (required). Body: `{"platform": "instagram", "usernames": ["user_one", "user_two"]}` (1–1,000).
```json
// Response (200)
{
  "ok": true,
  "platform": "instagram",
  "unlinked": 1,
  "not_found": ["ghost_user"],
  "checking": ["unchecked_ig_user"],
  "return_needed": [{"username": "banned_ig_user", "sum": 0.42}]
}
```
Errors: `platform_invalid`, `usernames_required`, `too_many_accounts`.

---

### 6.8 `POST /api/v1/getOrders` (Batch / Fleets Mode)
Query: `api_token` (required). Body: `{"service_id": 12, "count": 50}` (`count`: 1–200, default 1).
Server picks free eligible accounts (least recently worked first), ensures no duplicate `(order_id, account)` history, creates 1 assignment per account for 600s TTL.
```json
// Response (200)
{
  "ok": true,
  "issued": 2,
  "ttl": 600,
  "service_id": 5,
  "platform": "instagram",
  "action": "like",
  "orders": [
    { "order_id": 217931, "url": "https://www.instagram.com/p/XYZ/", "account": "user_one", "reward": 0.001 },
    { "order_id": 217931, "url": "https://www.instagram.com/p/XYZ/", "account": "user_two", "reward": 0.001 }
  ],
  "skipped": [
    { "account": "user_three", "error": "account_limit", "limit": "hour", "retry_after": 420 }
  ]
}
```
Empty response: `{"error": "empty", "retry_after": 60}`.
Errors: `service_id_invalid`, `service_not_for_software`, `platform_not_allowed`, `account_not_linked`, `account_not_confirmed` (includes `not_confirmed`, `checking`), `account_check_pending`, `account_check_failed`, `flood`, `empty`, `service_unavailable`.

---

### 6.9 `POST /api/v1/report` (Batch / Fleets Mode, Idempotent)
Query: `api_token` (required). Body:
```json
{
  "reports": [
    { "order_id": 217931, "account": "user_one" },
    { "order_id": 218002, "account": "user_three" }
  ]
}
```
- 1–500 items per call.
- **Idempotent**: Re-reporting an already-settled pair returns `ok: true` without double-pay.
```json
// Response (200)
{
  "ok": true,
  "settled": 1,
  "results": [
    { "order_id": 217931, "account": "user_one", "ok": true, "reward": 0.001, "status": "on_check" },
    { "order_id": 218002, "account": "user_three", "error": "order_not_taken" }
  ]
}
```
Batch errors: `reports_required`, `too_many_reports`, `service_unavailable`.
Per-item errors: `invalid_item`, `order_not_taken`, `completion_not_registered`, `account_not_linked` (do not retry).

---

### 6.10 `GET /api/v1/getOrder` (Single Mode)
Query: `api_token`, `service_id`, `account_identity`.
```json
// Response (200)
{
  "response": {
    "id": 217931,
    "url": "https://www.instagram.com/p/XYZ/",
    "service_id": 5,
    "platform": "instagram",
    "action": "like",
    "reward": 0.001,
    "retry_after": 15
  }
}
```
Errors: `service_id_invalid`, `service_not_for_software`, `platform_not_allowed`, `account_identity_invalid`, `account_not_linked`, `account_not_confirmed` (carries `confirm: {state, how, retry_after, post_url, until}`), `account_check_pending`, `account_check_failed`, `account_limit`, `account_paused`, `flood`, `empty`, `service_unavailable`.

---

### 6.11 `GET /api/v1/check` (Single Mode, Idempotent)
Query: `api_token`, `order_id`, `account_identity`.
```json
// Response (200)
{ "ok": true, "reward": 0.001, "status": "on_check" }
```
Errors: `order_not_taken`, `completion_not_registered`, `account_not_linked`, `account_identity_invalid`, `service_unavailable`.

---

### 6.12 `GET /api/v1/ignore`
Query: `api_token`, `order_id`, `account_identity`.
Releases assignment immediately without penalty; hides order from that account for ~24h. Use when local account cannot/should not execute (session error, challenge, safety threshold).
```json
{ "ok": true }
```

---

### 6.13 `GET /api/v1/cancel`
Query: `api_token`, `order_id`, `account_identity`.
Releases assignment AND flags target URL as **broken/deleted/private**. Use **ONLY** when the target URL is confirmed unavailable/deleted/private (never for local proxy or account errors).
```json
{ "ok": true }
```

---

### 6.14 Website Traffic Subsystem (Reference Only — Out of Phase 1/MVP Scope)
Separate no-account order model (`GET /traffic/services`, `GET /traffic/orders`, `POST /traffic/take`, `POST /traffic/report`, `GET /traffic/taken`, `POST /traffic/release`). Visit services (`visit_15`, `visit_30`, `visit_60`) are excluded from `/services` and rejected by `/getOrders` with `service_id_invalid`.

---

## 7. Complete Error Reference Matrix

| Error Code | HTTP | Retryable? | Required Client Behavior |
| --- | --- | --- | --- |
| `api_token_invalid` | 200 | No | Halt polling immediately; surface critical alert in dashboard. |
| `service_unavailable` | 200 | Yes | Exponential backoff (15s → 60s); orders & balances are safe. |
| `flood` | 200 | Yes | Respect exact `retry_after` seconds before retrying that scope. |
| `empty` | 200 | Yes | Set `service_id` cooldown (`retry_after`, default 60s). Do NOT poll early. |
| `service_id_invalid` | 200 | Refresh | Refresh `GET /services`; disable unknown `service_id`. |
| `service_not_for_software` | 200 | No | Permanently blacklist `service_id` for software worker (e.g. IG comments/shares). |
| `platform_not_allowed` | 200 | No | Inspect `platforms` array; disable disallowed platform until operator updates key. |
| `platform_invalid` | 200 | No | Fix platform slug from `/services`. |
| `account_identity_invalid` | 200 | No | Fix username normalization before sending. |
| `account_not_linked` | 200 | Sync | Mark account unlinked/banned locally; do NOT retry `/report` or `/check`. |
| `account_check_pending` | 200 | Later | Poll `GET /accounts` periodically; exclude from active dispatch. |
| `account_check_failed` | 200 | No | Quarantine account locally; inspect `check_reason`. |
| `account_not_confirmed` | 200 | Route | Move account to IG confirmation workflow (`like_task` or `GET /accounts/confirm?post=1`). |
| `confirm_unavailable` | 200 | Later | Fallback to normal like task or wait before re-calling `confirm?post=1`. |
| `account_limit` | 200 | Later | Set local cooldown for `(account, action)` using `retry_after` & `limit` (`pace|hour|day`). |
| `account_paused` | 200 | Later | Account resting due to unseen actions; pause until `retry_after` and trigger session audit. |
| `order_not_taken` | 200 | No | Assignment expired (>600s TTL) or already settled/released; drop from report queue. |
| `completion_not_registered` | 200 | No | Order closed/canceled before report; drop assignment. |
| `usernames_required` / `too_many_accounts` | 200 | Split | Chunk `/accounts/add` & `/accounts/unlink` to <= 1,000 items. |
| `reports_required` / `too_many_reports` | 200 | Split | Chunk `/report` to <= 500 items. |
| `invalid_item` | 200 | No | Malformed report item (`order_id` or `account`); log bug & drop. |
| `server_error` | 200/500 | Yes | Retry with 30–60s backoff (safe for idempotent `/report` & `/check`). |
| `bad_json` | 400 | No | Fix JSON serialization & `Content-Type: application/json`. |
| `not_found` | 404 | No | Fix endpoint URL path. |
| *(IP flood)* | 429 | Yes | Pause ALL outbound PR.SOCIAL traffic for `max(retry_after, Retry-After)` seconds. |
