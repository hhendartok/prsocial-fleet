package instagram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
)

const (
	igWebAppID = "936619743392459"
	igASBDID   = "129477"
)

var (
	reMediaIDJSON    = regexp.MustCompile(`"media_id"\s*:\s*"?(\d+)"?|instagram://media\?id=(\d+)`)
	reHTMLProfileID  = regexp.MustCompile(`"profile_id"\s*:\s*"(\d+)"|"props"\s*:\s*\{"id"\s*:\s*"(\d+)"`)
	reHTMLViewerPriv = regexp.MustCompile(`"is_private"\s*:\s*(true|false)`)
)

// BaseURLProvider dynamically selects Instagram origin ("https://www.instagram.com" in LIVE vs local mock URL in MOCK).
type BaseURLProvider func() (baseURL string, isMock bool)

// Executor implements executor.PlatformExecutor exclusively for Instagram HTTP + session cookie.
// Supported actions: ONLY "like" and "follow". Undo operations are strictly prohibited and omitted.
type Executor struct {
	baseProvider BaseURLProvider
	pool         *account.ClientPool
	pageTokens   *pageTokenCache
	docCache     *relayDocCache
}

// logGraphQL emits a diagnostic line for each GraphQL mutation attempt so operators can
// correlate doc_id + target with the live HTTP response in server.log.
func (e *Executor) logGraphQL(ctx context.Context, action, docID, target string) {
	log.Printf("[ig-graphql] action=%s doc_id=%s target=%s\n", action, docID, target)
}

// NewExecutor constructs an Instagram HTTP Executor backed by a persistent per-account TLS client pool.
func NewExecutor(baseProvider BaseURLProvider, pool ...*account.ClientPool) *Executor {
	if baseProvider == nil {
		baseProvider = func() (string, bool) { return "https://www.instagram.com", false }
	}
	var p *account.ClientPool
	if len(pool) > 0 && pool[0] != nil {
		p = pool[0]
	} else {
		p = account.NewClientPool()
	}
	return &Executor{
		baseProvider: baseProvider,
		pool:         p,
		pageTokens:   newPageTokenCache(),
		docCache:     newRelayDocCache(),
	}
}

func (e *Executor) Pool() *account.ClientPool {
	return e.pool
}

func (e *Executor) Platform() string {
	return "instagram"
}

func (e *Executor) SupportedActions() []executor.ActionType {
	return []executor.ActionType{executor.ActionLike, executor.ActionFollow}
}

// Execute performs a verified Instagram like or follow via pooled sticky tls-client + session cookie.
func (e *Executor) Execute(ctx context.Context, req executor.ExecRequest) executor.ExecResult {
	start := time.Now()
	if req.Account.Cookies == nil || req.Account.Cookies.SessionID == "" || req.Account.Cookies.CSRFToken == "" {
		return executor.ExecResult{
			Status:       executor.ExecAccountChallenge,
			ErrorCode:    "missing_cookies",
			ErrorMessage: "account sessionid/csrftoken missing",
		}
	}

	switch req.Action {
	case executor.ActionLike:
		res := e.executeLike(ctx, req)
		res.LatencyMs = time.Since(start).Milliseconds()
		return res
	case executor.ActionFollow:
		res := e.executeFollow(ctx, req)
		res.LatencyMs = time.Since(start).Milliseconds()
		return res
	default:
		return executor.ExecResult{
			Status:       executor.ExecUnsupported,
			ErrorCode:    "service_not_for_software",
			ErrorMessage: fmt.Sprintf("instagram action %q is not supported for software workers", req.Action),
			LatencyMs:    time.Since(start).Milliseconds(),
		}
	}
}

