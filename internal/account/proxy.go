package account

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"prsocial-fleet/internal/core"
)

// DefaultProxyProbeURL is used in LIVE mode to verify end-to-end tunneling and discover Exit IP.
const DefaultProxyProbeURL = "https://api.ipify.org?format=json"

// ParsedProxy represents a parsed proxy specification ready to store with encrypted credentials.
type ParsedProxy struct {
	Scheme  string
	Host    string
	Port    int
	User    string
	Pass    string
	Country string
	Label   string
}

// ProxyTestResult carries diagnostic telemetry from a real HTTP/HTTPS/SOCKS5 tunnel test.
type ProxyTestResult struct {
	ProxyID   int64  `json:"proxy_id,omitempty"`
	OK        bool   `json:"ok"`
	Protocol  string `json:"protocol"` // http | https | socks5
	ExitIP    string `json:"exit_ip,omitempty"`
	LatencyMs int64  `json:"latency_ms"`
	ErrorCode string `json:"error_code,omitempty"` // auth_failed | tls_handshake_failed | timeout | socks5_refused | connection_refused | proxy_error
	Error     string `json:"error,omitempty"`
}

// ProxyTestOptions allows overriding probe URL and TLS config (for local loopback integration tests).
type ProxyTestOptions struct {
	ProbeURL  string
	Timeout   time.Duration
	TLSConfig *tls.Config
}

func normalizeScheme(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "auto", "http":
		return "http", nil
	case "https":
		return "https", nil
	case "socks5", "socks5h":
		return "socks5", nil
	default:
		return "", fmt.Errorf("unsupported proxy protocol %q (allowed: http, https, socks5)", raw)
	}
}

// ParseProxyString parses any supported proxy format using default scheme "http".
func ParseProxyString(raw string) (*ParsedProxy, error) {
	return ParseProxyStringWithDefault(raw, "http")
}

// ParseProxyStringWithDefault parses:
//   - http://host:port, http://user:pass@host:port, https://..., socks5://..., socks5h://...
//   - scheme://host:port:user:pass
//   - scheme|host:port:user:pass or scheme|user:pass@host:port
//   - shorthand host:port, host:port:user:pass, user:pass@host:port (using defaultScheme)
func ParseProxyStringWithDefault(raw, defaultScheme string) (*ParsedProxy, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("proxy string is empty")
	}

	scheme, err := normalizeScheme(defaultScheme)
	if err != nil {
		return nil, err
	}

	// Support pipe prefix: "socks5|host:port:user:pass" or "https|user:pass@host:port"
	if idx := strings.IndexByte(s, '|'); idx > 0 {
		prefix := strings.ToLower(strings.TrimSpace(s[:idx]))
		if prefix == "http" || prefix == "https" || prefix == "socks5" || prefix == "socks5h" {
			scheme, err = normalizeScheme(prefix)
			if err != nil {
				return nil, err
			}
			s = strings.TrimSpace(s[idx+1:])
		}
	}

	// Support URI scheme prefix: "socks5://...", "socks5h://...", "https://...", "http://..."
	if idx := strings.Index(s, "://"); idx > 0 {
		rawScheme := s[:idx]
		scheme, err = normalizeScheme(rawScheme)
		if err != nil {
			return nil, err
		}
		rest := strings.TrimSpace(s[idx+3:])
		// Handle common provider shorthand "socks5://host:port:user:pass" (no '@' and 4 colon parts)
		if !strings.Contains(rest, "@") && strings.Count(rest, ":") == 3 {
			return parseHostPortUserPass(scheme, rest)
		}
		u, parseErr := url.Parse(scheme + "://" + rest)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", parseErr)
		}
		host := u.Hostname()
		portStr := u.Port()
		if host == "" || portStr == "" {
			return nil, errors.New("proxy URL must include host and port")
		}
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("invalid proxy port %q", portStr)
		}
		var user, pass string
		if u.User != nil {
			user = u.User.Username()
			pass, _ = u.User.Password()
		}
		return &ParsedProxy{
			Scheme: scheme,
			Host:   host,
			Port:   port,
			User:   user,
			Pass:   pass,
			Label:  fmt.Sprintf("%s:%d", host, port),
		}, nil
	}

	// Shorthand "user:pass@host:port"
	if strings.Contains(s, "@") {
		u, parseErr := url.Parse(scheme + "://" + s)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid proxy credential format: %w", parseErr)
		}
		host := u.Hostname()
		portStr := u.Port()
		if host == "" || portStr == "" {
			return nil, errors.New("proxy must include host:port after @")
		}
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("invalid proxy port %q", portStr)
		}
		var user, pass string
		if u.User != nil {
			user = u.User.Username()
			pass, _ = u.User.Password()
		}
		return &ParsedProxy{
			Scheme: scheme,
			Host:   host,
			Port:   port,
			User:   user,
			Pass:   pass,
			Label:  fmt.Sprintf("%s:%d", host, port),
		}, nil
	}

	return parseHostPortUserPass(scheme, s)
}

