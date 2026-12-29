package main

import (
	"fmt"
	"io"
	"os"

	fhttp "github.com/bogdanfinn/fhttp"

	"prsocial-fleet/internal/account"
)

func main() {
	raw := os.Getenv("IG_COOKIE_TEST")
	if raw == "" {
		fmt.Println("set IG_COOKIE_TEST env var with the cookie string")
		os.Exit(1)
	}

	cookies, err := account.ParseIGCookies(raw)
	if err != nil {
		fmt.Println("PARSE ERROR:", err)
		os.Exit(1)
	}
	fmt.Printf("Parsed OK: ds_user_id=%s | sessionid=%s… | csrftoken=%s… | mid=%s | ig_did=%s | extras=%v\n",
		cookies.DSUserID, trunc(cookies.SessionID, 18), trunc(cookies.CSRFToken, 14), cookies.MID, cookies.IGDID, cookies.Extra)

	client, spec, err := account.NewStickyTLSClient("chrome_131", "", 25)
	if err != nil {
		fmt.Println("CLIENT ERROR:", err)
		os.Exit(1)
	}
	fmt.Printf("Using TLS profile: %s (UA: %s)\n\n", spec.Name, spec.UserAgent)

	do := func(label, url, referer string) {
		req, _ := fhttp.NewRequest("GET", url, nil)
		req.Header = fhttp.Header{
			"user-agent":         {spec.UserAgent},
			"sec-ch-ua":          {spec.SecCHUA},
			"sec-ch-ua-mobile":   {"?0"},
			"sec-ch-ua-platform": {spec.Platform},
			"accept":             {"*/*"},
			"accept-language":    {"en-US,en;q=0.9"},
			"x-csrftoken":        {cookies.CSRFToken},
			"x-ig-app-id":        {"936619743392459"},
			"x-ig-www-claim":     {"0"},
			"sec-fetch-site":     {"same-origin"},
			"sec-fetch-mode":     {"cors"},
			"sec-fetch-dest":     {"empty"},
			"referer":            {referer},
			"cookie":             {cookies.HeaderString()},
		}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("[%s] %s\n  REQUEST ERROR: %v\n\n", label, url, err)
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		verdict := "???"
		switch {
		case resp.StatusCode == 200:
			verdict = "VALID SESSION (HTTP 200)"
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			verdict = "REDIRECT (likely session expired -> login)"
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			verdict = "UNAUTHORIZED/FORBIDDEN (session invalid)"
		default:
			verdict = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		fmt.Printf("[%s] %s\n  -> %s | Location=%q\n  body: %s\n\n", label, url, verdict, resp.Header.Get("Location"), trunc(string(body), 260))
	}

	do("web_form_data (auth)", "https://www.instagram.com/api/v1/accounts/edit/web_form_data/", "https://www.instagram.com/accounts/edit/")
	do("current_user (auth)", "https://www.instagram.com/api/v1/accounts/current_user/", "https://www.instagram.com/")
	do("web_profile_info (public)", "https://www.instagram.com/api/v1/users/web_profile_info/?username=elephant.66648479", "https://www.instagram.com/elephant.66648479/")
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
