package account

import (
	"fmt"
	"strings"
	"sync"

	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// TLSProfileSpec pairs a tls-client ClientProfile with a coherent browser User-Agent.
type TLSProfileSpec struct {
	Name      string
	Profile   profiles.ClientProfile
	UserAgent string
	SecCHUA   string
	Platform  string
}

var tlsCatalog = []TLSProfileSpec{
	{
		Name:      "chrome_131",
		Profile:   profiles.Chrome_131,
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		SecCHUA:   `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`,
		Platform:  `"Windows"`,
	},
	{
		Name:      "chrome_133",
		Profile:   profiles.Chrome_133,
		UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36",
		SecCHUA:   `"Google Chrome";v="133", "Chromium";v="133", "Not_A Brand";v="24"`,
		Platform:  `"macOS"`,
	},
	{
		Name:      "chrome_124",
		Profile:   profiles.Chrome_124,
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
		SecCHUA:   `"Chromium";v="124", "Google Chrome";v="124", "Not-A.Brand";v="99"`,
		Platform:  `"Windows"`,
	},
	{
		Name:      "chrome_144",
		Profile:   profiles.Chrome_144,
		UserAgent: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36",
		SecCHUA:   `"Google Chrome";v="144", "Chromium";v="144", "Not_A Brand";v="24"`,
		Platform:  `"Linux"`,
	},
}

// PickStickyTLSProfile deterministically assigns a sticky TLS/JA3 profile per username.
func PickStickyTLSProfile(username string) TLSProfileSpec {
	var h uint32 = 2166136261
	u := strings.ToLower(strings.TrimSpace(username))
	for i := 0; i < len(u); i++ {
		h ^= uint32(u[i])
		h *= 16777619
	}
	return tlsCatalog[int(h)%len(tlsCatalog)]
}

// LookupTLSProfile resolves a persisted profile name back to its ClientProfile spec.
func LookupTLSProfile(name string) TLSProfileSpec {
	low := strings.ToLower(strings.TrimSpace(name))
	for _, spec := range tlsCatalog {
		if spec.Name == low {
			return spec
		}
	}
	return tlsCatalog[0]
}

// NewStickyTLSClient creates a tls-client HTTP client pinned to an account's JA3 profile and optional sticky proxy.
// Internal cookie jar is explicitly disabled (WithCookieJar(nil)) so cookies are managed solely via the encrypted vault.
// Redirects are disabled (WithNotFollowRedirects()) to catch HTTP 302 login/challenge redirects cleanly.
func NewStickyTLSClient(profileName, proxyURL string, timeoutSec int) (tls_client.HttpClient, TLSProfileSpec, error) {
	if timeoutSec <= 0 {
		timeoutSec = 25
	}
	spec := LookupTLSProfile(profileName)
	opts := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(timeoutSec),
		tls_client.WithClientProfile(spec.Profile),
		tls_client.WithNotFollowRedirects(),
		tls_client.WithCookieJar(nil),
	}
	if strings.TrimSpace(proxyURL) != "" {
		opts = append(opts, tls_client.WithProxyUrl(proxyURL))
	}
	c, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), opts...)
	if err != nil {
		return nil, spec, fmt.Errorf("create tls-client (%s): %w", spec.Name, err)
	}
	return c, spec, nil
}

type pooledTLSClient struct {
	client      tls_client.HttpClient
	spec        TLSProfileSpec
	profileName string
	proxyURL    string
}

// ClientPool maintains one persistent tls_client.HttpClient per account so TCP/HTTP2 connections
// and TLS session tickets are reused naturally, with clean invalidation on proxy/account updates.
type ClientPool struct {
	mu      sync.Mutex
	clients map[int64]*pooledTLSClient
}

func NewClientPool() *ClientPool {
	return &ClientPool{
		clients: make(map[int64]*pooledTLSClient),
	}
}

// GetOrCreate returns the account's pooled tls-client, recreating it if proxy or profile changed.
func (p *ClientPool) GetOrCreate(accountID int64, profileName, proxyURL string, timeoutSec int) (tls_client.HttpClient, TLSProfileSpec, error) {
	normProf := LookupTLSProfile(profileName).Name
	normProxy := strings.TrimSpace(proxyURL)

	p.mu.Lock()
	defer p.mu.Unlock()

	if existing, ok := p.clients[accountID]; ok {
		if existing.profileName == normProf && existing.proxyURL == normProxy {
			return existing.client, existing.spec, nil
		}
		existing.client.CloseIdleConnections()
		delete(p.clients, accountID)
	}

	c, spec, err := NewStickyTLSClient(normProf, normProxy, timeoutSec)
	if err != nil {
		return nil, spec, err
	}
	p.clients[accountID] = &pooledTLSClient{
		client:      c,
		spec:        spec,
		profileName: normProf,
		proxyURL:    normProxy,
	}
	return c, spec, nil
}

// Invalidate closes idle connections and removes one account's pooled TLS client.
func (p *ClientPool) Invalidate(accountID int64) {
	p.mu.Lock()
	if existing, ok := p.clients[accountID]; ok {
		existing.client.CloseIdleConnections()
		delete(p.clients, accountID)
	}
	p.mu.Unlock()
}

// InvalidateAll closes and clears all pooled TLS clients.
func (p *ClientPool) InvalidateAll() {
	p.mu.Lock()
	for id, existing := range p.clients {
		existing.client.CloseIdleConnections()
		delete(p.clients, id)
	}
	p.mu.Unlock()
}

// Size returns the number of active pooled TLS clients.
func (p *ClientPool) Size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.clients)
}
