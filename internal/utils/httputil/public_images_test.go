package httputil

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageDialUsesCheckedIPAndOriginalHostAcrossRedirect(t *testing.T) {
	for _, secure := range []bool{false, true} {
		name := "HTTP"
		if secure {
			name = "HTTPS"
		}
		t.Run(name, func(t *testing.T) { testImageProxy(t, secure) })
	}
}

func testImageProxy(t *testing.T, secure bool) {
	t.Helper()
	var connects atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		connects.Add(1)
		if req.Method != http.MethodConnect || req.RequestURI != "93.184.216.34:80" ||
			req.Header.Get("Proxy-Authorization") != "Basic dXNlcjpwYXNz" {
			t.Errorf("proxy request = %s %s, proxy authentication set = %v", req.Method, req.RequestURI,
				req.Header.Get("Proxy-Authorization") != "")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, stream, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = stream.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = stream.Flush()
		inner, err := http.ReadRequest(stream.Reader)
		if err != nil {
			t.Error(err)
			return
		}
		if inner.Host != "images.example.test" || inner.RequestURI != "/cover.png" ||
			inner.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("request inside tunnel = %s %s", inner.Host, inner.RequestURI)
		}
		_, _ = stream.WriteString("HTTP/1.1 302 Found\r\nLocation: http://private.example.test/cover.png\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		_ = stream.Flush()
	}))
	roots := x509.NewCertPool()
	if secure {
		server.StartTLS()
		roots.AddCert(server.Certificate())
	} else {
		server.Start()
	}
	defer server.Close()
	upstream, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstream.User = url.UserPassword("user", "pass")
	transport := &imageTransport{
		resolveProxy: http.ProxyURL(upstream),
		lookupIP: func(_ context.Context, _, host string) ([]netip.Addr, error) {
			ip := "127.0.0.1"
			if host == "images.example.test" {
				ip = "93.184.216.34"
			}
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		},
		transports: make(map[string]*http.Transport),
		proxyTLS:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("http://images.example.test/cover.png")
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), errImageDestination.Error()) ||
		connects.Load() != 1 {
		t.Fatalf("redirect outcome = %v, CONNECT count = %d", err, connects.Load())
	}
}

func TestImageDialRejectsNonPublicAddresses(t *testing.T) {
	for _, in := range []string{"127.1.2.3", "192.168.1.2", "::ffff:127.0.0.1", "169.254.169.254",
		"100.64.0.1", "198.18.0.1", "224.1.1.1", "240.1.1.1", "fc00::1", "::1", "2001:db8::1",
		"64:ff9b::a00:1", "2002:7f00:1::", "fe80::1%en0"} {
		if isPublicImageIP(netip.MustParseAddr(in).Unmap()) {
			t.Errorf("%s accepted as public", in)
		}
	}
	for _, in := range []string{"93.184.216.34", "2606:4700::1111"} {
		if !isPublicImageIP(netip.MustParseAddr(in)) {
			t.Errorf("%s rejected as non-public", in)
		}
	}
}

func TestImageDialTriesNextIPWhenProxyTunnelFails(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) { testImageDialTriesNextIP(t, scheme) })
	}
}

func testImageDialTriesNextIP(t *testing.T, scheme string) {
	t.Helper()
	origin := httptest.NewTLSServer(http.NotFoundHandler())
	defer origin.Close()
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	port := "80"
	if scheme == "https" {
		port = "443"
	}

	var connects atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var want string
		switch connects.Add(1) {
		case 1:
			want = "[2606:4700::1111]:" + port
		case 2:
			want = "93.184.216.34:" + port
		}
		if want == "" || req.Method != http.MethodConnect || req.RequestURI != want {
			t.Errorf("unexpected tunnel target: %s %s", req.Method, req.RequestURI)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, stream, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = stream.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = stream.Flush()
		if want[0] == '[' {
			return // The proxy accepted CONNECT but couldn't reach the first IP.
		}
		if scheme == "https" {
			secure := tls.Server(conn, origin.TLS)
			if err := secure.Handshake(); err != nil {
				t.Error(err)
				return
			}
			if got := secure.ConnectionState().ServerName; got != "img.example.com" {
				t.Errorf("TLS server name = %q", got)
			}
			conn = secure
		}
		inner, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil || inner.Host != "img.example.com" {
			t.Errorf("unexpected tunneled request: %v", err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}))
	defer upstream.Close()
	proxyURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &imageTransport{
		resolveProxy: http.ProxyURL(proxyURL),
		lookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("2606:4700::1111"), netip.MustParseAddr("93.184.216.34")}, nil
		},
		originTLS:  &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		transports: make(map[string]*http.Transport),
	}}
	resp, err := client.Get(scheme + "://img.example.com/cover.png")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || connects.Load() != 2 {
		t.Fatalf("status = %d, CONNECT count = %d", resp.StatusCode, connects.Load())
	}
}