func parseHostPortUserPass(scheme, s string) (*ParsedProxy, error) {
	// Trim any trailing slash
	s = strings.TrimRight(s, "/")
	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 4 {
		return nil, errors.New("proxy format must be host:port, host:port:user:pass, user:pass@host:port, or scheme://user:pass@host:port")
	}
	host := strings.TrimSpace(parts[0])
	port, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if host == "" || err != nil || port <= 0 || port > 65535 {
		return nil, errors.New("invalid proxy host or port")
	}
	p := &ParsedProxy{
		Scheme: scheme,
		Host:   host,
		Port:   port,
		Label:  fmt.Sprintf("%s:%d", host, port),
	}
	if len(parts) == 4 {
		p.User = parts[2]
		p.Pass = parts[3]
	}
	return p, nil
}

// BuildProxyURL decrypts proxy credentials in-memory to construct a dial URL for tls-client / HTTP / SOCKS5.
func BuildProxyURL(vault *core.Vault, p *core.Proxy) (string, error) {
	if p == nil {
		return "", nil
	}
	scheme, err := normalizeScheme(p.Scheme)
	if err != nil {
		scheme = "http"
	}
	u := &url.URL{
		Scheme: scheme,
		Host:   fmt.Sprintf("%s:%d", p.Host, p.Port),
	}
	if len(p.AuthEnc) > 0 {
		plain, err := vault.DecryptBytes(p.AuthEnc)
		if err != nil {
			return "", fmt.Errorf("decrypt proxy auth: %w", err)
		}
		var auth core.ProxyAuth
		if err := json.Unmarshal(plain, &auth); err != nil {
			return "", fmt.Errorf("unmarshal proxy auth: %w", err)
		}
		if auth.User != "" {
			u.User = url.UserPassword(auth.User, auth.Pass)
		}
	}
	return u.String(), nil
}

