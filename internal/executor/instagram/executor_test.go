package instagram_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/executor"
	"prsocial-fleet/internal/executor/instagram"
	"prsocial-fleet/internal/mock"
)

func TestInstagramExecutorLikeFollowAndGuards(t *testing.T) {
	igMock := mock.NewIGMockServer()
	defer igMock.Close()

	ex := instagram.NewExecutor(func() (string, bool) {
		return igMock.BaseURL(), true
	})
	ctx := context.Background()

	acct := executor.AccountRuntimeContext{
		AccountID:  1,
		Platform:   "instagram",
		Username:   "ig_tester",
		PlatformID: "123456",
		Cookies:    &account.IGCookies{SessionID: "123456:abc", CSRFToken: "csrf123", DSUserID: "123456"},
		TLSProfile: "chrome_131",
	}

	// 1. Verified like
	res := ex.Execute(ctx, executor.ExecRequest{
		OrderID: 10, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/p/CxYz123Ab/", Account: acct,
	})
	if res.Status != executor.ExecVerified || !res.VerifiedState {
		t.Fatalf("expected verified like, got %+v", res)
	}

	// 2. Verified follow
	res = ex.Execute(ctx, executor.ExecRequest{
		OrderID: 11, Platform: "instagram", Action: executor.ActionFollow,
		TargetURL: "https://www.instagram.com/target_creator/", Account: acct,
	})
	if res.Status != executor.ExecVerified || !res.VerifiedState {
		t.Fatalf("expected verified follow, got %+v", res)
	}

	// 3. Comment action MUST be rejected (service_not_for_software)
	res = ex.Execute(ctx, executor.ExecRequest{
		OrderID: 12, Platform: "instagram", Action: executor.ActionType("comment"),
		TargetURL: "https://www.instagram.com/p/CxYz123Ab/", Account: acct,
	})
	if res.Status != executor.ExecUnsupported || res.VerifiedState {
		t.Fatalf("comment must be rejected, got %+v", res)
	}

	// 4. Anti-false-report: HTTP 200 HTML login wall MUST NOT return ExecVerified!
	igMock.SetAccountFault("ig_tester", mock.IGFaultLoginWall)
	res = ex.Execute(ctx, executor.ExecRequest{
		OrderID: 13, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/p/CxYz123Ab/", Account: acct,
	})
	if res.Status != executor.ExecAccountChallenge || res.VerifiedState {
		t.Fatalf("HTML login wall must trigger ExecAccountChallenge, got %+v", res)
	}

	// 5. Dead target -> ExecTargetDead (so worker routes to /cancel, not /ignore)
	igMock.SetAccountFault("ig_tester", mock.IGFaultNone)
	igMock.SetTargetFault("DEADPOST1", mock.IGFaultTargetDead)
	res = ex.Execute(ctx, executor.ExecRequest{
		OrderID: 14, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/p/DEADPOST1/", Account: acct,
	})
	if res.Status != executor.ExecTargetDead || res.VerifiedState {
		t.Fatalf("dead target must trigger ExecTargetDead, got %+v", res)
	}

	// 6. Health check detects private account warning!
	igMock.SetAccountFault("ig_tester", mock.IGFaultPrivate)
	health := ex.CheckAccountHealth(ctx, acct)
	if !health.Alive || !health.IsPrivate || health.Status != "private_warning" {
		t.Fatalf("expected private_warning health result, got %+v", health)
	}

	// 7. Health check catches HTTP 302 login redirect on web_form_data!
	igMock.SetAccountFault("ig_tester", mock.IGFaultRedirectLogin)
	health302 := ex.CheckAccountHealth(ctx, acct)
	if health302.Alive || health302.Status != "logged_out" {
		t.Fatalf("expected logged_out on 302 login redirect, got %+v", health302)
	}

	// 8. feedback_required + spam=true -> ExecRateLimited (COOLDOWN, NOT challenge/banned)
	igMock.SetAccountFault("ig_tester", mock.IGFaultFeedbackSpam)
	resSpam := ex.Execute(ctx, executor.ExecRequest{
		OrderID: 15, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/p/CxYz123Ab/", Account: acct,
	})
	if resSpam.Status != executor.ExecRateLimited || resSpam.ErrorCode != "feedback_required" {
		t.Fatalf("feedback_required spam=true must return ExecRateLimited, got %+v", resSpam)
	}

	// 9. Private follow target -> ExecTargetDead (/cancel) BEFORE follow
	igMock.SetAccountFault("ig_tester", mock.IGFaultNone)
	igMock.SetTargetFault("private_target_user", mock.IGFaultPrivate)
	resPrivTarget := ex.Execute(ctx, executor.ExecRequest{
		OrderID: 16, Platform: "instagram", Action: executor.ActionFollow,
		TargetURL: "https://www.instagram.com/private_target_user/", Account: acct,
	})
	if resPrivTarget.Status != executor.ExecTargetDead || resPrivTarget.ErrorCode != "target_private" {
		t.Fatalf("private follow target must return ExecTargetDead, got %+v", resPrivTarget)
	}

	// 10. Follow returning outgoing_request=true (following=false) -> ExecTargetDead (/cancel)
	igMock.SetTargetFault("outgoing_only_user", mock.IGFaultOutgoingOnly)
	resOut := ex.Execute(ctx, executor.ExecRequest{
		OrderID: 17, Platform: "instagram", Action: executor.ActionFollow,
		TargetURL: "https://www.instagram.com/outgoing_only_user/", Account: acct,
	})
	if resOut.Status != executor.ExecTargetDead || resOut.ErrorCode != "target_private_request" {
		t.Fatalf("outgoing_request only follow must return ExecTargetDead, got %+v", resOut)
	}

	// 11. Extended shortcode > 11 chars trims cleanly to 11-char base64 prefix AND sends dynamic Referer + Content-Type
	idShort, err := instagram.ShortcodeToMediaID("CxYz123AbCd")
	if err != nil {
		t.Fatal(err)
	}
	idLong, err := instagram.ShortcodeToMediaID("CxYz123AbCdEXTRASECRET999")
	if err != nil || idLong != idShort {
		t.Fatalf("expected >11 char shortcode to trim to 11-char mediaID (%s), got %s err=%v", idShort, idLong, err)
	}
	resLong := ex.Execute(ctx, executor.ExecRequest{
		OrderID: 18, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/reel/CxYz123AbCdEXTRASECRET999/", Account: acct,
	})
	if resLong.Status != executor.ExecVerified || !resLong.VerifiedState {
		t.Fatalf("expected verified like on >11 char reel shortcode, got %+v", resLong)
	}
	hdrs := igMock.LastRequestHeaders()
	if hdrs.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatalf("expected form-urlencoded Content-Type on POST, got %q", hdrs.Get("Content-Type"))
	}
	if !strings.Contains(hdrs.Get("Referer"), "/reel/CxYz123AbCdEXTRASECRET999/") {
		t.Fatalf("expected dynamic reel Referer, got %q", hdrs.Get("Referer"))
	}
	if hdrs.Get("Sec-Fetch-Site") != "same-origin" || hdrs.Get("X-ASBD-ID") != "129477" || hdrs.Get("X-IG-WWW-Claim") != "0" {
		t.Fatalf("missing required Chrome/IG headers: %+v", hdrs)
	}
}

