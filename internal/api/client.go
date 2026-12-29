package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"prsocial-fleet/internal/core"
)

// EndpointProvider supplies hot-reloaded BaseURL and API token (supports live MOCK <-> LIVE switch).
type EndpointProvider func() (baseURL string, apiToken string)

// Client implements PR.SOCIAL Official Worker API v1.
type Client struct {
	httpClient *http.Client
	provider   EndpointProvider
	guard      *RateGuard
}

func NewClient(provider EndpointProvider, guard *RateGuard) *Client {
	if guard == nil {
		guard = NewRateGuard(55)
	}
	return &Client{
		httpClient: &http.Client{Timeout: 25 * time.Second},
		provider:   provider,
		guard:      guard,
	}
}

func (c *Client) Guard() *RateGuard {
	return c.guard
}

func (c *Client) doJSON(ctx context.Context, bucket BucketKind, method, path string, query url.Values, body any, needAuth bool, out any) error {
	if err := c.guard.Wait(ctx, bucket); err != nil {
		return err
	}

	baseURL, token := c.provider()
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return errors.New("prsocial base url is empty")
	}

	q := url.Values{}
	for k, vals := range query {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if needAuth {
		if strings.TrimSpace(token) == "" {
			return &APIError{HTTPStatus: 200, Code: "api_token_invalid"}
		}
		q.Set("api_token", token)
	}

	fullURL := baseURL + path
	if encoded := q.Encode(); encoded != "" {
		fullURL += "?" + encoded
	}

	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		reqBody = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
	if err != nil {
		return fmt.Errorf("build request: %s", core.Sanitize(err.Error()))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("http %s %s: %s", method, path, core.Sanitize(err.Error()))
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read response %s: %w", path, err)
	}

	// Parse possible APIError first (HTTP 200 business errors AND HTTP 4xx/5xx transport errors).
	var apiErr APIError
	_ = json.Unmarshal(raw, &apiErr)
	apiErr.HTTPStatus = resp.StatusCode

	if resp.StatusCode == http.StatusTooManyRequests {
		ra := apiErr.RetryAfter
		if hdr := strings.TrimSpace(resp.Header.Get("Retry-After")); hdr != "" {
			if n, convErr := strconv.Atoi(hdr); convErr == nil && n > ra {
				ra = n
			}
		}
		if ra <= 0 {
			ra = 10
		}
		apiErr.RetryAfter = ra
		if apiErr.Code == "" {
			apiErr.Code = "ip_flood"
		}
		c.guard.TriggerGlobal429(ra)
		return &apiErr
	}

	if apiErr.Code != "" {
		if apiErr.Code == "flood" && apiErr.RetryAfter > 0 {
			c.guard.TriggerBucketFlood(bucket, apiErr.RetryAfter)
		}
		return &apiErr
	}

	if resp.StatusCode != http.StatusOK {
		code := "server_error"
		if resp.StatusCode == http.StatusBadRequest {
			code = "bad_json"
		} else if resp.StatusCode == http.StatusNotFound {
			code = "not_found"
		}
		return &APIError{HTTPStatus: resp.StatusCode, Code: code}
	}

	if out != nil && len(raw) > 0 {
		// Tolerant JSON parsing (forward compatibility: ignore unknown fields).
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode %s response: %w", path, err)
		}
	}
	return nil
}