// TestProxy verifies real end-to-end tunneling over HTTP, HTTPS (TLS proxy), or SOCKS5 (with optional auth)
// and returns exit_ip, latency_ms, and specific diagnostic error codes.
func TestProxy(ctx context.Context, rawProxyURL string, opts ProxyTestOptions) ProxyTestResult {
	start := time.Now()
	u, err := url.Parse(strings.TrimSpace(rawProxyURL))
	if err != nil || u.Host == "" {
		return ProxyTestResult{OK: false, ErrorCode: "invalid_proxy_url", Error: "invalid proxy URL"}
	}
	proto, err := normalizeScheme(u.Scheme)
	if err != nil {
		return ProxyTestResult{OK: false, Protocol: u.Scheme, ErrorCode: "unsupported_protocol", Error: err.Error()}
	}

	probeURL := strings.TrimSpace(opts.ProbeURL)
	if probeURL == "" {
		probeURL = DefaultProxyProbeURL
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	tr := &http.Transport{
		TLSClientConfig:       opts.TLSConfig,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
	}

	if proto == "socks5" {
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		baseDialer := &net.Dialer{Timeout: timeout, KeepAlive: 0}
		socksDialer, dialErr := proxy.SOCKS5("tcp", u.Host, auth, baseDialer)
		if dialErr != nil {
			return ProxyTestResult{
				OK: false, Protocol: proto, LatencyMs: time.Since(start).Milliseconds(),
				ErrorCode: "socks5_refused", Error: core.Sanitize(dialErr.Error()),
			}
		}
		if ctxDialer, ok := socksDialer.(proxy.ContextDialer); ok {
			tr.DialContext = ctxDialer.DialContext
		} else {
			tr.DialContext = func(dCtx context.Context, network, addr string) (net.Conn, error) {
				return socksDialer.Dial(network, addr)
			}
		}
	} else {
		// HTTP or HTTPS (TLS-encrypted proxy tunnel via stdlib net/http Transport)
		tr.Proxy = http.ProxyURL(u)
		tr.DialContext = (&net.Dialer{Timeout: timeout}).DialContext
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return ProxyTestResult{OK: false, Protocol: proto, ErrorCode: "invalid_probe_url", Error: core.Sanitize(err.Error())}
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36")

	resp, err := client.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		code := classifyProxyError(proto, err)
		return ProxyTestResult{
			OK:        false,
			Protocol:  proto,
			LatencyMs: lat,
			ErrorCode: code,
			Error:     core.Sanitize(err.Error()),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusProxyAuthRequired {
		return ProxyTestResult{
			OK:        false,
			Protocol:  proto,
			LatencyMs: lat,
			ErrorCode: "auth_failed",
			Error:     "proxy rejected credentials (HTTP 407 Proxy Authentication Required)",
		}
	}
	if resp.StatusCode >= 400 {
		return ProxyTestResult{
			OK:        false,
			Protocol:  proto,
			LatencyMs: lat,
			ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode),
			Error:     fmt.Sprintf("proxy probe returned HTTP %d", resp.StatusCode),
		}
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	exitIP := extractIPFromBody(body)

	return ProxyTestResult{
		OK:        true,
		Protocol:  proto,
		ExitIP:    exitIP,
		LatencyMs: lat,
	}
}

func classifyProxyError(proto string, err error) string {
	if err == nil {
		return ""
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "407") || strings.Contains(low, "proxy authentication") || strings.Contains(low, "authentication failed") || strings.Contains(low, "username/password"):
		return "auth_failed"
	case strings.Contains(low, "tls:") || strings.Contains(low, "x509:") || strings.Contains(low, "handshake"):
		return "tls_handshake_failed"
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded"):
		return "timeout"
	case proto == "socks5" && (strings.Contains(low, "socks") || strings.Contains(low, "refused") || strings.Contains(low, "eof")):
		return "socks5_refused"
	case strings.Contains(low, "connection refused"):
		return "connection_refused"
	default:
		return "proxy_error"
	}
}

func extractIPFromBody(body []byte) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "{") {
		var obj struct {
			IP     string `json:"ip"`
			Origin string `json:"origin"`
		}
		if err := json.Unmarshal(body, &obj); err == nil {
			if obj.IP != "" {
				return strings.TrimSpace(obj.IP)
			}
			if obj.Origin != "" {
				return strings.TrimSpace(strings.Split(obj.Origin, ",")[0])
			}
		}
	}
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	return ""
}

// CheckProxyTCP tests basic TCP reachability and latency to a proxy endpoint.
func CheckProxyTCP(ctx context.Context, host string, port int, timeout time.Duration) (latencyMs int64, err error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	start := time.Now()
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return 0, err
	}
	_ = conn.Close()
	return time.Since(start).Milliseconds(), nil
}
