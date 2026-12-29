package core

import "time"

// MicroUSDPerUSD converts USD to integer micro-USD (1 USD = 1,000,000 micro-USD).
const MicroUSDPerUSD int64 = 1_000_000

// RuntimeSettings holds hot-reloadable operational settings persisted in app_settings.
type RuntimeSettings struct {
	Mode                 string `json:"mode"`                    // mock | live
	WorkMode             string `json:"work_mode"`               // fleets | single
	PRSocialBaseURL      string `json:"prsocial_base_url"`       // live base URL
	HasAPIToken          bool   `json:"has_api_token"`           // never returns plaintext token
	APITokenMasked       string `json:"api_token_masked"`        // prsa_****1234
	WorkerEnabled        bool   `json:"worker_enabled"`          // global start/stop
	PollIntervalSec      int    `json:"poll_interval_sec"`       // loop poll interval
	MinActionDelaySec    int    `json:"min_action_delay_sec"`    // min jitter delay
	MaxActionDelaySec    int    `json:"max_action_delay_sec"`    // max jitter delay
	MaxConcurrency       int    `json:"max_concurrency"`         // legacy alias synced with worker_threads
	WorkerThreads        int    `json:"worker_threads"`          // 1-100 parallel worker goroutines
	HealthcheckThreads   int    `json:"healthcheck_threads"`     // parallel bulk test / pre-withdraw threads
	ReportFlushSize      int    `json:"report_flush_size"`       // micro-batch report flush threshold (<=500)
	ReportFlushSec       int    `json:"report_flush_sec"`        // micro-batch report flush interval (sec)
	BatchSize            int    `json:"batch_size"`              // getOrders count (<=200)
	LikeHourCap          int    `json:"like_hour_cap"`           // local cap/hr
	LikeDayCap           int    `json:"like_day_cap"`            // local cap/day
	FollowHourCap        int    `json:"follow_hour_cap"`         // local cap/hr
	FollowDayCap         int    `json:"follow_day_cap"`          // local cap/day
	WarmupDays           int    `json:"warmup_days"`             // default 7 days
	WarmupFactorPercent  int    `json:"warmup_factor_percent"`   // default 50%
	CooldownMinutes      int    `json:"cooldown_minutes"`        // feedback_required cooldown duration
	LikeVerifyMinutes    int    `json:"like_verify_minutes"`     // on_check -> accrued est window (min)
	FollowVerifyHours    int    `json:"follow_verify_hours"`     // on_check -> accrued est window (hr)
	AutoConfirmIG        bool   `json:"auto_confirm_ig"`         // auto run PENDING_CONFIRM exam
	GlobalPerSecLimit    int    `json:"global_per_sec_limit"`    // global actions/sec safety throttle
	ProxyTimeoutSec      int    `json:"proxy_timeout_sec"`       // proxy dial/check timeout (sec)
	DefaultProxyScheme   string `json:"default_proxy_scheme"`    // http | https | socks5
	ProxyFailThreshold   int    `json:"proxy_fail_threshold"`    // consecutive failures before dead
	TelegramChatID       string `json:"telegram_chat_id"`        // optional alert chat ID
	HasTelegramToken     bool   `json:"has_telegram_token"`      // write-only masked flag
}

func DefaultRuntimeSettings(cfg *BootstrapConfig) RuntimeSettings {
	mode := "mock"
	minDelay := 18
	maxConc := 10
	batch := 50
	baseURL := "https://api.pr.social/api/v1"
	autoStart := false
	if cfg != nil {
		if cfg.InitialWorkerMode == "live" || cfg.InitialWorkerMode == "mock" {
			mode = cfg.InitialWorkerMode
		}
		if cfg.InitialMinDelaySec > 0 {
			minDelay = cfg.InitialMinDelaySec
		}
		if cfg.InitialMaxConcurrency > 0 {
			maxConc = cfg.InitialMaxConcurrency
		}
		if cfg.InitialBatchSize > 0 {
			batch = cfg.InitialBatchSize
		}
		if cfg.InitialPRSocialURL != "" {
			baseURL = cfg.InitialPRSocialURL
		}
		autoStart = cfg.InitialAutoStart
	}
	return RuntimeSettings{
		Mode:                mode,
		WorkMode:            "fleets",
		PRSocialBaseURL:     baseURL,
		WorkerEnabled:       autoStart,
		PollIntervalSec:     10,
		MinActionDelaySec:   minDelay,
		MaxActionDelaySec:   minDelay + 12,
		MaxConcurrency:      maxConc,
		WorkerThreads:       maxConc,
		HealthcheckThreads:  15,
		ReportFlushSize:     25,
		ReportFlushSec:      4,
		BatchSize:           batch,
		LikeHourCap:         12,
		LikeDayCap:          60,
		FollowHourCap:       6,
		FollowDayCap:        30,
		WarmupDays:          7,
		WarmupFactorPercent: 50,
		CooldownMinutes:     15,
		LikeVerifyMinutes:   15,
		FollowVerifyHours:   4,
		AutoConfirmIG:       true,
		GlobalPerSecLimit:   10,
		ProxyTimeoutSec:     10,
		DefaultProxyScheme:  "http",
		ProxyFailThreshold:  3,
	}
}

