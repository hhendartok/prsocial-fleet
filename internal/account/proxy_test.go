package account_test

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"prsocial-fleet/internal/account"
)

func TestParseProxyAllProtocols(t *testing.T) {
	cases := []struct {
		raw        string
		defScheme  string
		wantScheme string
		wantHost   string
		wantPort   int
		wantUser   string
		wantPass   string
	}{
		{"http://1.2.3.4:8080", "socks5", "http", "1.2.3.4", 8080, "", ""},
		{"https://u1:p1@proxy.example.com:8443", "http", "https", "proxy.example.com", 8443, "u1", "p1"},
		{"socks5://u2:p2@10.0.0.2:1080", "http", "socks5", "10.0.0.2", 1080, "u2", "p2"},
		{"socks5h://u3:p3@10.0.0.3:1081", "http", "socks5", "10.0.0.3", 1081, "u3", "p3"},
		{"socks5://10.0.0.4:1082:u4:p4", "http", "socks5", "10.0.0.4", 1082, "u4", "p4"},
		{"socks5|10.0.0.5:1083:u5:p5", "http", "socks5", "10.0.0.5", 1083, "u5", "p5"},
		{"https|u6:p6@10.0.0.6:8443", "http", "https", "10.0.0.6", 8443, "u6", "p6"},
		{"10.0.0.7:1080:u7:p7", "socks5", "socks5", "10.0.0.7", 1080, "u7", "p7"},
		{"u8:p8@10.0.0.8:8443", "https", "https", "10.0.0.8", 8443, "u8", "p8"},
		{"10.0.0.9:3128", "http", "http", "10.0.0.9", 3128, "", ""},
	}
	for _, tc := range cases {
		p, err := account.ParseProxyStringWithDefault(tc.raw, tc.defScheme)
		if err != nil {
			t.Fatalf("parse %q (def=%s) failed: %v", tc.raw, tc.defScheme, err)
		}
		if p.Scheme != tc.wantScheme || p.Host != tc.wantHost || p.Port != tc.wantPort || p.User != tc.wantUser || p.Pass != tc.wantPass {
			t.Fatalf("parse %q mismatch: got %+v", tc.raw, p)
		}
	}
}

