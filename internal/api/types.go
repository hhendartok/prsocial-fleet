package api

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	reGeneralUser = regexp.MustCompile(`^[a-z0-9][a-z0-9._\-]{0,99}$`)
	reIGUser      = regexp.MustCompile(`^[a-z0-9][a-z0-9._]{0,29}$`)
)

// NormalizeUsername follows PR.SOCIAL Identity Normalization rules.
func NormalizeUsername(platform, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty username")
	}
	if strings.HasPrefix(strings.ToLower(s), "http://") || strings.HasPrefix(strings.ToLower(s), "https://") {
		if u, err := url.Parse(s); err == nil {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(parts) > 0 {
				s = parts[len(parts)-1]
			}
		}
	}
	s = strings.TrimPrefix(s, "@")
	s = strings.ToLower(strings.TrimSpace(s))
	if strings.EqualFold(platform, "instagram") {
		if !reIGUser.MatchString(s) {
			return "", fmt.Errorf("invalid instagram username %q", raw)
		}
		return s, nil
	}
	if !reGeneralUser.MatchString(s) {
		return "", fmt.Errorf("invalid username %q", raw)
	}
	return s, nil
}

// USDToMicro converts float USD to integer micro-USD (1 USD = 1,000,000).
func USDToMicro(usd float64) int64 {
	return int64(math.Round(usd * 1_000_000))
}

// APIError captures both HTTP 200 business errors and non-200 transport errors.
type APIError struct {
	HTTPStatus   int          `json:"-"`
	Code         string       `json:"error"`
	RetryAfter   int          `json:"retry_after,omitempty"`
	Max          int          `json:"max,omitempty"`
	Limit        string       `json:"limit,omitempty"`
	Platforms    []string     `json:"platforms,omitempty"`
	NotConfirmed int          `json:"not_confirmed,omitempty"`
	Checking     int          `json:"checking,omitempty"`
	Confirm      *ConfirmInfo `json:"confirm,omitempty"`
}

func (e *APIError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("prsocial api error %q (http %d, retry_after=%ds)", e.Code, e.HTTPStatus, e.RetryAfter)
	}
	return fmt.Sprintf("prsocial api error %q (http %d)", e.Code, e.HTTPStatus)
}

func (e *APIError) HasCode(code string) bool {
	return e != nil && e.Code == code
}

// HealthResponse represents GET /api/v1/health.
type HealthResponse struct {
	OK      bool   `json:"ok"`
	Service string `json:"service"`
	Version string `json:"version"`
	Redis   bool   `json:"redis"`
}

// ServiceItem represents one entry in GET /api/v1/services.
type ServiceItem struct {
	ServiceID int64   `json:"service_id"`
	Name      string  `json:"name"`
	Platform  string  `json:"platform"`
	Action    string  `json:"action"`
	Reward    float64 `json:"reward"`
	Available int     `json:"available"`
	Delay     int     `json:"delay"`
}

// ServicesResponse represents GET /api/v1/services (NOTE: has no "ok" field).
type ServicesResponse struct {
	Error    string        `json:"error,omitempty"`
	Services []ServiceItem `json:"services"`
}

// AccountAddInput represents a username + optional country for POST /api/v1/accounts/add.
type AccountAddInput struct {
	Username string `json:"username"`
	Country  string `json:"country,omitempty"`
}

type ConfirmInfo struct {
	Username    string `json:"username,omitempty"`
	State       string `json:"state"` // none | waiting | checking | failed | confirmed
	How         string `json:"how"`   // like_task | post
	RetryAfter  int    `json:"retry_after,omitempty"`
	PostURL     string `json:"post_url,omitempty"`
	Until       string `json:"until,omitempty"`
	ConfirmedAt string `json:"confirmed_at,omitempty"`
}

type AddAccountsResponse struct {
	OK           bool          `json:"ok"`
	Platform     string        `json:"platform"`
	MaxAccounts  int           `json:"max_accounts"`
	CheckMode    int           `json:"check_mode"`
	CheckQueued  int           `json:"check_queued"`
	Added        int           `json:"added"`
	Reactivated  int           `json:"reactivated"`
	AlreadyYours int           `json:"already_yours"`
	Taken        []string      `json:"taken"`
	Invalid      []string      `json:"invalid"`
	LimitReached []string      `json:"limit_reached"`
	OnSite       []string      `json:"on_site"`
	Confirm      []ConfirmInfo `json:"confirm"`
	TotalActive  int           `json:"total_active"`
}

