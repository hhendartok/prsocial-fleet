package mock

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

type IGFault string

const (
	IGFaultNone              IGFault = ""
	IGFaultTargetDead        IGFault = "target_dead"
	IGFaultCheckpoint        IGFault = "checkpoint_required"
	IGFaultChallenge         IGFault = "challenge_required"
	IGFaultLoginWall         IGFault = "login_wall_html_200"
	IGFaultRedirectLogin     IGFault = "redirect_login_302"
	IGFaultRateLimited       IGFault = "rate_limited"
	IGFaultFeedbackSpam      IGFault = "feedback_required_spam"
	IGFaultPrivate           IGFault = "private_account"
	IGFaultOutgoingOnly      IGFault = "outgoing_request_only"
	IGFaultBanned            IGFault = "banned"
)

// IGMockServer simulates Instagram web HTTP endpoints for deterministic sandbox execution & QA.
type IGMockServer struct {
	mu            sync.Mutex
	server        *httptest.Server
	accountFaults map[string]IGFault
	targetFaults  map[string]IGFault
	likedByUser   map[string]map[string]bool
	followedBy    map[string]map[string]bool
	rotateCSRF    string
	rotateRUR     string
	rotateClaim   string
	lastHeaders   http.Header
	likeCount     int
	followCount   int
}

func NewIGMockServer() *IGMockServer {
	s := &IGMockServer{
		accountFaults: make(map[string]IGFault),
		targetFaults:  make(map[string]IGFault),
		likedByUser:   make(map[string]map[string]bool),
		followedBy:    make(map[string]map[string]bool),
	}
	s.server = httptest.NewServer(s.Handler())
	return s
}

func (s *IGMockServer) BaseURL() string {
	return s.server.URL
}

func (s *IGMockServer) Close() {
	if s.server != nil {
		s.server.Close()
	}
}

// SetSessionRotation configures Set-Cookie and x-ig-set-www-claim headers returned on every IG response.
func (s *IGMockServer) SetSessionRotation(newCSRF, newRUR, newWWWClaim string) {
	s.mu.Lock()
	s.rotateCSRF = newCSRF
	s.rotateRUR = newRUR
	s.rotateClaim = newWWWClaim
	s.mu.Unlock()
}

func (s *IGMockServer) LastRequestHeaders() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastHeaders == nil {
		return http.Header{}
	}
	return s.lastHeaders.Clone()
}

func (s *IGMockServer) SetAccountFault(username string, fault IGFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := strings.ToLower(strings.TrimSpace(username))
	if fault == IGFaultNone {
		delete(s.accountFaults, u)
	} else {
		s.accountFaults[u] = fault
	}
}

func (s *IGMockServer) ClearAccountFaults() {
	s.mu.Lock()
	s.accountFaults = make(map[string]IGFault)
	s.mu.Unlock()
}

func (s *IGMockServer) SetTargetFault(target string, fault IGFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fault == IGFaultNone {
		delete(s.targetFaults, target)
	} else {
		s.targetFaults[target] = fault
	}
}

func (s *IGMockServer) HasLikedURL(username, postURL string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := strings.ToLower(strings.TrimSpace(username))
	m := s.likedByUser[u]
	if len(m) == 0 {
		return false
	}
	for k := range m {
		if strings.Contains(postURL, k) || k == postURL {
			return true
		}
	}
	return len(m) > 0
}

func (s *IGMockServer) Stats() (likes, follows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.likeCount, s.followCount
}

func (s *IGMockServer) applyRotationHeaders(w http.ResponseWriter) {
	s.mu.Lock()
	csrf := s.rotateCSRF
	rur := s.rotateRUR
	claim := s.rotateClaim
	s.mu.Unlock()
	if csrf != "" {
		w.Header().Add("Set-Cookie", fmt.Sprintf("csrftoken=%s; Path=/; Secure", csrf))
	}
	if rur != "" {
		w.Header().Add("Set-Cookie", fmt.Sprintf("rur=%s; Path=/; HttpOnly; Secure", rur))
	}
	if claim != "" {
		w.Header().Set("X-IG-Set-WWW-Claim", claim)
	}
}