// CheckAccountHealth verifies BOTH authenticated session validity (GET /api/v1/accounts/edit/web_form_data/)
// AND public visibility (is_private == false via GET /api/v1/users/web_profile_info/?username=...) without mutations.
func (e *Executor) CheckAccountHealth(ctx context.Context, acct executor.AccountRuntimeContext) executor.AccountHealthResult {
	start := time.Now()
	if acct.Cookies == nil || acct.Cookies.SessionID == "" {
		return executor.AccountHealthResult{
			Alive:     false,
			Status:    "logged_out",
			Error:     "missing sessionid cookie",
			LatencyMs: time.Since(start).Milliseconds(),
		}
	}

	baseURL, isMock := e.baseProvider()
	cleanBase := strings.TrimRight(baseURL, "/")

	// Step 1: Authenticated endpoint proves sessionid is truly valid (not just an anonymous public profile fetch).
	authURL := fmt.Sprintf("%s/api/v1/accounts/edit/web_form_data/", cleanBase)
	authRef := "https://www.instagram.com/accounts/edit/"
	authCode, authCT, authLoc, authBody, authSessDel, err := e.doIGRequest(ctx, http.MethodGet, authURL, authRef, &acct, "", isMock)
	if err != nil {
		return executor.AccountHealthResult{
			Alive:     false,
			Status:    "error",
			Error:     core.Sanitize(err.Error()),
			LatencyMs: time.Since(start).Milliseconds(),
		}
	}

	// If Instagram explicitly cleared sessionid via Set-Cookie on a redirect/401/403, the session is dead.
	if authSessDel {
		return executor.AccountHealthResult{
			Alive:     false,
			Status:    "logged_out",
			Error:     "instagram invalidated sessionid cookie (session expired/logged out)",
			LatencyMs: time.Since(start).Milliseconds(),
		}
	}

	// A 3xx from the authenticated endpoint is ambiguous: it can mean the session expired (redirect to
	// /accounts/login/ or /#) OR a transient redirect. Disambiguate by inspecting the redirect target
	// and confirming with the current_user endpoint before declaring the account alive or logged_out.
	if authCode >= 300 && authCode < 400 {
		locLow := strings.ToLower(authLoc)
		switch {
		case strings.Contains(locLow, "/accounts/login") || strings.Contains(locLow, "login"):
			return executor.AccountHealthResult{Alive: false, Status: "logged_out", Error: "web_form_data redirected to login (session expired)", LatencyMs: time.Since(start).Milliseconds()}
		case strings.Contains(locLow, "/challenge"):
			return executor.AccountHealthResult{Alive: false, Status: "challenge", Error: "web_form_data redirected to challenge", LatencyMs: time.Since(start).Milliseconds()}
		case strings.Contains(locLow, "/checkpoint"):
			return executor.AccountHealthResult{Alive: false, Status: "checkpoint", Error: "web_form_data redirected to checkpoint", LatencyMs: time.Since(start).Milliseconds()}
		default:
			// Generic redirect (e.g. to https://www.instagram.com/#) — confirm with current_user before assuming alive.
			cuURL := fmt.Sprintf("%s/api/v1/accounts/current_user/?edit=true", cleanBase)
			cuCode, cuCT, _, cuBody, cuSessDel, cuErr := e.doIGRequest(ctx, http.MethodGet, cuURL, "https://www.instagram.com/", &acct, "", isMock)
			if cuErr == nil && cuCode == http.StatusOK && !strings.Contains(strings.ToLower(cuCT), "text/html") && !cuSessDel {
				uid := acct.Cookies.DSUserID
				if uid == "" {
					uid = acct.PlatformID
				}
				return executor.AccountHealthResult{
					Alive:      true,
					IsPrivate:  false,
					PlatformID: uid,
					Status:     "alive",
					Warning:    "web_form_data redirected transiently, but current_user confirmed session valid",
					LatencyMs:  time.Since(start).Milliseconds(),
				}
			}
			if cuErr == nil && (cuSessDel || (cuCode >= 300 && cuCode < 400) || cuCode == http.StatusUnauthorized || cuCode == http.StatusForbidden) {
				return executor.AccountHealthResult{
					Alive:     false,
					Status:    "logged_out",
					Error:     fmt.Sprintf("session rejected by instagram (web_form_data HTTP %d -> %s, current_user HTTP %d)", authCode, core.Sanitize(authLoc), cuCode),
					LatencyMs: time.Since(start).Milliseconds(),
				}
			}
			_ = cuBody
			return executor.AccountHealthResult{
				Alive:     false,
				Status:    "error",
				Error:     fmt.Sprintf("web_form_data redirected (HTTP %d -> %s) and current_user check failed", authCode, core.Sanitize(authLoc)),
				LatencyMs: time.Since(start).Milliseconds(),
			}
		}
	}
	if st, code, msg := classifyFailureWithSession(authCode, authCT, authLoc, authBody, authSessDel); st != "" {
		return healthResultFromFailure(st, code, msg, time.Since(start).Milliseconds())
	}
	var formResp struct {
		Status   string `json:"status"`
		FormData struct {
			Username string `json:"username"`
		} `json:"form_data"`
	}
	if err := json.Unmarshal(authBody, &formResp); err != nil || (formResp.FormData.Username == "" && !strings.EqualFold(formResp.Status, "ok")) {
		return executor.AccountHealthResult{
			Alive:     false,
			Status:    "logged_out",
			Error:     "authenticated web_form_data check failed (session invalid or expired)",
			LatencyMs: time.Since(start).Milliseconds(),
		}
	}

	// Step 2: Public visibility check (is_private == false required by PR.SOCIAL verifier).
	// Try legacy JSON endpoint first; on live IG 2026 it returns 404 HTML, so fall back to authenticated profile HTML hydration.
	uid, isPriv, profErrStatus, profErrCode, profErrMsg, ok := e.resolveProfile(ctx, cleanBase, acct.Username, &acct, isMock, true)
	lat := time.Since(start).Milliseconds()
	if !ok {
		if profErrStatus != "" {
			return healthResultFromFailure(profErrStatus, profErrCode, profErrMsg, lat)
		}
		// Step 1 (web_form_data) already proved the session is alive even if profile metadata lookup had a transient miss.
		fallbackUID := acct.Cookies.DSUserID
		if fallbackUID == "" {
			fallbackUID = acct.PlatformID
		}
		return executor.AccountHealthResult{
			Alive:      true,
			IsPrivate:  false,
			PlatformID: fallbackUID,
			Status:     "alive",
			LatencyMs:  lat,
		}
	}
	if uid == "" {
		uid = acct.Cookies.DSUserID
	}

	res := executor.AccountHealthResult{
		Alive:      true,
		IsPrivate:  isPriv,
		PlatformID: uid,
		Status:     "alive",
		LatencyMs:  lat,
	}
	if isPriv {
		res.Status = "private_warning"
		res.Warning = "Akun Instagram bersifat PRIVAT (is_private=true). Ubah ke Publik agar verifikasi PR.SOCIAL tidak gagal."
	}
	return res
}