type ConfirmAccountsResponse struct {
	Required  bool          `json:"required"`
	Accounts  []ConfirmInfo `json:"accounts"`
	NotLinked []string      `json:"not_linked"`
}

type LimitCounter struct {
	Used int `json:"used"`
	Cap  int `json:"cap"`
}

type ActionLimit struct {
	Hour  LimitCounter `json:"hour"`
	Day   LimitCounter `json:"day"`
	Wait  int          `json:"wait"`
	Limit string       `json:"limit"` // "" | pace | hour | day | rest
}

type AccountLimitInfo struct {
	Username  string      `json:"username"`
	Warmup    bool        `json:"warmup"`
	RestUntil string      `json:"rest_until"`
	Like      ActionLimit `json:"like"`
	Follow    ActionLimit `json:"follow"`
}

type AccountLimitsResponse struct {
	Limited   bool               `json:"limited"`
	More      bool               `json:"more"`
	Accounts  []AccountLimitInfo `json:"accounts"`
	NotLinked []string           `json:"not_linked"`
}

type RemoteAccount struct {
	ID             int64  `json:"id"`
	Platform       string `json:"platform"`
	Username       string `json:"username"`
	Status         string `json:"status"`
	CheckStatus    string `json:"check_status"`
	CheckReason    string `json:"check_reason"`
	CheckedAt      string `json:"checked_at"`
	Followers      *int   `json:"followers"`
	Posts          *int   `json:"posts"`
	TasksCompleted int    `json:"tasks_completed"`
	LastTaskAt     string `json:"last_task_at"`
	LinkedAt       string `json:"linked_at"`
}

type ListAccountsResponse struct {
	OK       bool            `json:"ok"`
	Total    int             `json:"total"`
	Page     int             `json:"page"`
	Limit    int             `json:"limit"`
	Accounts []RemoteAccount `json:"accounts"`
}

type ReturnNeededItem struct {
	Username string  `json:"username"`
	Sum      float64 `json:"sum"`
}

type UnlinkAccountsResponse struct {
	OK           bool               `json:"ok"`
	Platform     string             `json:"platform"`
	Unlinked     int                `json:"unlinked"`
	NotFound     []string           `json:"not_found"`
	Checking     []string           `json:"checking"`
	ReturnNeeded []ReturnNeededItem `json:"return_needed"`
}

type BatchOrderItem struct {
	OrderID int64   `json:"order_id"`
	URL     string  `json:"url"`
	Account string  `json:"account"`
	Reward  float64 `json:"reward"`
}

type SkippedAccount struct {
	Account    string `json:"account"`
	Error      string `json:"error"`
	Limit      string `json:"limit"`
	RetryAfter int    `json:"retry_after"`
}

type GetOrdersResponse struct {
	OK        bool             `json:"ok"`
	Issued    int              `json:"issued"`
	TTL       int              `json:"ttl"`
	ServiceID int64            `json:"service_id"`
	Platform  string           `json:"platform"`
	Action    string           `json:"action"`
	Orders    []BatchOrderItem `json:"orders"`
	Skipped   []SkippedAccount `json:"skipped"`
}

type ReportItem struct {
	OrderID int64  `json:"order_id"`
	Account string `json:"account"`
}

type ReportResultItem struct {
	OrderID int64   `json:"order_id"`
	Account string  `json:"account"`
	OK      bool    `json:"ok"`
	Reward  float64 `json:"reward"`
	Status  string  `json:"status"` // "on_check" for IG
	Error   string  `json:"error"`
}

type ReportResponse struct {
	OK      bool               `json:"ok"`
	Settled int                `json:"settled"`
	Results []ReportResultItem `json:"results"`
}

type SingleOrderPayload struct {
	ID         int64   `json:"id"`
	URL        string  `json:"url"`
	ServiceID  int64   `json:"service_id"`
	Platform   string  `json:"platform"`
	Action     string  `json:"action"`
	Reward     float64 `json:"reward"`
	RetryAfter int     `json:"retry_after"`
}

type GetOrderResponse struct {
	Response *SingleOrderPayload `json:"response"`
}

type CheckResponse struct {
	OK     bool    `json:"ok"`
	Reward float64 `json:"reward"`
	Status string  `json:"status"`
}

type SimpleOKResponse struct {
	OK bool `json:"ok"`
}

// ParsePRTime parses PR.SOCIAL timestamps ("2006-01-02 15:04:05" or RFC3339).
func ParsePRTime(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			return &u
		}
	}
	return nil
}