func (s *IGMockServer) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Mock-Account")))
		sessionCookie := extractCookieVal(r.Header.Get("Cookie"), "sessionid")
		csrfHeader := strings.TrimSpace(r.Header.Get("X-CSRFToken"))

		s.mu.Lock()
		accFault := s.accountFaults[actor]
		s.lastHeaders = r.Header.Clone()
		s.mu.Unlock()

		s.applyRotationHeaders(w)

		if accFault == IGFaultRedirectLogin {
			w.Header().Set("Location", "https://www.instagram.com/accounts/login/?next=/api/v1/")
			w.WriteHeader(http.StatusFound)
			return
		}

		// Simulate unauthenticated or missing cookie -> HTML login wall
		if sessionCookie == "" || accFault == IGFaultLoginWall {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Login • Instagram</title></head><body>login required</body></html>`))
			return
		}
		switch accFault {
		case IGFaultCheckpoint:
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "checkpoint_required", "status": "fail"})
			return
		case IGFaultChallenge:
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "challenge_required", "status": "fail"})
			return
		case IGFaultFeedbackSpam:
			writeJSON(w, http.StatusBadRequest, map[string]any{"message": "feedback_required", "spam": true, "feedback_title": "Try Again Later", "status": "fail"})
			return
		case IGFaultRateLimited:
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Please wait a few minutes before you try again.", "status": "fail"})
			return
		case IGFaultBanned:
			writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "user_has_logged_out", "logout_reason": 2, "status": "fail"})
			return
		}

		path := r.URL.Path

		// Authenticated session verification endpoint: GET /api/v1/accounts/edit/web_form_data/
		if strings.HasPrefix(path, "/api/v1/accounts/edit/web_form_data/") {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ok",
				"form_data": map[string]any{
					"username": actor,
				},
			})
			return
		}

		// Post metadata fallback lookup: GET /p/{shortcode}/?__a=1&__d=dis
		if r.Method == http.MethodGet && strings.HasPrefix(path, "/p/") {
			sc := strings.Trim(strings.TrimPrefix(path, "/p/"), "/")
			writeJSON(w, http.StatusOK, map[string]any{
				"items": []map[string]any{
					{"pk": fmt.Sprintf("777%06d", hashString(sc)%999999), "id": fmt.Sprintf("777%06d_12345", hashString(sc)%999999)},
				},
			})
			return
		}

		// Profile info / public visibility check: GET /api/v1/users/web_profile_info/?username=...
		if strings.HasPrefix(path, "/api/v1/users/web_profile_info/") {
			targetUser := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("username")))
			s.mu.Lock()
			tFault := s.targetFaults[targetUser]
			if targetUser == actor && accFault == IGFaultPrivate {
				tFault = IGFaultPrivate
			}
			s.mu.Unlock()

			if tFault == IGFaultTargetDead {
				writeJSON(w, http.StatusNotFound, map[string]any{"message": "User not found", "status": "fail"})
				return
			}
			isPriv := tFault == IGFaultPrivate
			uid := fmt.Sprintf("9000%06d", hashString(targetUser)%999999)
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ok",
				"data": map[string]any{
					"user": map[string]any{
						"id":         uid,
						"username":   targetUser,
						"is_private": isPriv,
					},
				},
			})
			return
		}

		// Like endpoint: POST /api/v1/web/likes/{mediaID}/like/
		if r.Method == http.MethodPost && strings.HasPrefix(path, "/api/v1/web/likes/") && strings.HasSuffix(path, "/like/") {
			if csrfHeader == "" {
				writeJSON(w, http.StatusForbidden, map[string]any{"message": "CSRF token missing", "status": "fail"})
				return
			}
			mediaID := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/web/likes/"), "/like/")
			s.mu.Lock()
			tFault := s.targetFaults[mediaID]
			if tFault == "" {
				tFault = s.targetFaults[r.Header.Get("X-Mock-Target-Shortcode")]
			}
			s.mu.Unlock()
			if tFault == IGFaultTargetDead {
				writeJSON(w, http.StatusNotFound, map[string]any{"message": "Sorry, this media has been deleted", "status": "fail"})
				return
			}
			s.mu.Lock()
			if s.likedByUser[actor] == nil {
				s.likedByUser[actor] = make(map[string]bool)
			}
			s.likedByUser[actor][mediaID] = true
			if sc := r.Header.Get("X-Mock-Target-Shortcode"); sc != "" {
				s.likedByUser[actor][sc] = true
			}
			s.likeCount++
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
			return
		}

		// Follow endpoint: POST /api/v1/web/friendships/{userID}/follow/
		if r.Method == http.MethodPost && strings.HasPrefix(path, "/api/v1/web/friendships/") && strings.HasSuffix(path, "/follow/") {
			if csrfHeader == "" {
				writeJSON(w, http.StatusForbidden, map[string]any{"message": "CSRF token missing", "status": "fail"})
				return
			}
			uid := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/web/friendships/"), "/follow/")
			targetHint := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Mock-Target-Shortcode")))
			s.mu.Lock()
			tFault := s.targetFaults[uid]
			if tFault == "" {
				tFault = s.targetFaults[targetHint]
			}
			s.mu.Unlock()
			if tFault == IGFaultTargetDead {
				writeJSON(w, http.StatusNotFound, map[string]any{"message": "User not found", "status": "fail"})
				return
			}
			if tFault == IGFaultOutgoingOnly {
				writeJSON(w, http.StatusOK, map[string]any{
					"status": "ok",
					"friendship_status": map[string]any{
						"following":        false,
						"outgoing_request": true,
					},
				})
				return
			}
			s.mu.Lock()
			if s.followedBy[actor] == nil {
				s.followedBy[actor] = make(map[string]bool)
			}
			s.followedBy[actor][uid] = true
			s.followCount++
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "ok",
				"friendship_status": map[string]any{
					"following":        true,
					"outgoing_request": false,
				},
			})
			return
		}

		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not_found", "status": "fail"})
	})
}

func extractCookieVal(header, name string) string {
	for _, part := range strings.Split(header, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), name) {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}

func hashString(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}
