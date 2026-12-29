package instagram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/core"
	"prsocial-fleet/internal/executor"
)

const (
	// Current 2026 Instagram Web Relay persisted mutation doc_ids (auto-refreshed from public CDN bundles every 6h).
	defaultLikePostDocID   = "28051398997871885"
	defaultFollowUserDocID = "30480713304862233"

	likePostOpName   = "PolarisAPILikePostMutation"
	followUserOpName = "usePolarisFollowUserFollowMutation"
	// botprsocial-proven modern follow mutation name (Instagram 2026 Relay).
	followUserOpNameAlt = "usePolarisFollowMutation"

	docIDCacheTTL      = 6 * time.Hour
	pageTokensCacheTTL = 30 * time.Minute
)

var (
	reBundleJS = regexp.MustCompile(`https://static\.cdninstagram\.com/rsrc\.php/[^"'\s\\<>]+\.js[^"'\s\\<>]*`)
	reRelayDoc = regexp.MustCompile(`__d\("([^"]+_instagramRelayOperation)"[^"]*?exports="(\d{10,22})"`)
	// botprsocial-inspired broader doc_id fallback: (id|queryID|doc_id|exports) = "<digits>"
	reRelayDocAlt = regexp.MustCompile(`(?:id|queryID|doc_id|exports)\s*[:=]\s*["'](\d{15,20})["']`)
	// Broadened token extraction to match both DTSGInitData & DTSGInitialData and LSD variants.
	reHTMLDTSG    = regexp.MustCompile(`"DTSG(?:Init|Initial)Data"[^}]*?"token"\s*:\s*"([^"]+)"`)
	reHTMLLSD     = regexp.MustCompile(`"LSD"[^}]*?"token"\s*:\s*"([^"]+)"`)
	reHTMLJazoest = regexp.MustCompile(`jazoest=(\d+)`)
	reHTMLASBD    = regexp.MustCompile(`"ASBD_ID"\s*:\s*"(\d+)"`)
)

type relayDocCache struct {
	mu          sync.RWMutex
	likeDocID   string
	followDocID string
	asbdID      string
	fetchedAt   time.Time
}

type igPageTokens struct {
	dtsg      string
	lsd       string
	jazoest   string
	fetchedAt time.Time
}

type pageTokenCache struct {
	mu     sync.RWMutex
	tokens map[int64]igPageTokens
}

func newRelayDocCache() *relayDocCache {
	return &relayDocCache{
		likeDocID:   defaultLikePostDocID,
		followDocID: defaultFollowUserDocID,
		asbdID:      igASBDID,
	}
}

func newPageTokenCache() *pageTokenCache {
	return &pageTokenCache{
		tokens: make(map[int64]igPageTokens),
	}
}

func computeJazoest(token string) string {
	sum := 0
	for i := 0; i < len(token); i++ {
		sum += int(token[i])
	}
	return "2" + strconv.Itoa(sum)
}

// GetDocIDs returns cached Relay persisted query doc_ids, refreshing them from public unauthenticated CDN bundles if stale.
func (c *relayDocCache) GetDocIDs(ctx context.Context, pool *account.ClientPool) (likeID, followID, asbdID string) {
	c.mu.RLock()
	fresh := !c.fetchedAt.IsZero() && time.Since(c.fetchedAt) < docIDCacheTTL
	likeID, followID, asbdID = c.likeDocID, c.followDocID, c.asbdID
	c.mu.RUnlock()
	if fresh {
		return likeID, followID, asbdID
	}

	// Best-effort refresh from public unauthenticated instagram.com home + static CDN bundles.
	refreshCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	discoveredLike, discoveredFollow, discoveredASBD := discoverLiveRelayDocIDs(refreshCtx, pool)

	c.mu.Lock()
	if discoveredLike != "" {
		c.likeDocID = discoveredLike
	}
	if discoveredFollow != "" {
		c.followDocID = discoveredFollow
	}
	if discoveredASBD != "" {
		c.asbdID = discoveredASBD
	}
	c.fetchedAt = time.Now()
	likeID, followID, asbdID = c.likeDocID, c.followDocID, c.asbdID
	c.mu.Unlock()
	return likeID, followID, asbdID
}

// ForceInvalidate marks doc_ids stale so the next GraphQL mutation re-discovers fresh IDs from CDN.
func (c *relayDocCache) ForceInvalidate() {
	c.mu.Lock()
	c.fetchedAt = time.Time{}
	c.mu.Unlock()
}

