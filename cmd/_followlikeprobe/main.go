package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"

	"prsocial-fleet/internal/account"
	"prsocial-fleet/internal/core"
)

const (
	igWebAppID = "936619743392459"
	igASBDID   = "129477"
)

// trunc shortens a string for display.
func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func main() {
	ctx := context.Background()
	cfg, err := core.LoadBootstrapConfig(".env")
	if err != nil {
		fmt.Println("config:", err)
		os.Exit(1)
	}
	keyBytes, err := core.ParseMasterKey(cfg.VaultMasterKeyRaw)
	if err != nil {
		fmt.Println("vault key:", err)
		os.Exit(1)
	}
	vault, err := core.NewVault(keyBytes, 1)
	if err != nil {
		fmt.Println("vault:", err)
		os.Exit(1)
	}
	st, err := core.OpenStore(cfg.DBPath, vault, nil)
	if err != nil {
		fmt.Println("store:", err)
		os.Exit(1)
	}
	defer st.Close()

	acc, err := st.GetAccount(ctx, 5)
	if err != nil {
		fmt.Println("get account:", err)
		os.Exit(1)
	}
	plain, err := vault.DecryptBytes(acc.CookiesEnc)
	if err != nil {
		fmt.Println("decrypt cookies:", err)
		os.Exit(1)
	}
	var cookies account.IGCookies
	if err := json.Unmarshal(plain, &cookies); err != nil {
		fmt.Println("unmarshal cookies:", err)
		os.Exit(1)
	}
	fmt.Printf("Account @%s ds_user_id=%s csrf=%s\n\n", acc.Username, cookies.DSUserID, trunc(cookies.CSRFToken, 14))

	client, spec, err := account.NewStickyTLSClient("chrome_131", "", 25)
	if err != nil {
		fmt.Println("client:", err)
		os.Exit(1)
	}
	claim := strings.TrimSpace(acc.IGWWWClaim)
	if claim == "" {
		claim = "0"
	}
	base := "https://www.instagram.com"

	// --- probe 1: follow GraphQL mutation (usePolarisFollowUserFollowMutation) ---
	fmt.Println("=== FOLLOW mutation (PolarisAPIFollowUserFollowMutation) ===")
	followVars, _ := json.Marshal(map[string]any{"user_id": "14599924282"}) // self as target for a safe probe
	followForm := url.Values{}
	followForm.Set("av", cookies.DSUserID)
	followForm.Set("__d", "www")
	followForm.Set("__user", "0")
	followForm.Set("__a", "1")
	followForm.Set("fb_api_caller_class", "RelayModern")
	followForm.Set("fb_api_req_friendly_name", "PolarisAPIFollowUserFollowMutation")
	followForm.Set("variables", string(followVars))
	followForm.Set("server_timestamps", "true")
	followForm.Set("doc_id", "24970699335869161") // known follow doc_id; will also report if wrong
	freq, _ := fhttp.NewRequest("POST", base+"/graphql/query", strings.NewReader(followForm.Encode()))
	freq.Header = fhttp.Header{
		"content-type":       {"application/x-www-form-urlencoded"},
		"user-agent":         {spec.UserAgent},
		"x-csrftoken":        {cookies.CSRFToken},
		"x-ig-app-id":        {igWebAppID},
		"x-asbd-id":          {igASBDID},
		"x-ig-www-claim":     {claim},
		"x-fb-friendly-name": {"PolarisAPIFollowUserFollowMutation"},
		"x-requested-with":   {"XMLHttpRequest"},
		"accept":             {"*/*"},
		"origin":             {base},
		"referer":            {base + "/"},
		"cookie":             {cookies.HeaderString()},
	}
	fresp, ferr := client.Do(freq)
	if ferr != nil {
		fmt.Println("follow request error:", ferr)
	} else {
		b, _ := io.ReadAll(io.LimitReader(fresp.Body, 1<<20))
		fresp.Body.Close()
		fmt.Printf("FOLLOW -> HTTP %d | ct=%s | Location=%q\n", fresp.StatusCode, fresp.Header.Get("Content-Type"), fresp.Header.Get("Location"))
		fmt.Printf("FOLLOW body(400): %s\n\n", trunc(string(b), 400))
	}

	// --- probe 2: like GraphQL mutation (PolarisAPILikePostMutation) ---
	fmt.Println("=== LIKE mutation (PolarisAPILikePostMutation) ===")
	likeVars, _ := json.Marshal(map[string]any{"media_id": "589603005708869725"}) // known test media
	likeForm := url.Values{}
	likeForm.Set("av", cookies.DSUserID)
	likeForm.Set("__d", "www")
	likeForm.Set("__user", "0")
	likeForm.Set("__a", "1")
	likeForm.Set("fb_api_caller_class", "RelayModern")
	likeForm.Set("fb_api_req_friendly_name", "PolarisAPILikePostMutation")
	likeForm.Set("variables", string(likeVars))
	likeForm.Set("server_timestamps", "true")
	likeForm.Set("doc_id", "1949556328606606") // known like doc_id from earlier probe
	lreq, _ := fhttp.NewRequest("POST", base+"/graphql/query", strings.NewReader(likeForm.Encode()))
	lreq.Header = fhttp.Header{
		"content-type":       {"application/x-www-form-urlencoded"},
		"user-agent":         {spec.UserAgent},
		"x-csrftoken":        {cookies.CSRFToken},
		"x-ig-app-id":        {igWebAppID},
		"x-asbd-id":          {igASBDID},
		"x-ig-www-claim":     {claim},
		"x-fb-friendly-name": {"PolarisAPILikePostMutation"},
		"x-requested-with":   {"XMLHttpRequest"},
		"accept":             {"*/*"},
		"origin":             {base},
		"referer":            {base + "/"},
		"cookie":             {cookies.HeaderString()},
	}
	lresp, lerr := client.Do(lreq)
	if lerr != nil {
		fmt.Println("like request error:", lerr)
	} else {
		b, _ := io.ReadAll(io.LimitReader(lresp.Body, 1<<20))
		lresp.Body.Close()
		fmt.Printf("LIKE -> HTTP %d | ct=%s | Location=%q\n", lresp.StatusCode, lresp.Header.Get("Content-Type"), lresp.Header.Get("Location"))
		fmt.Printf("LIKE body(400): %s\n\n", trunc(string(b), 400))
	}

	// --- probe 3: web_profile_info for a known public profile ---
	fmt.Println("=== web_profile_info (public visibility check) ===")
	piURL := base + "/api/v1/users/web_profile_info/?username=instagram"
	pireq, _ := fhttp.NewRequest("GET", piURL, nil)
	pireq.Header = fhttp.Header{
		"user-agent":     {spec.UserAgent},
		"x-ig-app-id":    {igWebAppID},
		"x-csrftoken":    {cookies.CSRFToken},
		"accept":         {"*/*"},
		"referer":        {base + "/"},
		"cookie":         {cookies.HeaderString()},
		"x-requested-with": {"XMLHttpRequest"},
	}
	piresp, perr := client.Do(pireq)
	if perr != nil {
		fmt.Println("profile request error:", perr)
	} else {
		b, _ := io.ReadAll(io.LimitReader(piresp.Body, 1<<20))
		piresp.Body.Close()
		fmt.Printf("PROFILE -> HTTP %d | ct=%s | Location=%q\n", piresp.StatusCode, piresp.Header.Get("Content-Type"), piresp.Header.Get("Location"))
		fmt.Printf("PROFILE body(300): %s", trunc(string(b), 300))
		fmt.Println()
	}

	// --- probe 4: profile PAGE HTML (what resolveProfile's fallback fetches) ---
	fmt.Println("=== profile PAGE HTML (GET /{username}/ browser navigate headers) ===")
	for _, u := range []string{"edgar_cente", "lovinggrey", "instagram"} {
		pageURL := base + "/" + u + "/"
		preq, _ := fhttp.NewRequest("GET", pageURL, nil)
		preq.Header = fhttp.Header{
			"sec-ch-ua":                 {spec.SecCHUA},
			"sec-ch-ua-mobile":          {"?0"},
			"sec-ch-ua-platform":        {spec.Platform},
			"upgrade-insecure-requests": {"1"},
			"user-agent":                {spec.UserAgent},
			"accept":                    {"text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"},
			"sec-fetch-site":            {"same-origin"},
			"sec-fetch-mode":            {"navigate"},
			"sec-fetch-dest":            {"document"},
			"referer":                   {base + "/"},
			"accept-language":           {"en-US,en;q=0.9"},
			"cookie":                    {cookies.HeaderString()},
		}
		pres, perr := client.Do(preq)
		if perr != nil {
			fmt.Printf("PAGE /%s/ -> ERROR: %v", u, perr)
			fmt.Println()
			continue
		}
		pb, _ := io.ReadAll(io.LimitReader(pres.Body, 512<<10))
		pres.Body.Close()
		loc := pres.Header.Get("Location")
		ct := pres.Header.Get("Content-Type")
		fmt.Printf("PAGE /%s/ -> HTTP %d | ct=%s | Location=%q | bodyLen=%d", u, pres.StatusCode, ct, loc, len(pb))
		fmt.Println()
		if pres.StatusCode >= 300 && pres.StatusCode < 400 && loc == "" {
			fmt.Println("  3xx with EMPTY Location header")
		}
		if strings.Contains(ct, "text/html") && len(pb) > 0 {
			s := string(pb)
			for _, marker := range []string{"profile_id", "user_id", "is_private", "Page Not Found", "accounts/login", "_sharedData"} {
				if strings.Contains(s, marker) {
					fmt.Printf("  marker present: %s", marker)
					fmt.Println()
				}
			}
		}
		fmt.Println()
	}
}