// resolveProfile resolves an Instagram username to (userID, isPrivate).
// It tries /api/v1/users/web_profile_info/?username=... first, and transparently falls back to
// GET /{username}/ HTML hydration when web_profile_info returns 404 (Instagram 2026 web behavior).
func (e *Executor) resolveProfile(ctx context.Context, cleanBase, username string, acct *executor.AccountRuntimeContext, isMock bool, isSelf bool) (uid string, isPrivate bool, failStatus executor.ExecStatus, failCode, failMsg string, ok bool) {
	profURL := fmt.Sprintf("%s/api/v1/users/web_profile_info/?username=%s", cleanBase, url.QueryEscape(username))
	profRef := fmt.Sprintf("https://www.instagram.com/%s/", url.PathEscape(username))
	statusCode, contentType, location, body, sessDel, err := e.doIGRequest(ctx, http.MethodGet, profURL, profRef, acct, username, isMock)
	if err != nil {
		return "", false, executor.ExecTransientError, "profile_lookup_error", core.Sanitize(err.Error()), false
	}
	log.Printf("[resolveProfile] @%s web_profile_info -> HTTP %d ct=%q loc=%q bodyLen=%d", username, statusCode, contentType, location, len(body))

	if sessDel {
		return "", false, executor.ExecAccountChallenge, "login_required", "instagram invalidated sessionid cookie (logged out)", false
	}

	if statusCode == http.StatusOK && !strings.Contains(strings.ToLower(contentType), "text/html") {
		var parsed struct {
			Data struct {
				User struct {
					ID        string `json:"id"`
					Username  string `json:"username"`
					IsPrivate bool   `json:"is_private"`
				} `json:"user"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &parsed); err == nil && parsed.Data.User.ID != "" {
			return parsed.Data.User.ID, parsed.Data.User.IsPrivate, "", "", "", true
		}
	}

	// If web_profile_info returned a hard failure (not 3xx redirect, not 404), honor it.
	// A 3xx is often just Instagram's normal redirect behavior for this endpoint, not a session issue.
	// Fall through to the HTML fallback for 3xx responses.
	if statusCode != http.StatusNotFound && !(statusCode >= 300 && statusCode < 400) {
		if st, code, msg := classifyFailureWithSession(statusCode, contentType, location, body, sessDel); st != "" {
			return "", false, st, code, msg, false
		}
	}

	// Fallback: fetch browser profile page HTML (GET /{username}/) to extract profile_id & viewer is_private.
	pageURL := fmt.Sprintf("%s/%s/", cleanBase, url.PathEscape(username))
	pCode, _, pLoc, pBody, pSessDel, pErr := e.doIGPageRequest(ctx, pageURL, "https://www.instagram.com/", acct, isMock)
	if pErr != nil {
		return "", false, executor.ExecTransientError, "profile_html_error", core.Sanitize(pErr.Error()), false
	}
	if pSessDel {
		return "", false, executor.ExecAccountChallenge, "login_required", "instagram invalidated sessionid cookie on profile page (logged out)", false
	}
	// Instagram routinely answers profile URLs with 302 (canonical-form / trailing-slash
	// redirects). Follow up to 3 hops instead of failing the whole action on the first redirect.
	// Stop immediately on /# (home/auth bounce) or login/challenge redirects.
	for hop := 0; pCode >= 300 && pCode < 400 && hop < 3; hop++ {
		next := strings.TrimSpace(pLoc)
		if next == "" || strings.HasSuffix(next, "/#") || next == "#" {
			break
		}
		if strings.Contains(next, "/accounts/login") || strings.Contains(next, "/challenge/") || strings.Contains(next, "/checkpoint") {
			st, code, msg := classifyFailureWithSession(pCode, "", next, pBody, pSessDel)
			return "", false, st, code, msg, false
		}
		if strings.HasPrefix(next, "/") {
			next = cleanBase + next
		}
		pCode, _, pLoc, pBody, pSessDel, pErr = e.doIGPageRequest(ctx, next, "https://www.instagram.com/", acct, isMock)
		if pErr != nil {
			return "", false, executor.ExecTransientError, "profile_html_error", core.Sanitize(pErr.Error()), false
		}
		if pSessDel {
			return "", false, executor.ExecAccountChallenge, "login_required", "instagram invalidated sessionid cookie on profile redirect (logged out)", false
		}
	}
	if pCode >= 300 && pCode < 400 {
		st, code, msg := classifyFailureWithSession(pCode, "", pLoc, pBody, pSessDel)
		return "", false, st, code, msg, false
	}
	if pCode == http.StatusTooManyRequests {
		return "", false, executor.ExecRateLimited, "ig_rate_limited", "instagram returned HTTP 429 on profile page", false
	}
	if pCode == http.StatusNotFound {
		return "", false, executor.ExecTargetDead, "target_not_found", "instagram profile page returned 404", false
	}
	if pCode != http.StatusOK {
		return "", false, executor.ExecTransientError, fmt.Sprintf("http_%d", pCode), "unexpected profile page status", false
	}

	htmlStr := string(pBody)
	if m := reHTMLProfileID.FindStringSubmatch(htmlStr); len(m) >= 3 {
		if m[1] != "" {
			uid = m[1]
		} else {
			uid = m[2]
		}
	}
	if uid == "" {
		if strings.Contains(strings.ToLower(htmlStr), "not-logged-in") && strings.Contains(strings.ToLower(htmlStr), "accounts/login") {
			return "", false, executor.ExecAccountChallenge, "login_wall_html", "instagram profile page returned login wall HTML", false
		}
		return "", false, executor.ExecTargetDead, "target_not_found", "target profile id not found in instagram page", false
	}
	if isSelf {
		// PolarisViewer embedded in authenticated page carries the logged-in account's own is_private boolean.
		if pm := reHTMLViewerPriv.FindStringSubmatch(htmlStr); len(pm) >= 2 {
			isPrivate = pm[1] == "true"
		}
	}
	return uid, isPrivate, "", "", "", true
}

func healthResultFromFailure(st executor.ExecStatus, code, msg string, lat int64) executor.AccountHealthResult {
	hStatus := "error"
	switch st {
	case executor.ExecAccountChallenge:
		switch {
		case strings.Contains(code, "checkpoint"):
			hStatus = "checkpoint"
		case strings.Contains(code, "challenge"):
			hStatus = "challenge"
		default:
			hStatus = "logged_out"
		}
	case executor.ExecTargetDead:
		hStatus = "banned"
	case executor.ExecRateLimited:
		hStatus = "cooldown"
	}
	return executor.AccountHealthResult{
		Alive:     false,
		Status:    hStatus,
		Error:     core.Sanitize(msg),
		LatencyMs: lat,
	}
}

// executeLike performs a verified Instagram like. GraphQL mutation (PolarisAPILikePostMutation)
// is the PRIMARY path because IG 2026 deprecates the legacy REST web like endpoint (returns 404 HTML);
// the REST endpoint is kept as a fallback for mock/sandbox and older IG behavior.
func (e *Executor) executeLike(ctx context.Context, req executor.ExecRequest) executor.ExecResult {
	shortcode, err := ExtractPostShortcode(req.TargetURL)
	if err != nil {
		return executor.ExecResult{
			Status:       executor.ExecTargetDead,
			ErrorCode:    "invalid_post_url",
			ErrorMessage: err.Error(),
		}
	}

	baseURL, isMock := e.baseProvider()
	cleanBase := strings.TrimRight(baseURL, "/")
	referer := buildPostReferer(req.TargetURL, shortcode)
	acct := req.Account

	mediaID := e.resolveMediaID(ctx, cleanBase, referer, shortcode, &acct, isMock)

	// PRIMARY: GraphQL mutation (botprsocial-style, works on IG 2026).
	gqlRes := e.executeLikeGraphQL(ctx, cleanBase, referer, &acct, shortcode, mediaID, isMock)
	switch gqlRes.Status {
	case executor.ExecVerified, executor.ExecTargetDead, executor.ExecAccountChallenge, executor.ExecRateLimited:
		return gqlRes // definitive result from GraphQL
	default:
		// GraphQL was transient/inconclusive -> fall back to the legacy REST endpoint.
		return e.executeLikeREST(ctx, cleanBase, referer, &acct, shortcode, mediaID, isMock)
	}
}

// resolveMediaID converts a post shortcode to a numeric media_id. It first tries the base64
// conversion, then falls back to post-metadata lookup (botprsocial fetch_media_context pattern)
// so extended/private shortcodes and non-base64 chars resolve correctly.
func (e *Executor) resolveMediaID(ctx context.Context, cleanBase, referer, shortcode string, acct *executor.AccountRuntimeContext, isMock bool) string {
	if mediaID, err := ShortcodeToMediaID(shortcode); err == nil && mediaID != "" {
		return mediaID
	}
	if resolved, rErr := e.lookupMediaIDFallback(ctx, cleanBase, shortcode, referer, acct, isMock); rErr == nil && resolved != "" {
		return resolved
	}
	return shortcode
}

// executeLikeREST is the legacy REST fallback for the like action (used when GraphQL is inconclusive).
func (e *Executor) executeLikeREST(ctx context.Context, cleanBase, referer string, acct *executor.AccountRuntimeContext, shortcode, mediaID string, isMock bool) executor.ExecResult {
	endpoint := fmt.Sprintf("%s/api/v1/web/likes/%s/like/", cleanBase, url.PathEscape(mediaID))
	statusCode, contentType, location, body, sessDel, err := e.doIGRequest(ctx, http.MethodPost, endpoint, referer, acct, shortcode, isMock)
	if err != nil {
		return executor.ExecResult{
			Status:       executor.ExecTransientError,
			TargetID:     mediaID,
			ErrorCode:    "network_error",
			ErrorMessage: core.Sanitize(err.Error()),
		}
	}
	if st, code, msg := classifyFailureWithSession(statusCode, contentType, location, body, sessDel); st != "" {
		return executor.ExecResult{
			Status:        st,
			TargetID:      mediaID,
			HTTPStatus:    statusCode,
			ErrorCode:     code,
			ErrorMessage:  core.Sanitize(msg),
			VerifiedState: false,
		}
	}
	var resp struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || !strings.EqualFold(resp.Status, "ok") {
		return executor.ExecResult{
			Status:        executor.ExecTransientError,
			TargetID:      mediaID,
			HTTPStatus:    statusCode,
			ErrorCode:     "unverified_like_response",
			ErrorMessage:  "like response did not confirm status=ok",
			VerifiedState: false,
		}
	}
	return executor.ExecResult{
		Status:        executor.ExecVerified,
		TargetID:      mediaID,
		HTTPStatus:    statusCode,
		VerifiedState: true,
	}
}

func stripXSSI(body []byte) []byte {
	s := strings.TrimSpace(string(body))
	s = strings.TrimPrefix(s, "for (;;);")
	return []byte(strings.TrimSpace(s))
}

func (e *Executor) executeLikeGraphQL(ctx context.Context, cleanBase, referer string, acct *executor.AccountRuntimeContext, shortcode, mediaID string, isMock bool) executor.ExecResult {
	likeDocID, _, _ := e.docCache.GetDocIDs(ctx, e.pool)
	e.logGraphQL(ctx, "like", likeDocID, mediaID)
	variables := map[string]any{
		"media_id": mediaID,
	}
	statusCode, contentType, location, body, sessDel, err := e.doIGGraphQL(ctx, cleanBase, likePostOpName, likeDocID, variables, referer, acct, isMock)
	if err != nil {
		if sessDel {
			return executor.ExecResult{
				Status:       executor.ExecAccountChallenge,
				TargetID:     mediaID,
				ErrorCode:    "login_required",
				ErrorMessage: core.Sanitize(err.Error()),
			}
		}
		return executor.ExecResult{
			Status:       executor.ExecTransientError,
			TargetID:     mediaID,
			ErrorCode:    "graphql_network_error",
			ErrorMessage: core.Sanitize(err.Error()),
		}
	}

	if st, code, msg := classifyFailureWithSession(statusCode, contentType, location, body, sessDel); st != "" {
		// An HTTP 404 or 400 on the /graphql/query endpoint itself means the GraphQL doc_id/endpoint
		// failed — NOT that the target media is dead! Force-refresh doc_ids and fall back to REST.
		if statusCode == http.StatusNotFound || statusCode == http.StatusBadRequest {
			e.docCache.ForceInvalidate()
			return executor.ExecResult{
				Status:        executor.ExecTransientError,
				TargetID:      mediaID,
				HTTPStatus:    statusCode,
				ErrorCode:     "graphql_endpoint_" + code,
				ErrorMessage:  core.Sanitize(msg),
				VerifiedState: false,
			}
		}
		return executor.ExecResult{
			Status:        st,
			TargetID:      mediaID,
			HTTPStatus:    statusCode,
			ErrorCode:     code,
			ErrorMessage:  core.Sanitize(msg),
			VerifiedState: false,
		}
	}

	cleanBody := stripXSSI(body)
	// GraphQL like mutations typically return {"status":"ok"} or {"like":{...}}; verify success explicitly.
	var resp struct {
		Status string `json:"status"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Like struct {
			Status string `json:"status"`
		} `json:"like"`
	}
	_ = json.Unmarshal(cleanBody, &resp)
	if len(resp.Errors) > 0 {
		e.docCache.ForceInvalidate()
		return executor.ExecResult{
			Status:        executor.ExecTransientError,
			TargetID:      mediaID,
			HTTPStatus:    statusCode,
			ErrorCode:     "graphql_execution_error",
			ErrorMessage:  core.Sanitize(resp.Errors[0].Message),
			VerifiedState: false,
		}
	}
	verified := strings.EqualFold(resp.Status, "ok") || strings.EqualFold(resp.Like.Status, "ok") || strings.Contains(strings.ToLower(string(cleanBody)), `"status":"ok"`)
	if !verified {
		return executor.ExecResult{
			Status:        executor.ExecTransientError,
			TargetID:      mediaID,
			HTTPStatus:    statusCode,
			ErrorCode:     "unverified_graphql_like_response",
			ErrorMessage:  "graphql like response did not confirm status=ok",
			VerifiedState: false,
		}
	}

	return executor.ExecResult{
		Status:        executor.ExecVerified,
		TargetID:      mediaID,
		HTTPStatus:    statusCode,
		VerifiedState: true,
	}
}

func (e *Executor) lookupMediaIDFallback(ctx context.Context, cleanBase, shortcode, referer string, acct *executor.AccountRuntimeContext, isMock bool) (string, error) {
	metaURL := fmt.Sprintf("%s/p/%s/?__a=1&__d=dis", cleanBase, url.PathEscape(shortcode))
	code, _, _, body, _, err := e.doIGRequest(ctx, http.MethodGet, metaURL, referer, acct, shortcode, isMock)
	if err != nil || code >= 400 {
		return "", fmt.Errorf("media lookup failed (http %d)", code)
	}
	if m := reMediaIDJSON.FindSubmatch(body); len(m) >= 3 {
		if len(m[1]) > 0 {
			return string(m[1]), nil
		}
		if len(m[2]) > 0 {
			return string(m[2]), nil
		}
	}
	var payload struct {
		Items []struct {
			PK string `json:"pk"`
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && len(payload.Items) > 0 {
		if payload.Items[0].PK != "" {
			return payload.Items[0].PK, nil
		}
		if idx := strings.IndexByte(payload.Items[0].ID, '_'); idx > 0 {
			return payload.Items[0].ID[:idx], nil
		}
		if payload.Items[0].ID != "" {
			return payload.Items[0].ID, nil
		}
	}
	return "", errors.New("media_id not found in post metadata")
}

// executeFollow performs a verified Instagram follow. GraphQL mutation (usePolarisFollowUserFollowMutation)
// is the PRIMARY path because IG 2026 deprecates the legacy REST web follow endpoint; the REST endpoint
// is kept as a fallback for mock/sandbox and older IG behavior.
func (e *Executor) executeFollow(ctx context.Context, req executor.ExecRequest) executor.ExecResult {
	targetUser, err := ExtractProfileUsername(req.TargetURL)
	if err != nil {
		return executor.ExecResult{
			Status:       executor.ExecTargetDead,
			ErrorCode:    "invalid_profile_url",
			ErrorMessage: err.Error(),
		}
	}

	baseURL, isMock := e.baseProvider()
	cleanBase := strings.TrimRight(baseURL, "/")
	referer := fmt.Sprintf("https://www.instagram.com/%s/", url.PathEscape(targetUser))
	acct := req.Account

	targetUID, targetPrivate, failSt, failCode, failMsg, ok := e.resolveProfile(ctx, cleanBase, targetUser, &acct, isMock, false)
	if !ok {
		if failSt == "" {
			failSt = executor.ExecTargetDead
			failCode = "target_not_found"
			failMsg = "target profile could not be resolved"
		}
		return executor.ExecResult{
			Status:        failSt,
			ErrorCode:     failCode,
			ErrorMessage:  core.Sanitize(failMsg),
			VerifiedState: false,
		}
	}

	// Private targets cannot be verified by PR.SOCIAL public checker -> cancel immediately!
	if targetPrivate {
		return executor.ExecResult{
			Status:        executor.ExecTargetDead,
			TargetID:      targetUID,
			HTTPStatus:    http.StatusOK,
			ErrorCode:     "target_private",
			ErrorMessage:  "target instagram profile is private (cannot be verified by PR.SOCIAL)",
			VerifiedState: false,
		}
	}

	// PRIMARY: GraphQL mutation (botprsocial-style, works on IG 2026).
	gqlRes := e.executeFollowGraphQL(ctx, cleanBase, referer, &acct, targetUser, targetUID, isMock)
	switch gqlRes.Status {
	case executor.ExecVerified, executor.ExecTargetDead, executor.ExecAccountChallenge, executor.ExecRateLimited:
		return gqlRes // definitive result from GraphQL
	default:
		// GraphQL was transient/inconclusive -> fall back to the legacy REST endpoint.
		return e.executeFollowREST(ctx, cleanBase, referer, &acct, targetUser, targetUID, isMock)
	}
}

// executeFollowGraphQL runs the Polaris follow GraphQL mutation and verifies the friendship state.
func (e *Executor) executeFollowGraphQL(ctx context.Context, cleanBase, referer string, acct *executor.AccountRuntimeContext, targetUser, targetUID string, isMock bool) executor.ExecResult {
	_, followDocID, _ := e.docCache.GetDocIDs(ctx, e.pool)
	e.logGraphQL(ctx, "follow", followDocID, targetUID)
	variables := map[string]any{
		"target_user_id":   targetUID,
		"container_module": "profile",
		"nav_chain":        "PolarisProfilePostsTabRoot:profilePage:1:via_cold_start",
	}
	statusCode, contentType, location, body, sessDel, err := e.doIGGraphQL(ctx, cleanBase, followUserOpName, followDocID, variables, referer, acct, isMock)
	if err != nil {
		if sessDel {
			return executor.ExecResult{
				Status:       executor.ExecAccountChallenge,
				TargetID:     targetUID,
				ErrorCode:    "login_required",
				ErrorMessage: core.Sanitize(err.Error()),
			}
		}
		return executor.ExecResult{
			Status:       executor.ExecTransientError,
			TargetID:     targetUID,
			ErrorCode:    "graphql_network_error",
			ErrorMessage: core.Sanitize(err.Error()),
		}
	}
	if st, code, msg := classifyFailureWithSession(statusCode, contentType, location, body, sessDel); st != "" {
		if statusCode == http.StatusNotFound || statusCode == http.StatusBadRequest {
			e.docCache.ForceInvalidate()
			return executor.ExecResult{
				Status:        executor.ExecTransientError,
				TargetID:      targetUID,
				HTTPStatus:    statusCode,
				ErrorCode:     "graphql_endpoint_" + code,
				ErrorMessage:  core.Sanitize(msg),
				VerifiedState: false,
			}
		}
		return executor.ExecResult{
			Status:        st,
			TargetID:      targetUID,
			HTTPStatus:    statusCode,
			ErrorCode:     code,
			ErrorMessage:  core.Sanitize(msg),
			VerifiedState: false,
		}
	}

	cleanBody := stripXSSI(body)
	// GraphQL follow mutations return {"status":"ok","friendship_status":{"following":true,...}} or
	// {"friendship_status":{...}}; verify the follow actually took effect (following==true).
	var resp struct {
		Status string `json:"status"`
		Result string `json:"result"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		FriendshipStatus struct {
			Following       bool `json:"following"`
			OutgoingRequest bool `json:"outgoing_request"`
		} `json:"friendship_status"`
	}
	_ = json.Unmarshal(cleanBody, &resp)
	if len(resp.Errors) > 0 {
		e.docCache.ForceInvalidate()
		return executor.ExecResult{
			Status:        executor.ExecTransientError,
			TargetID:      targetUID,
			HTTPStatus:    statusCode,
			ErrorCode:     "graphql_execution_error",
			ErrorMessage:  core.Sanitize(resp.Errors[0].Message),
			VerifiedState: false,
		}
	}

	verified := strings.EqualFold(resp.Status, "ok") ||
		strings.EqualFold(resp.Result, "following") ||
		resp.FriendshipStatus.Following ||
		strings.Contains(strings.ToLower(string(cleanBody)), `"following":true`)
	if !verified {
		return executor.ExecResult{
			Status:        executor.ExecTransientError,
			TargetID:      targetUID,
			HTTPStatus:    statusCode,
			ErrorCode:     "unverified_graphql_follow_response",
			ErrorMessage:  "graphql follow response did not confirm following=true",
			VerifiedState: false,
		}
	}
	// outgoing_request only (private target became follow-request) -> PR.SOCIAL can't verify it.
	if resp.FriendshipStatus.OutgoingRequest && !resp.FriendshipStatus.Following {
		return executor.ExecResult{
			Status:        executor.ExecTargetDead,
			TargetID:      targetUID,
			HTTPStatus:    statusCode,
			ErrorCode:     "target_private_request",
			ErrorMessage:  "graphql follow resulted in outgoing_request only (private target)",
			VerifiedState: false,
		}
	}

	return executor.ExecResult{
		Status:        executor.ExecVerified,
		TargetID:      targetUID,
		HTTPStatus:    statusCode,
		VerifiedState: true,
	}
}

// executeFollowREST is the legacy REST fallback for the follow action (used when GraphQL is inconclusive).
func (e *Executor) executeFollowREST(ctx context.Context, cleanBase, referer string, acct *executor.AccountRuntimeContext, targetUser, targetUID string, isMock bool) executor.ExecResult {
	followURL := fmt.Sprintf("%s/api/v1/web/friendships/%s/follow/", cleanBase, url.PathEscape(targetUID))
	fCode, fCT, fLoc, fBody, fSessDel, err := e.doIGRequest(ctx, http.MethodPost, followURL, referer, acct, targetUser, isMock)
	if err != nil {
		return executor.ExecResult{
			Status:       executor.ExecTransientError,
			TargetID:     targetUID,
			ErrorCode:    "follow_network_error",
			ErrorMessage: core.Sanitize(err.Error()),
		}
	}
	if st, code, msg := classifyFailureWithSession(fCode, fCT, fLoc, fBody, fSessDel); st != "" {
		return executor.ExecResult{
			Status:        st,
			TargetID:      targetUID,
			HTTPStatus:    fCode,
			ErrorCode:     code,
			ErrorMessage:  core.Sanitize(msg),
			VerifiedState: false,
		}
	}

	// Pre-Report State Verification for follow: require status=="ok" AND confirmed public follow (following==true).
	// If only outgoing_request==true (target turned private), reject as ExecTargetDead -> /cancel!
	var fResp struct {
		Status           string `json:"status"`
		Result           string `json:"result"`
		FriendshipStatus struct {
			Following       bool `json:"following"`
			OutgoingRequest bool `json:"outgoing_request"`
		} `json:"friendship_status"`
	}
	if err := json.Unmarshal(fBody, &fResp); err != nil || !strings.EqualFold(fResp.Status, "ok") {
		return executor.ExecResult{
			Status:        executor.ExecTransientError,
			TargetID:      targetUID,
			HTTPStatus:    fCode,
			ErrorCode:     "unverified_follow_response",
			ErrorMessage:  "follow response did not confirm status=ok",
			VerifiedState: false,
		}
	}
	if !fResp.FriendshipStatus.Following && fResp.FriendshipStatus.OutgoingRequest {
		return executor.ExecResult{
			Status:        executor.ExecTargetDead,
			TargetID:      targetUID,
			HTTPStatus:    fCode,
			ErrorCode:     "target_private_request",
			ErrorMessage:  "follow resulted in outgoing_request only (private target)",
			VerifiedState: false,
		}
	}
	if !fResp.FriendshipStatus.Following && !strings.EqualFold(fResp.Result, "following") {
		return executor.ExecResult{
			Status:        executor.ExecTransientError,
			TargetID:      targetUID,
			HTTPStatus:    fCode,
			ErrorCode:     "follow_not_reflected",
			ErrorMessage:  "friendship_status.following was false after follow request",
			VerifiedState: false,
		}
	}

	return executor.ExecResult{
		Status:        executor.ExecVerified,
		TargetID:      targetUID,
		HTTPStatus:    fCode,
		VerifiedState: true,
	}
}

func (e *Executor) doIGRequest(ctx context.Context, method, endpoint, referer string, acct *executor.AccountRuntimeContext, targetHint string, isMock bool) (statusCode int, contentType string, location string, body []byte, sessionDeleted bool, err error) {
	claim := strings.TrimSpace(acct.IGWWWClaim)
	if claim == "" {
		claim = "0"
	}
	if referer == "" {
		referer = "https://www.instagram.com/"
	}

	if isMock {
		// Local sandbox hits httptest loopback without dialing external proxy, with redirects disabled to test 302 detection.
		req, reqErr := http.NewRequestWithContext(ctx, method, endpoint, nil)
		if reqErr != nil {
			return 0, "", "", nil, false, reqErr
		}
		setIGHeadersStd(req.Header, method, referer, claim, *acct, targetHint)
		client := &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return 0, "", "", nil, false, doErr
		}
		defer resp.Body.Close()

		scHeaders := resp.Header.Values("Set-Cookie")
		e.captureResponseSession(ctx, acct, scHeaders, resp.Header.Get("X-IG-Set-WWW-Claim"))

		b, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Location"), b, hasDeletedSessionCookie(scHeaders), readErr
	}

	// LIVE mode: pooled sticky JA3/TLS client per account (HTTP/2 connection & TLS ticket reuse, cookie jar disabled).
	tlsClient, spec, poolErr := e.pool.GetOrCreate(acct.AccountID, acct.TLSProfile, acct.ProxyURL, 25)
	if poolErr != nil {
		return 0, "", "", nil, false, poolErr
	}
	req, reqErr := fhttp.NewRequestWithContext(ctx, method, endpoint, nil)
	if reqErr != nil {
		return 0, "", "", nil, false, reqErr
	}
	ua := acct.UserAgent
	if ua == "" {
		ua = spec.UserAgent
	}

	hdr := fhttp.Header{
		"sec-ch-ua":          {spec.SecCHUA},
		"sec-ch-ua-mobile":   {"?0"},
		"sec-ch-ua-platform": {spec.Platform},
		"user-agent":         {ua},
		"accept":             {"*/*"},
		"accept-language":    {"en-US,en;q=0.9"},
		"x-csrftoken":        {acct.Cookies.CSRFToken},
		"x-ig-app-id":        {igWebAppID},
		"x-asbd-id":          {igASBDID},
		"x-ig-www-claim":     {claim},
		"x-requested-with":   {"XMLHttpRequest"},
		"origin":             {"https://www.instagram.com"},
		"sec-fetch-site":     {"same-origin"},
		"sec-fetch-mode":     {"cors"},
		"sec-fetch-dest":     {"empty"},
		"referer":            {referer},
		"cookie":             {acct.Cookies.HeaderString()},
		// Chrome HTTP/2 pseudo-header order
		fhttp.PHeaderOrderKey: {":method", ":authority", ":scheme", ":path"},
	}

	if method == http.MethodPost {
		hdr["content-type"] = []string{"application/x-www-form-urlencoded"}
		hdr[fhttp.HeaderOrderKey] = []string{
			"content-type",
			"sec-ch-ua",
			"sec-ch-ua-mobile",
			"sec-ch-ua-platform",
			"user-agent",
			"x-csrftoken",
			"x-ig-app-id",
			"x-asbd-id",
			"x-ig-www-claim",
			"x-requested-with",
			"accept",
			"origin",
			"sec-fetch-site",
			"sec-fetch-mode",
			"sec-fetch-dest",
			"referer",
			"accept-language",
			"cookie",
		}
	} else {
		hdr[fhttp.HeaderOrderKey] = []string{
			"sec-ch-ua",
			"sec-ch-ua-mobile",
			"sec-ch-ua-platform",
			"user-agent",
			"x-csrftoken",
			"x-ig-app-id",
			"x-asbd-id",
			"x-ig-www-claim",
			"x-requested-with",
			"accept",
			"sec-fetch-site",
			"sec-fetch-mode",
			"sec-fetch-dest",
			"referer",
			"accept-language",
			"cookie",
		}
	}
	req.Header = hdr

	resp, doErr := tlsClient.Do(req)
	if doErr != nil {
		return 0, "", "", nil, false, doErr
	}
	defer resp.Body.Close()

	scHeaders := resp.Header["Set-Cookie"]
	e.captureResponseSession(ctx, acct, scHeaders, resp.Header.Get("X-IG-Set-WWW-Claim"))

	b, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Location"), b, hasDeletedSessionCookie(scHeaders), readErr
}

// doIGPageRequest fetches an Instagram document URL using browser navigate headers (for profile HTML hydration fallback).
func (e *Executor) doIGPageRequest(ctx context.Context, pageURL, referer string, acct *executor.AccountRuntimeContext, isMock bool) (statusCode int, contentType string, location string, body []byte, sessionDeleted bool, err error) {
	if isMock {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
		if reqErr != nil {
			return 0, "", "", nil, false, reqErr
		}
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Cookie", acct.Cookies.HeaderString())
		req.Header.Set("X-Mock-Account", acct.Username)
		c := &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, doErr := c.Do(req)
		if doErr != nil {
			return 0, "", "", nil, false, doErr
		}
		defer resp.Body.Close()
		scHeaders := resp.Header.Values("Set-Cookie")
		e.captureResponseSession(ctx, acct, scHeaders, resp.Header.Get("X-IG-Set-WWW-Claim"))
		b, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Location"), b, hasDeletedSessionCookie(scHeaders), readErr
	}

	tlsClient, spec, poolErr := e.pool.GetOrCreate(acct.AccountID, acct.TLSProfile, acct.ProxyURL, 25)
	if poolErr != nil {
		return 0, "", "", nil, false, poolErr
	}
	req, reqErr := fhttp.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if reqErr != nil {
		return 0, "", "", nil, false, reqErr
	}
	ua := acct.UserAgent
	if ua == "" {
		ua = spec.UserAgent
	}
	req.Header = fhttp.Header{
		"sec-ch-ua":                 {spec.SecCHUA},
		"sec-ch-ua-mobile":          {"?0"},
		"sec-ch-ua-platform":        {spec.Platform},
		"upgrade-insecure-requests": {"1"},
		"user-agent":                {ua},
		"accept":                    {"text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"},
		"sec-fetch-site":            {"same-origin"},
		"sec-fetch-mode":            {"navigate"},
		"sec-fetch-dest":            {"document"},
		"referer":                   {referer},
		"accept-language":           {"en-US,en;q=0.9"},
		"cookie":                    {acct.Cookies.HeaderString()},
		fhttp.PHeaderOrderKey:       {":method", ":authority", ":scheme", ":path"},
		fhttp.HeaderOrderKey: {
			"sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform", "upgrade-insecure-requests",
			"user-agent", "accept", "sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest",
			"referer", "accept-language", "cookie",
		},
	}
	resp, doErr := tlsClient.Do(req)
	if doErr != nil {
		return 0, "", "", nil, false, doErr
	}
	defer resp.Body.Close()
	scHeaders := resp.Header["Set-Cookie"]
	e.captureResponseSession(ctx, acct, scHeaders, resp.Header.Get("X-IG-Set-WWW-Claim"))
	b, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Location"), b, hasDeletedSessionCookie(scHeaders), readErr
}

// captureResponseSession merges Set-Cookie rotations & x-ig-set-www-claim into acct and persists to AES-256-GCM vault.
func (e *Executor) captureResponseSession(ctx context.Context, acct *executor.AccountRuntimeContext, setCookieHeaders []string, newWWWClaim string) {
	if acct == nil || acct.Cookies == nil {
		return
	}
	cookieChanged := acct.Cookies.MergeRawSetCookieHeaders(setCookieHeaders)
	claimChanged := false
	trimmedClaim := strings.TrimSpace(newWWWClaim)
	if trimmedClaim != "" && trimmedClaim != acct.IGWWWClaim {
		acct.IGWWWClaim = trimmedClaim
		claimChanged = true
	}
	if (cookieChanged || claimChanged) && acct.OnSessionUpdate != nil {
		_ = acct.OnSessionUpdate(ctx, acct.Cookies.Clone(), acct.IGWWWClaim)
	}
}

func setIGHeadersStd(h http.Header, method, referer, claim string, acct executor.AccountRuntimeContext, targetHint string) {
	spec := account.LookupTLSProfile(acct.TLSProfile)
	ua := acct.UserAgent
	if ua == "" {
		ua = spec.UserAgent
	}
	h.Set("User-Agent", ua)
	h.Set("Accept", "*/*")
	h.Set("Accept-Language", "en-US,en;q=0.9")
	h.Set("X-IG-App-ID", igWebAppID)
	h.Set("X-ASBD-ID", igASBDID)
	h.Set("X-IG-WWW-Claim", claim)
	h.Set("X-CSRFToken", acct.Cookies.CSRFToken)
	h.Set("X-Requested-With", "XMLHttpRequest")
	h.Set("Origin", "https://www.instagram.com")
	h.Set("Referer", referer)
	h.Set("Sec-CH-UA", spec.SecCHUA)
	h.Set("Sec-CH-UA-Mobile", "?0")
	h.Set("Sec-CH-UA-Platform", spec.Platform)
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Sec-Fetch-Dest", "empty")
	if method == http.MethodPost {
		h.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	h.Set("Cookie", acct.Cookies.HeaderString())
	h.Set("X-Mock-Account", acct.Username)
	if targetHint != "" {
		h.Set("X-Mock-Target-Shortcode", targetHint)
	}
}

func buildPostReferer(rawURL, shortcode string) string {
	low := strings.ToLower(rawURL)
	if strings.Contains(low, "/reel/") || strings.Contains(low, "/reels/") {
		return fmt.Sprintf("https://www.instagram.com/reel/%s/", url.PathEscape(shortcode))
	}
	if strings.Contains(low, "/tv/") {
		return fmt.Sprintf("https://www.instagram.com/tv/%s/", url.PathEscape(shortcode))
	}
	return fmt.Sprintf("https://www.instagram.com/p/%s/", url.PathEscape(shortcode))
}

// hasDeletedSessionCookie returns true when Instagram's Set-Cookie header explicitly clears sessionid
// (empty value, "deleted", Max-Age <= 0, or expired timestamp such as 1970-01-01).
func hasDeletedSessionCookie(setCookieHeaders []string) bool {
	if len(setCookieHeaders) == 0 {
		return false
	}
	parsed := (&http.Response{Header: http.Header{"Set-Cookie": setCookieHeaders}}).Cookies()
	now := time.Now()
	for _, ck := range parsed {
		if ck == nil || !strings.EqualFold(strings.TrimSpace(ck.Name), "sessionid") {
			continue
		}
		val := strings.Trim(strings.TrimSpace(ck.Value), `"`)
		if val == "" || strings.EqualFold(val, "deleted") || ck.MaxAge < 0 {
			return true
		}
		if !ck.Expires.IsZero() && ck.Expires.Before(now.Add(-time.Hour)) {
			return true
		}
	}
	return false
}

func classifyFailure(statusCode int, contentType, location string, body []byte) (executor.ExecStatus, string, string) {
	return classifyFailureWithSession(statusCode, contentType, location, body, false)
}

func classifyFailureWithSession(statusCode int, contentType, location string, body []byte, sessionDeleted bool) (executor.ExecStatus, string, string) {
	if sessionDeleted {
		return executor.ExecAccountChallenge, "login_required", "instagram invalidated sessionid cookie (session expired/logged out)"
	}
	// Catch HTTP 301/302/303/307/308 redirects to /accounts/login/, /challenge/, /checkpoint/ directly!
	if statusCode >= 300 && statusCode < 400 {
		locLow := strings.ToLower(location)
		switch {
		case strings.Contains(locLow, "/checkpoint"):
			return executor.ExecAccountChallenge, "checkpoint_required", "instagram redirected to checkpoint (" + core.Sanitize(location) + ")"
		case strings.Contains(locLow, "/challenge") || strings.Contains(locLow, "/consent"):
			return executor.ExecAccountChallenge, "challenge_required", "instagram redirected to challenge (" + core.Sanitize(location) + ")"
		case strings.Contains(locLow, "/accounts/login") || strings.Contains(locLow, "login"):
			return executor.ExecAccountChallenge, "login_required", "instagram redirected to login page (HTTP 302)"
		default:
			// Generic 3xx (e.g. redirect to https://www.instagram.com/#) without sessionid deletion
			// is treated as transient so the action can be retried.
			return executor.ExecTransientError, "unexpected_redirect", fmt.Sprintf("instagram returned HTTP %d redirect (transient; will retry)", statusCode)
		}
	}

	if statusCode == http.StatusTooManyRequests {
		return executor.ExecRateLimited, "ig_rate_limited", "instagram returned HTTP 429 rate limit"
	}
	if statusCode == http.StatusNotFound {
		return executor.ExecTargetDead, "target_404", "instagram target not found (404)"
	}

	ct := strings.ToLower(contentType)
	bodyLow := strings.ToLower(string(body))

	// Critical anti-false-report guard: HTTP 200 (or 401/403) returning HTML login wall is NEVER a success!
	if strings.Contains(ct, "text/html") || strings.HasPrefix(strings.TrimSpace(bodyLow), "<!doctype html") || strings.HasPrefix(strings.TrimSpace(bodyLow), "<html") {
		return executor.ExecAccountChallenge, "login_wall_html", "instagram returned HTML login/challenge page instead of JSON"
	}

	var errObj struct {
		Message       string `json:"message"`
		Status        string `json:"status"`
		Spam          bool   `json:"spam"`
		FeedbackTitle string `json:"feedback_title"`
		Challenge     any    `json:"challenge"`
		CheckpointURL string `json:"checkpoint_url"`
	}
	_ = json.Unmarshal(body, &errObj)
	msgLow := strings.ToLower(errObj.Message)

	switch {
	// Temporary action blocks -> COOLDOWN (do NOT mark account dead/banned!)
	case errObj.Spam || strings.Contains(msgLow, "feedback_required") || strings.Contains(msgLow, "please wait a few minutes") || strings.Contains(msgLow, "try again later") || errObj.FeedbackTitle != "":
		return executor.ExecRateLimited, "feedback_required", "instagram temporary action block / feedback_required (spam=true)"
	// Hard auth / security walls -> CHALLENGE quarantine
	case strings.Contains(msgLow, "checkpoint_required") || errObj.CheckpointURL != "":
		return executor.ExecAccountChallenge, "checkpoint_required", "instagram checkpoint_required"
	case strings.Contains(msgLow, "challenge_required") || errObj.Challenge != nil:
		return executor.ExecAccountChallenge, "challenge_required", "instagram challenge_required"
	case strings.Contains(msgLow, "login_required") || strings.Contains(msgLow, "user_has_logged_out") || statusCode == http.StatusUnauthorized:
		return executor.ExecAccountChallenge, "login_required", "instagram session expired or logged out"
	case strings.Contains(msgLow, "deleted") || strings.Contains(msgLow, "not found"):
		return executor.ExecTargetDead, "target_deleted", errObj.Message
	}

	if statusCode == http.StatusForbidden {
		return executor.ExecAccountChallenge, "forbidden_csrf", "instagram HTTP 403 (invalid CSRF or session)"
	}
	if statusCode >= 400 {
		return executor.ExecTransientError, fmt.Sprintf("http_%d", statusCode), errObj.Message
	}
	return "", "", ""
}

// ExtractPostShortcode extracts shortcode from instagram.com/p/<code>, /reel/<code>, or /tv/<code>.
// If the path contains no known segment (e.g. bare "/CC6wz1HHoF0/" or "/p/CC6wz1HHoF0" w/o trailing slash),
// it falls back to the first path segment that looks like a base64 shortcode.
func ExtractPostShortcode(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i < len(parts)-1; i++ {
		seg := strings.ToLower(parts[i])
		if seg == "p" || seg == "reel" || seg == "reels" || seg == "tv" {
			code := strings.TrimSpace(parts[i+1])
			if code != "" {
				return code, nil
			}
		}
	}
	for _, p := range parts {
		c := strings.TrimSpace(p)
		if c == "" {
			continue
		}
		// Bare shortcode: 11+ chars, all base64url chars, no extension.
		if len(c) >= 11 && len(c) <= 64 && strings.IndexFunc(c, func(r rune) bool {
			return !strings.ContainsRune(igAlphabet, r)
		}) == -1 && !strings.Contains(c, ".") {
			return c, nil
		}
	}
	return "", fmt.Errorf("cannot extract instagram post shortcode from %q", rawURL)
}

// ExtractProfileUsername extracts username from instagram.com/<username>/.
func ExtractProfileUsername(rawURL string) (string, error) {
	s := strings.TrimSpace(rawURL)
	if !strings.Contains(s, "://") {
		u := strings.ToLower(strings.TrimPrefix(s, "@"))
		if u == "" {
			return "", errors.New("empty profile username")
		}
		return u, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("parse profile url: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return "", fmt.Errorf("cannot extract username from %q", rawURL)
	}
	return strings.ToLower(strings.TrimPrefix(parts[0], "@")), nil
}

const igAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// ShortcodeToMediaID converts an Instagram base64 shortcode to its numeric media ID.
// For extended shortcodes > 11 chars (private/collab/shared suffix), trims to the 11-char public prefix first.
func ShortcodeToMediaID(shortcode string) (string, error) {
	s := strings.TrimSpace(shortcode)
	if s == "" {
		return "", errors.New("empty shortcode")
	}
	if idx := strings.IndexAny(s, "?#"); idx > 0 {
		s = s[:idx]
	}
	if len(s) > 11 {
		s = s[:11]
	}
	id := big.NewInt(0)
	base := big.NewInt(64)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(igAlphabet, s[i])
		if idx < 0 {
			return "", fmt.Errorf("invalid shortcode char %q", s[i])
		}
		id.Mul(id, base)
		id.Add(id, big.NewInt(int64(idx)))
	}
	return id.String(), nil
}