func discoverLiveRelayDocIDs(ctx context.Context, pool *account.ClientPool) (likeID, followID, asbdID string) {
	if pool == nil {
		return "", "", ""
	}
	client, spec, err := pool.GetOrCreate(0, "chrome_133", "", 15)
	if err != nil {
		return "", "", ""
	}
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, "https://www.instagram.com/", nil)
	if err != nil {
		return "", "", ""
	}
	req.Header = fhttp.Header{
		"user-agent":     {spec.UserAgent},
		"accept":         {"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
		"sec-fetch-mode": {"navigate"},
		"sec-fetch-dest": {"document"},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", ""
	}
	pb, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(pb) == 0 {
		return "", "", ""
	}
	html := strings.ReplaceAll(string(pb), `\/`, `/`)
	if m := reHTMLASBD.FindStringSubmatch(html); len(m) >= 2 {
		asbdID = m[1]
	}

	seen := make(map[string]bool)
	var urls []string
	for _, u := range reBundleJS.FindAllString(html, -1) {
		if !seen[u] {
			seen[u] = true
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return "", "", asbdID
	}

	// Scan static CDN JS bundles concurrently without cookies.
	hc := &http.Client{Timeout: 10 * time.Second}
	sem := make(chan struct{}, 20)
	var wg sync.WaitGroup
	var mu sync.Mutex
	scanCtx, cancelScan := context.WithCancel(ctx)
	defer cancelScan()

	for _, bundleURL := range urls {
		mu.Lock()
		done := likeID != "" && followID != ""
		mu.Unlock()
		if done || scanCtx.Err() != nil {
			break
		}
		bundleURL := bundleURL
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if scanCtx.Err() != nil {
				return
			}
			r, err := http.NewRequestWithContext(scanCtx, http.MethodGet, bundleURL, nil)
			if err != nil {
				return
			}
			res, err := hc.Do(r)
			if err != nil {
				return
			}
			b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
			res.Body.Close()
			s := string(b)
			if !strings.Contains(s, "_instagramRelayOperation") {
				return
			}
			for _, m := range reRelayDoc.FindAllStringSubmatch(s, -1) {
				opName, id := m[1], m[2]
				mu.Lock()
				switch opName {
				case likePostOpName + "_instagramRelayOperation":
					likeID = id
				case followUserOpName + "_instagramRelayOperation":
					followID = id
				}
				if likeID != "" && followID != "" {
					cancelScan()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return likeID, followID, asbdID
}

func (p *pageTokenCache) Get(accountID int64) (igPageTokens, bool) {
	p.mu.RLock()
	tok, ok := p.tokens[accountID]
	p.mu.RUnlock()
	if !ok || time.Since(tok.fetchedAt) > pageTokensCacheTTL || tok.dtsg == "" || tok.lsd == "" {
		return igPageTokens{}, false
	}
	return tok, true
}

func (p *pageTokenCache) Set(accountID int64, dtsg, lsd string) igPageTokens {
	t := igPageTokens{
		dtsg:      dtsg,
		lsd:       lsd,
		jazoest:   computeJazoest(lsd),
		fetchedAt: time.Now(),
	}
	p.mu.Lock()
	p.tokens[accountID] = t
	p.mu.Unlock()
	return t
}

func (p *pageTokenCache) Invalidate(accountID int64) {
	p.mu.Lock()
	delete(p.tokens, accountID)
	p.mu.Unlock()
}

// ensurePageTokens fetches fb_dtsg & lsd from an authenticated Instagram page HTML (never logged).
func (e *Executor) ensurePageTokens(ctx context.Context, cleanBase string, acct *executor.AccountRuntimeContext, isMock bool) (igPageTokens, bool, error) {
	if tok, ok := e.pageTokens.Get(acct.AccountID); ok {
		return tok, false, nil
	}
	// Fetch the account's own profile page or home page to obtain DTSGInitialData + LSD
	candidates := []string{
		fmt.Sprintf("%s/%s/", cleanBase, url.PathEscape(acct.Username)),
		cleanBase + "/",
	}
	for _, pageURL := range candidates {
		code, _, loc, body, sessDel, err := e.doIGPageRequest(ctx, pageURL, "https://www.instagram.com/", acct, isMock)
		if err != nil {
			continue
		}
		if sessDel {
			return igPageTokens{}, true, fmt.Errorf("instagram invalidated sessionid cookie (logged out)")
		}
		if code >= 300 && code < 400 {
			lowLoc := strings.ToLower(loc)
			if strings.Contains(lowLoc, "/accounts/login") || strings.Contains(lowLoc, "/challenge") || strings.Contains(lowLoc, "/checkpoint") {
				return igPageTokens{}, true, fmt.Errorf("redirected to login/challenge (%s)", core.Sanitize(loc))
			}
			continue
		}
		if code != http.StatusOK {
			continue
		}
		html := string(body)
		dtsg, lsd := "", ""
		if m := reHTMLDTSG.FindStringSubmatch(html); len(m) >= 2 {
			dtsg = m[1]
		}
		if m := reHTMLLSD.FindStringSubmatch(html); len(m) >= 2 {
			lsd = m[1]
		}
		if dtsg != "" && lsd != "" {
			return e.pageTokens.Set(acct.AccountID, dtsg, lsd), false, nil
		}
	}
	return igPageTokens{}, false, fmt.Errorf("could not extract Instagram web session tokens (fb_dtsg/lsd); session may require re-login or proxy")
}

// doIGGraphQL executes an Instagram Web Relay GraphQL mutation (`POST /graphql/query`) with full Chrome headers.
func (e *Executor) doIGGraphQL(ctx context.Context, cleanBase, friendlyName, docID string, variables map[string]any, referer string, acct *executor.AccountRuntimeContext, isMock bool) (statusCode int, contentType, location string, body []byte, sessionDeleted bool, err error) {
	tok, sessDel, err := e.ensurePageTokens(ctx, cleanBase, acct, isMock)
	if err != nil {
		return 0, "", "", nil, sessDel, err
	}
	varsJSON, err := json.Marshal(variables)
	if err != nil {
		return 0, "", "", nil, false, err
	}

	form := url.Values{}
	form.Set("av", acct.Cookies.DSUserID)
	form.Set("__d", "www")
	form.Set("__user", "0")
	form.Set("__a", "1")
	form.Set("fb_dtsg", tok.dtsg)
	form.Set("jazoest", tok.jazoest)
	form.Set("lsd", tok.lsd)
	form.Set("fb_api_caller_class", "RelayModern")
	form.Set("fb_api_req_friendly_name", friendlyName)
	form.Set("variables", string(varsJSON))
	form.Set("server_timestamps", "true")
	form.Set("doc_id", docID)
	encoded := form.Encode()

	gqlURL := cleanBase + "/graphql/query"
	if isMock {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, gqlURL, strings.NewReader(encoded))
		if reqErr != nil {
			return 0, "", "", nil, false, reqErr
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-CSRFToken", acct.Cookies.CSRFToken)
		req.Header.Set("X-IG-App-ID", igWebAppID)
		req.Header.Set("X-FB-Friendly-Name", friendlyName)
		req.Header.Set("X-FB-LSD", tok.lsd)
		req.Header.Set("Cookie", acct.Cookies.HeaderString())
		req.Header.Set("X-Mock-Account", acct.Username)
		c := &http.Client{
			Timeout: 15 * time.Second,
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
	req, reqErr := fhttp.NewRequestWithContext(ctx, http.MethodPost, gqlURL, strings.NewReader(encoded))
	if reqErr != nil {
		return 0, "", "", nil, false, reqErr
	}

	ua := acct.UserAgent
	if ua == "" {
		ua = spec.UserAgent
	}
	claim := strings.TrimSpace(acct.IGWWWClaim)
	if claim == "" {
		claim = "0"
	}
	_, _, asbd := e.docCache.GetDocIDs(ctx, e.pool)
	if asbd == "" {
		asbd = igASBDID
	}

	req.Header = fhttp.Header{
		"content-type":       {"application/x-www-form-urlencoded"},
		"sec-ch-ua":          {spec.SecCHUA},
		"sec-ch-ua-mobile":   {"?0"},
		"sec-ch-ua-platform": {spec.Platform},
		"user-agent":         {ua},
		"x-csrftoken":        {acct.Cookies.CSRFToken},
		"x-ig-app-id":        {igWebAppID},
		"x-asbd-id":          {asbd},
		"x-ig-www-claim":     {claim},
		"x-fb-friendly-name": {friendlyName},
		"x-fb-lsd":           {tok.lsd},
		"x-requested-with":   {"XMLHttpRequest"},
		"accept":             {"*/*"},
		"origin":             {"https://www.instagram.com"},
		"sec-fetch-site":     {"same-origin"},
		"sec-fetch-mode":     {"cors"},
		"sec-fetch-dest":     {"empty"},
		"referer":            {referer},
		"accept-language":    {"en-US,en;q=0.9"},
		"cookie":             {acct.Cookies.HeaderString()},
		fhttp.PHeaderOrderKey: {":method", ":authority", ":scheme", ":path"},
		fhttp.HeaderOrderKey: {
			"content-type", "sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform", "user-agent",
			"x-csrftoken", "x-ig-app-id", "x-asbd-id", "x-ig-www-claim", "x-fb-friendly-name",
			"x-fb-lsd", "x-requested-with", "accept", "origin", "sec-fetch-site",
			"sec-fetch-mode", "sec-fetch-dest", "referer", "accept-language", "cookie",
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