func startEchoIPTarget(t *testing.T, ipResp string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"` + ipResp + `"}`))
	}))
}

func makeForwardProxyHandler(wantUser, wantPass string) http.Handler {
	expected := "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantPass))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wantUser != "" && r.Header.Get("Proxy-Authorization") != expected {
			w.Header().Set("Proxy-Authenticate", `Basic realm="proxy"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if r.Method == http.MethodConnect {
			dst, err := net.DialTimeout("tcp", r.Host, 3*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				dst.Close()
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			clientConn, _, err := hj.Hijack()
			if err != nil {
				dst.Close()
				return
			}
			_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() { _, _ = io.Copy(dst, clientConn); dst.Close() }()
			go func() { _, _ = io.Copy(clientConn, dst); clientConn.Close() }()
			return
		}
		outReq, err := http.NewRequest(r.Method, r.RequestURI, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := http.DefaultTransport.RoundTrip(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

// startMockSOCKS5Server implements RFC 1928 + RFC 1929 username/password authentication locally for tests.
func startMockSOCKS5Server(t *testing.T, wantUser, wantPass string) (addr string, closeFn func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handleSOCKS5Conn(c, wantUser, wantPass)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func handleSOCKS5Conn(c net.Conn, wantUser, wantPass string) {
	defer c.Close()
	buf := make([]byte, 260)
	// 1. Greeting
	if _, err := io.ReadFull(c, buf[:2]); err != nil || buf[0] != 0x05 {
		return
	}
	nMethods := int(buf[1])
	if _, err := io.ReadFull(c, buf[:nMethods]); err != nil {
		return
	}
	if wantUser != "" {
		_, _ = c.Write([]byte{0x05, 0x02}) // Username/Password auth
		if _, err := io.ReadFull(c, buf[:2]); err != nil {
			return
		}
		uLen := int(buf[1])
		uBuf := make([]byte, uLen)
		if _, err := io.ReadFull(c, uBuf); err != nil {
			return
		}
		if _, err := io.ReadFull(c, buf[:1]); err != nil {
			return
		}
		pLen := int(buf[0])
		pBuf := make([]byte, pLen)
		if _, err := io.ReadFull(c, pBuf); err != nil {
			return
		}
		if string(uBuf) != wantUser || string(pBuf) != wantPass {
			_, _ = c.Write([]byte{0x01, 0x01}) // auth failure
			return
		}
		_, _ = c.Write([]byte{0x01, 0x00}) // auth success
	} else {
		_, _ = c.Write([]byte{0x05, 0x00})
	}

	// 2. Request
	if _, err := io.ReadFull(c, buf[:4]); err != nil || buf[1] != 0x01 {
		return
	}
	var host string
	switch buf[3] {
	case 0x01: // IPv4
		ip := make([]byte, 4)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03: // Domain
		if _, err := io.ReadFull(c, buf[:1]); err != nil {
			return
		}
		d := make([]byte, int(buf[0]))
		if _, err := io.ReadFull(c, d); err != nil {
			return
		}
		host = string(d)
	default:
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(c, portBuf); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(portBuf))

	dst, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 3*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer dst.Close()
	_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(dst, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, dst); done <- struct{}{} }()
	<-done
}

func TestProxyRealTunnelingHTTPHTTPSAndSOCKS5(t *testing.T) {
	target := startEchoIPTarget(t, "185.199.110.42")
	defer target.Close()

	// 1. Real HTTP Proxy (with auth + wrong auth diagnostic)
	httpProxy := httptest.NewServer(makeForwardProxyHandler("huser", "hpass"))
	defer httpProxy.Close()
	httpHost := strings.TrimPrefix(httpProxy.URL, "http://")

	resHTTP := account.TestProxy(context.Background(), "http://huser:hpass@"+httpHost, account.ProxyTestOptions{
		ProbeURL: target.URL, Timeout: 5 * time.Second,
	})
	if !resHTTP.OK || resHTTP.Protocol != "http" || resHTTP.ExitIP != "185.199.110.42" {
		t.Fatalf("HTTP proxy tunnel test failed: %+v", resHTTP)
	}
	resHTTPBad := account.TestProxy(context.Background(), "http://wrong:creds@"+httpHost, account.ProxyTestOptions{
		ProbeURL: target.URL, Timeout: 5 * time.Second,
	})
	if resHTTPBad.OK || resHTTPBad.ErrorCode != "auth_failed" {
		t.Fatalf("expected HTTP 407 auth_failed, got %+v", resHTTPBad)
	}

	// 2. Real HTTPS (TLS) Proxy (with auth)
	httpsProxy := httptest.NewTLSServer(makeForwardProxyHandler("tlsuser", "tlspass"))
	defer httpsProxy.Close()
	httpsHost := strings.TrimPrefix(httpsProxy.URL, "https://")

	resHTTPS := account.TestProxy(context.Background(), "https://tlsuser:tlspass@"+httpsHost, account.ProxyTestOptions{
		ProbeURL:  target.URL,
		Timeout:   5 * time.Second,
		TLSConfig: &tls.Config{InsecureSkipVerify: true},
	})
	if !resHTTPS.OK || resHTTPS.Protocol != "https" || resHTTPS.ExitIP != "185.199.110.42" {
		t.Fatalf("HTTPS TLS proxy tunnel test failed: %+v", resHTTPS)
	}

	// 3. Real SOCKS5 Proxy (with RFC1929 username/password auth + wrong auth diagnostic)
	socksAddr, closeSocks := startMockSOCKS5Server(t, "suser", "spass")
	defer closeSocks()

	resSOCKS := account.TestProxy(context.Background(), "socks5://suser:spass@"+socksAddr, account.ProxyTestOptions{
		ProbeURL: target.URL, Timeout: 5 * time.Second,
	})
	if !resSOCKS.OK || resSOCKS.Protocol != "socks5" || resSOCKS.ExitIP != "185.199.110.42" {
		t.Fatalf("SOCKS5 proxy tunnel test failed: %+v", resSOCKS)
	}
	resSOCKSBad := account.TestProxy(context.Background(), "socks5://bad:pass@"+socksAddr, account.ProxyTestOptions{
		ProbeURL: target.URL, Timeout: 5 * time.Second,
	})
	if resSOCKSBad.OK || resSOCKSBad.ErrorCode != "auth_failed" {
		t.Fatalf("expected SOCKS5 auth_failed, got %+v", resSOCKSBad)
	}

	// 4. Verify bogdanfinn/tls-client works through both HTTP and SOCKS5 proxies with auth!
	for _, pURL := range []string{"http://huser:hpass@" + httpHost, "socks5://suser:spass@" + socksAddr} {
		cli, _, err := account.NewStickyTLSClient("chrome_131", pURL, 5)
		if err != nil {
			t.Fatalf("NewStickyTLSClient(%s): %v", pURL, err)
		}
		req, _ := fhttp.NewRequest(http.MethodGet, target.URL, nil)
		resp, err := cli.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("tls-client via %s failed: resp=%v err=%v", pURL, resp, err)
		}
		resp.Body.Close()
	}
}