// Health calls GET /api/v1/health (no authentication).
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var out HealthResponse
	if err := c.doJSON(ctx, BucketWork, http.MethodGet, "/health", nil, nil, false, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Services calls GET /api/v1/services (NOTE: response has no "ok" field).
func (c *Client) Services(ctx context.Context) ([]ServiceItem, error) {
	var out ServicesResponse
	if err := c.doJSON(ctx, BucketWork, http.MethodGet, "/services", nil, nil, true, &out); err != nil {
		return nil, err
	}
	return out.Services, nil
}

// AddAccounts calls POST /api/v1/accounts/add, auto-chunking into batches of <= 1,000 usernames.
func (c *Client) AddAccounts(ctx context.Context, platform string, items []AccountAddInput) (*AddAccountsResponse, error) {
	if len(items) == 0 {
		return &AddAccountsResponse{OK: true, Platform: platform}, nil
	}
	merged := &AddAccountsResponse{OK: true, Platform: platform}
	const chunkSize = 1000
	for start := 0; start < len(items); start += chunkSize {
		end := start + chunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]
		payloadUsers := make([]any, 0, len(chunk))
		for _, it := range chunk {
			if strings.TrimSpace(it.Country) != "" {
				payloadUsers = append(payloadUsers, AccountAddInput{Username: it.Username, Country: strings.ToUpper(strings.TrimSpace(it.Country))})
			} else {
				payloadUsers = append(payloadUsers, it.Username)
			}
		}
		var res AddAccountsResponse
		body := map[string]any{"platform": platform, "usernames": payloadUsers}
		if err := c.doJSON(ctx, BucketWork, http.MethodPost, "/accounts/add", nil, body, true, &res); err != nil {
			return nil, err
		}
		merged.MaxAccounts = res.MaxAccounts
		merged.CheckMode = res.CheckMode
		merged.CheckQueued += res.CheckQueued
		merged.Added += res.Added
		merged.Reactivated += res.Reactivated
		merged.AlreadyYours += res.AlreadyYours
		merged.Taken = append(merged.Taken, res.Taken...)
		merged.Invalid = append(merged.Invalid, res.Invalid...)
		merged.LimitReached = append(merged.LimitReached, res.LimitReached...)
		merged.OnSite = append(merged.OnSite, res.OnSite...)
		merged.Confirm = append(merged.Confirm, res.Confirm...)
		merged.TotalActive = res.TotalActive
	}
	return merged, nil
}