func TestSetCookieAndWWWClaimPersistenceCallback(t *testing.T) {
	igMock := mock.NewIGMockServer()
	defer igMock.Close()
	igMock.SetSessionRotation("rotated_csrf_777", "PRN_ROTATED", "hmac.AR_NEW_CLAIM_888")

	ex := instagram.NewExecutor(func() (string, bool) {
		return igMock.BaseURL(), true
	})

	var persistedCookies *account.IGCookies
	var persistedClaim string
	acct := executor.AccountRuntimeContext{
		AccountID:  99,
		Platform:   "instagram",
		Username:   "rotator_ig",
		Cookies:    &account.IGCookies{SessionID: "99:sess", CSRFToken: "initial_csrf", DSUserID: "99"},
		IGWWWClaim: "0",
		TLSProfile: "chrome_131",
		OnSessionUpdate: func(ctx context.Context, updatedCookies *account.IGCookies, updatedWWWClaim string) error {
			persistedCookies = updatedCookies
			persistedClaim = updatedWWWClaim
			return nil
		},
	}

	res := ex.Execute(context.Background(), executor.ExecRequest{
		OrderID: 20, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/p/CxYz123AbCd/", Account: acct,
	})
	if res.Status != executor.ExecVerified {
		t.Fatalf("expected verified like, got %+v", res)
	}
	if persistedCookies == nil || persistedCookies.CSRFToken != "rotated_csrf_777" || persistedCookies.RUR != "PRN_ROTATED" {
		t.Fatalf("rotated Set-Cookie not persisted: %+v", persistedCookies)
	}
	if persistedClaim != "hmac.AR_NEW_CLAIM_888" {
		t.Fatalf("x-ig-set-www-claim not persisted: got %q", persistedClaim)
	}
}

