package account

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// IGCookies holds normalized Instagram session cookies extracted from any import format.
type IGCookies struct {
	SessionID string            `json:"sessionid"`
	CSRFToken string            `json:"csrftoken"`
	DSUserID  string            `json:"ds_user_id"`
	MID       string            `json:"mid,omitempty"`
	IGDID     string            `json:"ig_did,omitempty"`
	RUR       string            `json:"rur,omitempty"`
	Extra     map[string]string `json:"extra,omitempty"`
}

// Clone returns a deep copy of IGCookies.
func (c *IGCookies) Clone() *IGCookies {
	if c == nil {
		return nil
	}
	cp := *c
	if len(c.Extra) > 0 {
		cp.Extra = make(map[string]string, len(c.Extra))
		for k, v := range c.Extra {
			cp.Extra[k] = v
		}
	}
	return &cp
}

// ParseIGCookies parses raw cookie header strings, EditThisCookie/Playwright JSON arrays, or JSON key-value maps.
// It automatically extracts ds_user_id, csrftoken, and sessionid.
func ParseIGCookies(raw string) (*IGCookies, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("cookie string is empty")
	}

	kv := make(map[string]string)

	if strings.HasPrefix(s, "[") {
		var arr []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal([]byte(s), &arr); err != nil {
			return nil, fmt.Errorf("invalid cookie JSON array: %w", err)
		}
		for _, item := range arr {
			if k := strings.TrimSpace(item.Name); k != "" {
				kv[strings.ToLower(k)] = strings.TrimSpace(item.Value)
			}
		}
	} else if strings.HasPrefix(s, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(s), &obj); err != nil {
			return nil, fmt.Errorf("invalid cookie JSON object: %w", err)
		}
		for k, v := range obj {
			if str, ok := v.(string); ok {
				kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(str)
			}
		}
		if extraObj, ok := obj["extra"].(map[string]any); ok {
			for k, v := range extraObj {
				if str, ok := v.(string); ok {
					kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(str)
				}
			}
		}
	} else {
		// Standard Cookie header string: "sessionid=...; csrftoken=...; ds_user_id=..."
		for _, part := range strings.Split(s, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			idx := strings.IndexByte(p, '=')
			if idx <= 0 {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(p[:idx]))
			v := strings.Trim(strings.TrimSpace(p[idx+1:]), `"`)
			kv[k] = v
		}
	}

	c := &IGCookies{
		SessionID: kv["sessionid"],
		CSRFToken: kv["csrftoken"],
		DSUserID:  kv["ds_user_id"],
		MID:       kv["mid"],
		IGDID:     kv["ig_did"],
		RUR:       kv["rur"],
		Extra:     make(map[string]string),
	}

	// Auto-extract ds_user_id from sessionid prefix (<numeric_id>%3A... or <numeric_id>:...) if missing.
	if c.DSUserID == "" && c.SessionID != "" {
		decoded := c.SessionID
		if u, err := url.QueryUnescape(c.SessionID); err == nil {
			decoded = u
		}
		if idx := strings.IndexByte(decoded, ':'); idx > 0 {
			prefix := decoded[:idx]
			if isAllDigits(prefix) {
				c.DSUserID = prefix
			}
		}
	}

	known := map[string]bool{
		"sessionid": true, "csrftoken": true, "ds_user_id": true,
		"mid": true, "ig_did": true, "rur": true,
	}
	for k, v := range kv {
		if !known[k] && v != "" {
			c.Extra[k] = v
		}
	}
	if len(c.Extra) == 0 {
		c.Extra = nil
	}

	if c.SessionID == "" {
		return nil, errors.New("missing required 'sessionid' in Instagram cookie")
	}
	if c.CSRFToken == "" {
		return nil, errors.New("missing required 'csrftoken' in Instagram cookie")
	}
	return c, nil
}

// MergeRawSetCookieHeaders parses HTTP Set-Cookie header lines and merges rotated cookies into c.
// Returns true if any cookie value changed.
func (c *IGCookies) MergeRawSetCookieHeaders(setCookieHeaders []string) bool {
	if c == nil || len(setCookieHeaders) == 0 {
		return false
	}
	// Use net/http's RFC6265 parser via synthetic response header
	h := http.Header{"Set-Cookie": setCookieHeaders}
	parsed := (&http.Response{Header: h}).Cookies()
	return c.MergeCookies(parsed)
}

// MergeCookies merges parsed *http.Cookie rotations (csrftoken, rur, sessionid, mid, ig_did, etc.) into c.
func (c *IGCookies) MergeCookies(cookies []*http.Cookie) bool {
	if c == nil || len(cookies) == 0 {
		return false
	}
	changed := false
	for _, ck := range cookies {
		if ck == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(ck.Name))
		val := strings.Trim(strings.TrimSpace(ck.Value), `"`)
		// Skip deletion/empty sentinel values (IG often sends empty/expired placeholder cookies on edge nodes).
		if name == "" || val == "" || strings.EqualFold(val, "deleted") || ck.MaxAge < 0 {
			continue
		}
		switch name {
		case "sessionid":
			if c.SessionID != val {
				c.SessionID = val
				changed = true
			}
		case "csrftoken":
			if c.CSRFToken != val {
				c.CSRFToken = val
				changed = true
			}
		case "ds_user_id":
			if c.DSUserID != val {
				c.DSUserID = val
				changed = true
			}
		case "mid":
			if c.MID != val {
				c.MID = val
				changed = true
			}
		case "ig_did":
			if c.IGDID != val {
				c.IGDID = val
				changed = true
			}
		case "rur":
			if c.RUR != val {
				c.RUR = val
				changed = true
			}
		default:
			if c.Extra == nil {
				c.Extra = make(map[string]string)
			}
			if c.Extra[name] != val {
				c.Extra[name] = val
				changed = true
			}
		}
	}
	return changed
}

// HeaderString builds a deterministic HTTP Cookie header.
func (c *IGCookies) HeaderString() string {
	parts := make([]string, 0, 8)
	if c.SessionID != "" {
		parts = append(parts, "sessionid="+c.SessionID)
	}
	if c.CSRFToken != "" {
		parts = append(parts, "csrftoken="+c.CSRFToken)
	}
	if c.DSUserID != "" {
		parts = append(parts, "ds_user_id="+c.DSUserID)
	}
	if c.MID != "" {
		parts = append(parts, "mid="+c.MID)
	}
	if c.IGDID != "" {
		parts = append(parts, "ig_did="+c.IGDID)
	}
	if c.RUR != "" {
		parts = append(parts, "rur="+c.RUR)
	}
	if len(c.Extra) > 0 {
		keys := make([]string, 0, len(c.Extra))
		for k := range c.Extra {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, k+"="+c.Extra[k])
		}
	}
	return strings.Join(parts, "; ")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
