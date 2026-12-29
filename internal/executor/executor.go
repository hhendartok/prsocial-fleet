package executor

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"prsocial-fleet/internal/account"
)

type ActionType string

const (
	ActionLike   ActionType = "like"
	ActionFollow ActionType = "follow"
)

type ExecStatus string

const (
	ExecVerified         ExecStatus = "verified"          // Performed AND JSON state verified -> safe to /report
	ExecAlreadyDone      ExecStatus = "already_done"      // Already done -> /ignore (never false-report blindly)
	ExecTargetDead       ExecStatus = "target_dead"       // Deleted/404/private target -> /cancel
	ExecAccountChallenge ExecStatus = "account_challenge" // Checkpoint/challenge/login wall -> /ignore + quarantine
	ExecRateLimited      ExecStatus = "rate_limited"      // 429/action block -> /ignore + cooldown
	ExecTransientError   ExecStatus = "transient_error"   // Network/proxy timeout -> /ignore
	ExecUnsupported      ExecStatus = "unsupported"       // Unsupported action (e.g. IG comment) -> /ignore
)

// AccountRuntimeContext holds decrypted ephemeral credentials for one execution call.
type AccountRuntimeContext struct {
	AccountID       int64
	Platform        string
	Username        string
	PlatformID      string
	Cookies         *account.IGCookies
	IGWWWClaim      string
	ProxyURL        string
	TLSProfile      string
	UserAgent       string
	OnSessionUpdate func(ctx context.Context, updatedCookies *account.IGCookies, updatedWWWClaim string) error
}

type ExecRequest struct {
	OrderID   int64
	Platform  string
	Action    ActionType
	TargetURL string
	Account   AccountRuntimeContext
}

type ExecResult struct {
	Status        ExecStatus `json:"status"`
	TargetID      string     `json:"target_id,omitempty"`
	HTTPStatus    int        `json:"http_status"`
	LatencyMs     int64      `json:"latency_ms"`
	ErrorCode     string     `json:"error_code,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	VerifiedState bool       `json:"verified_state"`
}

type AccountHealthResult struct {
	Alive      bool   `json:"alive"`
	IsPrivate  bool   `json:"is_private"`
	PlatformID string `json:"platform_uid,omitempty"`
	Status     string `json:"status"` // alive | private_warning | checkpoint | challenge | logged_out | banned | error
	Warning    string `json:"warning,omitempty"`
	Error      string `json:"error,omitempty"`
	LatencyMs  int64  `json:"latency_ms"`
}

// PlatformExecutor is the modular plugin interface for Instagram, TikTok, X, Telegram, etc.
type PlatformExecutor interface {
	Platform() string
	SupportedActions() []ActionType
	Execute(ctx context.Context, req ExecRequest) ExecResult
	CheckAccountHealth(ctx context.Context, acct AccountRuntimeContext) AccountHealthResult
}

// Registry maps platform slugs to their PlatformExecutor implementation.
type Registry struct {
	mu        sync.RWMutex
	executors map[string]PlatformExecutor
}

func NewRegistry() *Registry {
	return &Registry{executors: make(map[string]PlatformExecutor)}
}

func (r *Registry) Register(exec PlatformExecutor) {
	r.mu.Lock()
	r.executors[strings.ToLower(exec.Platform())] = exec
	r.mu.Unlock()
}

func (r *Registry) Get(platform string) (PlatformExecutor, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ex, ok := r.executors[strings.ToLower(strings.TrimSpace(platform))]
	if !ok {
		return nil, fmt.Errorf("no executor registered for platform %q", platform)
	}
	return ex, nil
}