// TestProfileHTMLFallbackWhenWebProfileInfo404 verifies live Instagram 2026 behavior where
// /api/v1/users/web_profile_info/ returns 404 text/html and executor cleanly falls back to GET /{username}/ HTML hydration.
func TestProfileHTMLFallbackWhenWebProfileInfo404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/accounts/edit/web_form_data/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"form_data":{"first_name":"daddy mark"},"status":"ok"}`))
		case r.URL.Path == "/api/v1/users/web_profile_info/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Page Not Found • Instagram</title></head></html>`))
		case r.URL.Path == "/mark.is.myuncle/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><script>{"props":{"id":"68440029237","page_logging":{"params":{"profile_id":"68440029237"}}},"is_private":false}</script></html>`))
		case r.URL.Path == "/instagram/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><script>{"props":{"id":"25025320","page_logging":{"params":{"profile_id":"25025320"}}}}</script></html>`))
		case r.URL.Path == "/nonexistent_user/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><script>{"is_private":false}</script></html>`))
		case r.URL.Path == "/api/v1/web/friendships/25025320/follow/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","result":"following","friendship_status":{"following":true,"outgoing_request":false}}`))
		case r.URL.Path == "/api/v1/web/likes/429000/like/":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`<html>429 Too Many Requests</html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ex := instagram.NewExecutor(func() (string, bool) { return srv.URL, true })
	acct := executor.AccountRuntimeContext{
		AccountID:  4,
		Platform:   "instagram",
		Username:   "mark.is.myuncle",
		PlatformID: "68440029237",
		Cookies:    &account.IGCookies{SessionID: "68440029237:sess:1", CSRFToken: "csrf123", DSUserID: "68440029237"},
		TLSProfile: "chrome_133",
	}

	// 1. CheckAccountHealth must succeed (alive=true, is_private=false) despite web_profile_info 404 HTML!
	h := ex.CheckAccountHealth(context.Background(), acct)
	if !h.Alive || h.IsPrivate || h.PlatformID != "68440029237" || h.Status != "alive" {
		t.Fatalf("expected alive public account via HTML fallback, got %+v", h)
	}

	// 2. Follow must resolve @instagram -> 25025320 via HTML fallback and succeed!
	fRes := ex.Execute(context.Background(), executor.ExecRequest{
		OrderID: 301, Platform: "instagram", Action: executor.ActionFollow,
		TargetURL: "https://www.instagram.com/instagram/", Account: acct,
	})
	if fRes.Status != executor.ExecVerified || !fRes.VerifiedState || fRes.TargetID != "25025320" {
		t.Fatalf("expected verified follow via HTML fallback, got %+v", fRes)
	}

	// 3. Follow on non-existent user must cleanly return ExecTargetDead (NOT logged_out!)
	deadRes := ex.Execute(context.Background(), executor.ExecRequest{
		OrderID: 302, Platform: "instagram", Action: executor.ActionFollow,
		TargetURL: "https://www.instagram.com/nonexistent_user/", Account: acct,
	})
	if deadRes.Status != executor.ExecTargetDead {
		t.Fatalf("expected ExecTargetDead for nonexistent user, got %+v", deadRes)
	}
}

// TestLikeGraphQLFallbackWhenLegacyReturns404HTML verifies that when the legacy REST like endpoint
// returns 404 text/html (IG 2026 behavior), the executor falls back to the GraphQL mutation and succeeds.
func TestLikeGraphQLFallbackWhenLegacyReturns404HTML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/accounts/edit/web_form_data/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"form_data":{"first_name":"tester"},"status":"ok"}`))
		case r.URL.Path == "/api/v1/users/web_profile_info/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Page Not Found • Instagram</title></head></html>`))
		case r.URL.Path == "/api/graphql" || r.URL.Path == "/graphql/query":
			// GraphQL mutation for like: return success JSON
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","like":{"status":"ok"}}`))
		case strings.Contains(r.URL.Path, "/api/v1/web/likes/"):
			// Legacy like endpoint: return 404 HTML (IG 2026 behavior)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Page Not Found • Instagram</title></head></html>`))
		case r.URL.Path == "/graphql_tester/" || r.URL.Path == "/":
			// Profile/home page HTML: must match reHTMLDTSG and reHTMLLSD regex patterns
			// Regex expects: "DTSGInitialData"\s*,\s*\[\]\s*,\s*\{"token"\s*:\s*"([^"]+)"
			// Regex expects: "LSD"\s*,\s*\[\]\s*,\s*\{"token"\s*:\s*"([^"]+)"
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><script>
				"DTSGInitialData",[],{"token":"TEST_DTSG_TOKEN_12345"};
				"LSD",[],{"token":"TEST_LSD_TOKEN_67890"};
			</script></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ex := instagram.NewExecutor(func() (string, bool) { return srv.URL, true })
	acct := executor.AccountRuntimeContext{
		AccountID:  5,
		Platform:   "instagram",
		Username:   "graphql_tester",
		PlatformID: "99999",
		Cookies:    &account.IGCookies{SessionID: "99999:sess:1", CSRFToken: "csrf999", DSUserID: "99999"},
		TLSProfile: "chrome_133",
	}

	res := ex.Execute(context.Background(), executor.ExecRequest{
		OrderID: 401, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/p/CC6wz1HHoF0/", Account: acct,
	})
	if res.Status != executor.ExecVerified || !res.VerifiedState {
		t.Fatalf("expected verified like via GraphQL fallback, got %+v", res)
	}
	if res.TargetID == "" {
		t.Fatalf("expected non-empty TargetID from GraphQL fallback, got %+v", res)
	}
}