// ConfirmAccounts calls GET /api/v1/accounts/confirm (Instagram confirmation exam).
func (c *Client) ConfirmAccounts(ctx context.Context, usernames []string, post, fresh bool) (*ConfirmAccountsResponse, error) {
	q := url.Values{}
	if len(usernames) > 0 {
		if len(usernames) > 500 {
			usernames = usernames[:500]
		}
		q.Set("usernames", strings.Join(usernames, ","))
	}
	if post {
		q.Set("post", "1")
	}
	if fresh {
		q.Set("fresh", "1")
	}
	var out ConfirmAccountsResponse
	if err := c.doJSON(ctx, BucketWork, http.MethodGet, "/accounts/confirm", q, nil, true, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AccountLimits calls GET /api/v1/accounts/limits (Instagram pacing caps & wait times).
func (c *Client) AccountLimits(ctx context.Context, usernames []string, page int) (*AccountLimitsResponse, error) {
	q := url.Values{}
	if len(usernames) > 0 {
		if len(usernames) > 500 {
			usernames = usernames[:500]
		}
		q.Set("usernames", strings.Join(usernames, ","))
	} else if page > 0 {
		q.Set("page", strconv.Itoa(page))
	}
	var out AccountLimitsResponse
	if err := c.doJSON(ctx, BucketWork, http.MethodGet, "/accounts/limits", q, nil, true, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAccounts calls GET /api/v1/accounts.
func (c *Client) ListAccounts(ctx context.Context, platform, status string, page, limit int) (*ListAccountsResponse, error) {
	q := url.Values{}
	if platform != "" {
		q.Set("platform", platform)
	}
	if status != "" {
		q.Set("status", status)
	}
	if page > 0 {
		q.Set("page", strconv.Itoa(page))
	}
	if limit > 0 {
		if limit > 500 {
			limit = 500
		}
		q.Set("limit", strconv.Itoa(limit))
	}
	var out ListAccountsResponse
	if err := c.doJSON(ctx, BucketWork, http.MethodGet, "/accounts", q, nil, true, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UnlinkAccounts calls POST /api/v1/accounts/unlink (chunked <= 1,000).
func (c *Client) UnlinkAccounts(ctx context.Context, platform string, usernames []string) (*UnlinkAccountsResponse, error) {
	if len(usernames) == 0 {
		return &UnlinkAccountsResponse{OK: true, Platform: platform}, nil
	}
	merged := &UnlinkAccountsResponse{OK: true, Platform: platform}
	const chunkSize = 1000
	for start := 0; start < len(usernames); start += chunkSize {
		end := start + chunkSize
		if end > len(usernames) {
			end = len(usernames)
		}
		var res UnlinkAccountsResponse
		body := map[string]any{"platform": platform, "usernames": usernames[start:end]}
		if err := c.doJSON(ctx, BucketWork, http.MethodPost, "/accounts/unlink", nil, body, true, &res); err != nil {
			return nil, err
		}
		merged.Unlinked += res.Unlinked
		merged.NotFound = append(merged.NotFound, res.NotFound...)
		merged.Checking = append(merged.Checking, res.Checking...)
		merged.ReturnNeeded = append(merged.ReturnNeeded, res.ReturnNeeded...)
	}
	return merged, nil
}

// GetOrders calls POST /api/v1/getOrders (Fleets batch mode, capped at 200).
func (c *Client) GetOrders(ctx context.Context, serviceID int64, count int) (*GetOrdersResponse, error) {
	if count <= 0 {
		count = 1
	}
	if count > 200 {
		count = 200
	}
	if rem := c.guard.ServiceCooldownRemaining(serviceID); rem > 0 {
		return nil, &APIError{HTTPStatus: 200, Code: "empty", RetryAfter: int(rem.Seconds()) + 1}
	}
	var out GetOrdersResponse
	body := map[string]any{"service_id": serviceID, "count": count}
	err := c.doJSON(ctx, BucketWork, http.MethodPost, "/getOrders", nil, body, true, &out)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == "empty" {
			c.guard.SetServiceEmptyCooldown(serviceID, apiErr.RetryAfter)
		}
		return nil, err
	}
	if out.TTL <= 0 {
		out.TTL = 600
	}
	return &out, nil
}

// Report calls POST /api/v1/report (idempotent, chunked <= 500, uses BucketFinish).
func (c *Client) Report(ctx context.Context, items []ReportItem) (*ReportResponse, error) {
	if len(items) == 0 {
		return &ReportResponse{OK: true}, nil
	}
	merged := &ReportResponse{OK: true}
	const chunkSize = 500
	for start := 0; start < len(items); start += chunkSize {
		end := start + chunkSize
		if end > len(items) {
			end = len(items)
		}
		var res ReportResponse
		body := map[string]any{"reports": items[start:end]}
		if err := c.doJSON(ctx, BucketFinish, http.MethodPost, "/report", nil, body, true, &res); err != nil {
			return nil, err
		}
		merged.Settled += res.Settled
		merged.Results = append(merged.Results, res.Results...)
	}
	return merged, nil
}

// GetOrder calls GET /api/v1/getOrder (Single mode).
func (c *Client) GetOrder(ctx context.Context, serviceID int64, accountIdentity string) (*SingleOrderPayload, error) {
	q := url.Values{}
	q.Set("service_id", strconv.FormatInt(serviceID, 10))
	q.Set("account_identity", accountIdentity)
	var out GetOrderResponse
	if err := c.doJSON(ctx, BucketWork, http.MethodGet, "/getOrder", q, nil, true, &out); err != nil {
		return nil, err
	}
	if out.Response == nil {
		return nil, errors.New("empty response payload from /getOrder")
	}
	return out.Response, nil
}

// Check calls GET /api/v1/check (Single mode, idempotent, uses BucketFinish).
func (c *Client) Check(ctx context.Context, orderID int64, accountIdentity string) (*CheckResponse, error) {
	q := url.Values{}
	q.Set("order_id", strconv.FormatInt(orderID, 10))
	q.Set("account_identity", accountIdentity)
	var out CheckResponse
	if err := c.doJSON(ctx, BucketFinish, http.MethodGet, "/check", q, nil, true, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Ignore calls GET /api/v1/ignore (releases assignment without flagging target URL, uses BucketFinish).
func (c *Client) Ignore(ctx context.Context, orderID int64, accountIdentity string) error {
	q := url.Values{}
	q.Set("order_id", strconv.FormatInt(orderID, 10))
	q.Set("account_identity", accountIdentity)
	var out SimpleOKResponse
	return c.doJSON(ctx, BucketFinish, http.MethodGet, "/ignore", q, nil, true, &out)
}

// Cancel calls GET /api/v1/cancel (releases assignment AND flags target link broken/private, uses BucketFinish).
func (c *Client) Cancel(ctx context.Context, orderID int64, accountIdentity string) error {
	q := url.Values{}
	q.Set("order_id", strconv.FormatInt(orderID, 10))
	q.Set("account_identity", accountIdentity)
	var out SimpleOKResponse
	return c.doJSON(ctx, BucketFinish, http.MethodGet, "/cancel", q, nil, true, &out)
}