type Proxy struct {
	ID            int64      `json:"id"`
	Label         string     `json:"label"`
	Scheme        string     `json:"scheme"`
	Host          string     `json:"host"`
	Port          int        `json:"port"`
	Country       string     `json:"country"`
	AuthEnc       []byte     `json:"-"`
	HasAuth       bool       `json:"has_auth"`
	KeyVersion    int        `json:"key_version"`
	MaxAccounts   int        `json:"max_accounts"`
	AssignedCount int        `json:"assigned_count"`
	Status        string     `json:"status"` // active | degraded | dead | disabled
	FailStreak    int        `json:"fail_streak"`
	LastCheckAt   *time.Time `json:"last_check_at"`
	LastLatencyMs int64      `json:"last_latency_ms"`
	LastExitIP    string     `json:"last_exit_ip"`
	LastError     string     `json:"last_error"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type ProxyAuth struct {
	User string `json:"user"`
	Pass string `json:"pass"`
}

type Account struct {
	ID                  int64      `json:"id"`
	Platform            string     `json:"platform"`
	Username            string     `json:"username"`
	PlatformUID         string     `json:"platform_uid"`
	Country             string     `json:"country"`
	ProxyID             *int64     `json:"proxy_id"`
	ProxyLabel          string     `json:"proxy_label,omitempty"`
	ProxyScheme         string     `json:"proxy_scheme,omitempty"`
	ProxyExitIP         string     `json:"proxy_exit_ip,omitempty"`
	ProxyLatencyMs      int64      `json:"proxy_latency_ms,omitempty"`
	CookiesEnc          []byte     `json:"-"`
	HasCookies          bool       `json:"has_cookies"`
	KeyVersion          int        `json:"key_version"`
	TLSProfile          string     `json:"tls_profile"`
	UserAgent           string     `json:"user_agent"`
	IGWWWClaim          string     `json:"ig_www_claim"`
	AccountAgeDays      int        `json:"account_age_days"`
	IsPrivate           bool       `json:"is_private"`
	Enabled             bool       `json:"enabled"`
	LocalStatus         string     `json:"local_status"`
	// LocalStatus: PENDING_CONFIRM | WARMING | idle | working | cooldown | checkpoint | challenge | logged_out | banned | disabled
	PRAccountID         int64      `json:"pr_account_id"`
	PRLinkStatus        string     `json:"pr_link_status"`   // unlinked | active | banned
	PRCheckStatus       string     `json:"pr_check_status"`  // none | pending | passed | failed | skipped
	PRCheckReason       string     `json:"pr_check_reason"`
	IGConfirmState      string     `json:"ig_confirm_state"` // none | waiting | checking | failed | confirmed
	IGConfirmHow        string     `json:"ig_confirm_how"`
	IGConfirmPostURL    string     `json:"ig_confirm_post_url"`
	IGConfirmUntil      *time.Time `json:"ig_confirm_until"`
	IGWarmup            bool       `json:"ig_warmup"`
	LikeHourUsed        int        `json:"like_hour_used"`
	LikeHourCap         int        `json:"like_hour_cap"`
	LikeDayUsed         int        `json:"like_day_used"`
	LikeDayCap          int        `json:"like_day_cap"`
	FollowHourUsed      int        `json:"follow_hour_used"`
	FollowHourCap       int        `json:"follow_hour_cap"`
	FollowDayUsed       int        `json:"follow_day_used"`
	FollowDayCap        int        `json:"follow_day_cap"`
	LikeCooldownUntil   *time.Time `json:"like_cooldown_until"`
	FollowCooldownUntil *time.Time `json:"follow_cooldown_until"`
	RestUntil           *time.Time `json:"rest_until"`
	LastActionAt        *time.Time `json:"last_action_at"`
	LastHealthCheckAt   *time.Time `json:"last_health_check_at"`
	LastSeenAliveAt     *time.Time `json:"last_seen_alive_at"`
	UnseenStreak        int        `json:"unseen_streak"`
	LastError           string     `json:"last_error"`
	TotalTasks          int        `json:"total_tasks"`
	SuccessTasks        int        `json:"success_tasks"`
	EarnedMicroUSD      int64      `json:"earned_micro_usd"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

type Service struct {
	ServiceID          int64      `json:"service_id"`
	Platform           string     `json:"platform"`
	Action             string     `json:"action"`
	Name               string     `json:"name"`
	RewardMicroUSD     int64      `json:"reward_micro_usd"`
	Available          int        `json:"available"`
	RecommendedDelay   int        `json:"recommended_delay"`
	Enabled            bool       `json:"enabled"`
	SoftwareAllowed    bool       `json:"software_allowed"`
	EmptyCooldownUntil *time.Time `json:"empty_cooldown_until"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

type Assignment struct {
	ID               int64      `json:"id"`
	OrderID          int64      `json:"order_id"`
	ServiceID        int64      `json:"service_id"`
	AccountID        int64      `json:"account_id"`
	AccountUsername  string     `json:"account_username,omitempty"`
	Platform         string     `json:"platform"`
	Action           string     `json:"action"`
	TargetURL        string     `json:"target_url"`
	TargetResolvedID string     `json:"target_resolved_id"`
	RewardMicroUSD   int64      `json:"reward_micro_usd"`
	Mode             string     `json:"mode"` // batch | single | confirm_post
	State            string     `json:"state"`
	// assigned | executing | verified_pending_report | reported_on_check | settled | ignored | canceled | expired | report_failed
	IssuedAt       time.Time  `json:"issued_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	ExecutedAt     *time.Time `json:"executed_at"`
	ReportedAt     *time.Time `json:"reported_at"`
	ReportAttempts int        `json:"report_attempts"`
	LastError      string     `json:"last_error"`
}

type LedgerEntry struct {
	ID             int64     `json:"id"`
	AssignmentID   *int64    `json:"assignment_id"`
	AccountID      int64     `json:"account_id"`
	UTCDate        string    `json:"utc_date"`
	Platform       string    `json:"platform"`
	Action         string    `json:"action"`
	AmountMicroUSD int64     `json:"amount_micro_usd"`
	Status         string    `json:"status"` // on_check | accrued | voided | returned | paid_out
	PayoutCycleID  *int64    `json:"payout_cycle_id"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type PayoutCycle struct {
	ID                int64      `json:"id"`
	Kind              string     `json:"kind"` // withdraw | return_deduction
	RequestedMicroUSD int64      `json:"requested_micro_usd"`
	SettledMicroUSD   int64      `json:"settled_micro_usd"`
	Status            string     `json:"status"`
	RiskAccountsJSON  string     `json:"risk_accounts_json"`
	Note              string     `json:"note"`
	CreatedAt         time.Time  `json:"created_at"`
	CompletedAt       *time.Time `json:"completed_at"`
}

type EventLog struct {
	ID        int64     `json:"id"`
	TS        time.Time `json:"ts"`
	Level     string    `json:"level"`
	Component string    `json:"component"`
	AccountID *int64    `json:"account_id,omitempty"`
	OrderID   *int64    `json:"order_id,omitempty"`
	EventCode string    `json:"event_code"`
	Message   string    `json:"message"`
	MetaJSON  string    `json:"meta_json"`
}

// HourlyTelemetryPoint aggregates 1-hour UTC bucket stats for the 24h command-center chart.
type HourlyTelemetryPoint struct {
	HourUTC        string `json:"hour_utc"` // "2006-01-02 15:00"
	Label          string `json:"label"`    // "15:00"
	LikesOK        int    `json:"likes_ok"`
	FollowsOK      int    `json:"follows_ok"`
	Failed         int    `json:"failed"`
	RateLimited    int    `json:"rate_limited"`
	EarnedMicroUSD int64  `json:"earned_micro_usd"`
}

// AlertItem represents a recent incident surfaced in the Command Center alerts feed.
type AlertItem struct {
	ID        int64     `json:"id"`
	TS        time.Time `json:"ts"`
	Severity  string    `json:"severity"` // CRITICAL | WARN | INFO
	Component string    `json:"component"`
	EventCode string    `json:"event_code"`
	AccountID *int64    `json:"account_id,omitempty"`
	Message   string    `json:"message"`
}