// TestNoUndoEndpointsInInstagramExecutor statically verifies zero unlike/unfollow codepaths exist.
func TestNoUndoEndpointsInInstagramExecutor(t *testing.T) {
	b, err := os.ReadFile("executor.go")
	if err != nil {
		t.Fatal(err)
	}
	src := strings.ToLower(string(b))
	for _, forbidden := range []string{"/unlike/", "/unfollow/", "func unlike", "func unfollow"} {
		if strings.Contains(src, forbidden) {
			t.Fatalf("FORBIDDEN undo code %q detected in instagram executor", forbidden)
		}
	}
}

// TestSessionInvalidationOn302HashRedirect verifies that HTTP 302 -> /# accompanied by
// Set-Cookie: sessionid="" (Max-Age=0/expired) is classified as logged_out / ExecAccountChallenge,
// NOT Alive=true or ExecTransientError.
func TestSessionInvalidationOn302HashRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:   "sessionid",
			Value:  "",
			Path:   "/",
			MaxAge: -1,
		})
		w.Header().Set("Location", "https://www.instagram.com/#")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	ex := instagram.NewExecutor(func() (string, bool) { return srv.URL, true })
	acct := executor.AccountRuntimeContext{
		AccountID:  5,
		Platform:   "instagram",
		Username:   "dead_session_user",
		PlatformID: "12345",
		Cookies:    &account.IGCookies{SessionID: "12345:dead:1", CSRFToken: "csrf123", DSUserID: "12345"},
		TLSProfile: "chrome_131",
	}

	health := ex.CheckAccountHealth(context.Background(), acct)
	if health.Alive || health.Status != "logged_out" {
		t.Fatalf("expected logged_out on 302/# with deleted sessionid, got %+v", health)
	}

	followRes := ex.Execute(context.Background(), executor.ExecRequest{
		OrderID: 501, Platform: "instagram", Action: executor.ActionFollow,
		TargetURL: "https://www.instagram.com/target_user/", Account: acct,
	})
	if followRes.Status != executor.ExecAccountChallenge || followRes.ErrorCode != "login_required" {
		t.Fatalf("expected ExecAccountChallenge(login_required) on 302/# with deleted sessionid, got %+v", followRes)
	}
}

// TestLikeGraphQL404FallsBackToREST verifies that when /graphql/query returns 404 HTML
// (or 400 execution error), executeLike falls back to REST instead of falsely returning ExecTargetDead.
func TestLikeGraphQL404FallsBackToREST(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/graphql_fallback_tester/" || r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><script>
				"DTSGInitialData",[],{"token":"TEST_DTSG_123"};
				"LSD",[],{"token":"TEST_LSD_456"};
			</script></html>`))
		case r.URL.Path == "/api/graphql" || r.URL.Path == "/graphql/query":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><title>Page Not Found</title></html>`))
		case strings.Contains(r.URL.Path, "/api/v1/web/likes/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ex := instagram.NewExecutor(func() (string, bool) { return srv.URL, true })
	acct := executor.AccountRuntimeContext{
		AccountID:  6,
		Platform:   "instagram",
		Username:   "graphql_fallback_tester",
		PlatformID: "77777",
		Cookies:    &account.IGCookies{SessionID: "77777:sess:1", CSRFToken: "csrf777", DSUserID: "77777"},
		TLSProfile: "chrome_131",
	}

	res := ex.Execute(context.Background(), executor.ExecRequest{
		OrderID: 502, Platform: "instagram", Action: executor.ActionLike,
		TargetURL: "https://www.instagram.com/p/CC6wz1HHoF0/", Account: acct,
	})
	if res.Status != executor.ExecVerified || !res.VerifiedState {
		t.Fatalf("expected verified like via REST fallback when GraphQL returns 404, got %+v", res)
	}
}

