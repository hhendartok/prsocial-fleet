package account_test

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"testing"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/core"
)

func TestParseIGCookiesAutoExtract(t *testing.T) {
	// Raw header with ds_user_id omitted -> auto-extract from sessionid prefix!
	c, err := account.ParseIGCookies("sessionid=1234567890%3Aabcdef1234%3A27; csrftoken=csrf_xyz99; mid=Y12345")
	if err != nil {
		t.Fatalf("ParseIGCookies header: %v", err)
	}
	if c.DSUserID != "1234567890" || c.CSRFToken != "csrf_xyz99" {
		t.Fatalf("unexpected extracted cookies: %+v", c)
	}

	// Browser JSON array format
	c2, err := account.ParseIGCookies(`[{"name":"sessionid","value":"987654:tok"},{"name":"csrftoken","value":"c2"},{"name":"ds_user_id","value":"987654"}]`)
	if err != nil || c2.DSUserID != "987654" || c2.CSRFToken != "c2" {
		t.Fatalf("ParseIGCookies JSON array failed: %+v err=%v", c2, err)
	}
}

func TestParseProxyStringAndBulkImport(t *testing.T) {
	p, err := account.ParseProxyString("198.51.100.10:8080:proxyuser:proxypass")
	if err != nil || p.Host != "198.51.100.10" || p.Port != 8080 || p.User != "proxyuser" || p.Pass != "proxypass" {
		t.Fatalf("ParseProxyString failed: %+v err=%v", p, err)
	}

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := core.NewVault(key, 1)
	st, err := core.OpenStore(filepath.Join(t.TempDir(), "acc.db"), v, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := account.NewManager(st, nil)
	raw := `
@worker_alpha|sessionid=111222%3Aaaa%3A1; csrftoken=csrfA|198.51.100.10:8080:u1:p1|US|2
worker_beta|sessionid=333444%3Abbb%3A1; csrftoken=csrfB||ID|14
`
	res := mgr.BulkImport(context.Background(), raw, false)
	if len(res) != 2 || !res[0].OK || !res[1].OK {
		t.Fatalf("bulk import failed: %+v", res)
	}
	if res[0].PlatformID != "111222" || res[1].PlatformID != "333444" {
		t.Fatalf("ds_user_id auto-extraction failed: %+v", res)
	}

	accAlpha, err := st.GetAccount(context.Background(), res[0].AccountID)
	if err != nil || accAlpha.LocalStatus != "PENDING_CONFIRM" || !accAlpha.IGWarmup || accAlpha.ProxyID == nil {
		t.Fatalf("unexpected alpha account: %+v err=%v", accAlpha, err)
	}
	// Verify warmup 50% cap
	caps := mgr.ComputeEffectiveCaps(*accAlpha, st.GetSettings())
	if !caps.WarmupActive || caps.LikeHourCap > st.GetSettings().LikeHourCap/2 {
		t.Fatalf("expected 50%% warmup cap, got %+v", caps)
	}
}

func TestTLSClientPoolReuseAndInvalidation(t *testing.T) {
	pool := account.NewClientPool()

	c1, _, err := pool.GetOrCreate(42, "chrome_131", "http://127.0.0.1:8881", 15)
	if err != nil {
		t.Fatalf("GetOrCreate 1: %v", err)
	}
	if c1.GetCookieJar() != nil {
		t.Fatal("internal tls-client cookie jar MUST be nil (cookies managed via encrypted vault)")
	}
	if c1.GetFollowRedirect() {
		t.Fatal("follow redirect MUST be disabled to catch HTTP 302 login/challenge redirects")
	}

	// Same account + same proxy -> exact pooled client reused
	c2, _, err := pool.GetOrCreate(42, "chrome_131", "http://127.0.0.1:8881", 15)
	if err != nil {
		t.Fatalf("GetOrCreate 2: %v", err)
	}
	if c1 != c2 {
		t.Fatal("expected pooled tls-client instance to be reused for identical profile+proxy")
	}

	// Proxy changed -> old client invalidated and fresh client created
	c3, _, err := pool.GetOrCreate(42, "chrome_131", "http://127.0.0.1:8882", 15)
	if err != nil {
		t.Fatalf("GetOrCreate 3: %v", err)
	}
	if c3 == c1 {
		t.Fatal("expected new tls-client instance when proxy URL changed")
	}
	if pool.Size() != 1 {
		t.Fatalf("expected pool size 1, got %d", pool.Size())
	}

	// Explicit invalidation hook (e.g. account patched/deleted from Dashboard)
	pool.Invalidate(42)
	if pool.Size() != 0 {
		t.Fatalf("expected pool size 0 after Invalidate, got %d", pool.Size())
	}
}

func TestMergeSetCookiesAndPersistSession(t *testing.T) {
	c, err := account.ParseIGCookies("sessionid=101010%3Ainit%3A1; csrftoken=old_csrf; rur=old_rur")
	if err != nil {
		t.Fatal(err)
	}
	changed := c.MergeRawSetCookieHeaders([]string{
		"csrftoken=rotated_csrf_999; Path=/; Secure",
		"rur=PRN; Path=/; HttpOnly; Secure",
		"sessionid=; Max-Age=-1; Path=/", // deletion sentinel must not blank out valid sessionid
	})
	if !changed {
		t.Fatal("expected MergeRawSetCookieHeaders to detect changes")
	}
	if c.CSRFToken != "rotated_csrf_999" || c.RUR != "PRN" || c.SessionID != "101010%3Ainit%3A1" {
		t.Fatalf("unexpected merged cookies: %+v", c)
	}
}
