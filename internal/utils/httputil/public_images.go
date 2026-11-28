package httputil

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
)

var errImageDestination = errors.New("image destination must be public")

// CreateImageHTTPClient uses the configured proxy but sends a checked literal
// IP to the dialer or proxy. The HTTP Host and TLS identity still use the URL's
// hostname. This policy applies again whenever the client follows a redirect.
func CreateImageHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &imageTransport{
			resolveProxy: resolveProxy,
			lookupIP:     net.DefaultResolver.LookupNetIP,
			proxyTLS:     &tls.Config{MinVersion: tls.VersionTLS12},
			originTLS:    &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}},
			transports:   make(map[string]*http.Transport),
		},
	}
}

type imageTransport struct {
	resolveProxy ProxyResolver
	lookupIP     func(context.Context, string, string) ([]netip.Addr, error)
	proxyTLS     *tls.Config
	originTLS    *tls.Config

	mu         sync.Mutex
	transports map[string]*http.Transport
}

func (t *imageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.User != nil || req.URL.Hostname() == "" ||
		(req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil, errImageDestination
	}
	upstream, err := t.resolveProxy(req)
	if err != nil {
		return nil, err
	}
	transport := t.transportFor(upstream)
	if req.URL.Scheme != "http" || req.Method != http.MethodGet {
		return transport.RoundTrip(req)
	}
	// Plain HTTP can lose a CONNECT tunnel before receiving the first
	// response, just as HTTPS can lose it during the handshake.
	var connection atomic.Pointer[imagePlainConn]
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if conn, ok := info.Conn.(*imagePlainConn); ok {
			connection.Store(conn)
		}
	}}
	resp, err := transport.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if conn := connection.Load(); err != nil && conn != nil && req.Context().Err() == nil {
		ctx := context.WithValue(req.Context(), skipImageIP{}, conn.ip)
		if retry, retryErr := transport.RoundTrip(req.WithContext(ctx)); retryErr == nil {
			return retry, nil
		}
	}
	return resp, err
}

type skipImageIP struct{}

type imagePlainConn struct {
	net.Conn
	ip netip.Addr
}

func (t *imageTransport) transportFor(upstream *url.URL) *http.Transport {
	key := ""
	if upstream != nil {
		key = upstream.String()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if transport := t.transports[key]; transport != nil {
		return transport
	}
	// System settings can change while the app is open. Keep the number of
	// connection pools bounded and select a pool using the current settings.
	if len(t.transports) >= 4 {
		for _, transport := range t.transports {
			transport.CloseIdleConnections()
		}
		clear(t.transports)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return t.dial(ctx, network, addr, upstream, false)
		},
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return t.dial(ctx, network, addr, upstream, true)
		},
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           16,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
	t.transports[key] = transport
	return transport
}

func (t *imageTransport) dial(ctx context.Context, network, addr string, upstream *url.URL, secure bool) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	candidates, err := t.lookupIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var tlsConfig *tls.Config
	if secure {
		tlsConfig = t.originTLS.Clone()
		tlsConfig.ServerName = host
	}
	lastErr := errImageDestination
	skip, _ := ctx.Value(skipImageIP{}).(netip.Addr)
	if skip.IsValid() {
		sort.SliceStable(candidates, func(i, j int) bool {
			return candidates[i].Unmap().Is4() != skip.Is4() && candidates[j].Unmap().Is4() == skip.Is4()
		})
	}
	for _, candidate := range candidates {
		ip := candidate.Unmap()
		if ip == skip || !isPublicImageIP(ip) {
			continue
		}
		target := net.JoinHostPort(ip.String(), port)
		conn, err := dialImageTarget(ctx, network, target, upstream, t.proxyTLS)
		if err == nil && secure {
			// A proxy can accept CONNECT before its connection to the IP
			// succeeds. Treat the TLS handshake as part of each attempt.
			conn, err = imageOriginTLS(ctx, conn, tlsConfig)
		}
		if err == nil {
			if !secure {
				return &imagePlainConn{Conn: conn, ip: ip}, nil
			}
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func imageOriginTLS(ctx context.Context, conn net.Conn, config *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	secure := tls.Client(conn, config)
	if err := secure.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return secure, nil
}

// IsGlobalUnicast also accepts private and some special-purpose addresses.
// Keep those out of the image path, including IPv4-mapped IPv6 addresses.
func isPublicImageIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	if ip.Is6() && !publicIPv6Space.Contains(ip) {
		return false
	}
	for _, prefix := range nonPublicImageRanges {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

var publicIPv6Space = netip.MustParsePrefix("2000::/3")

var nonPublicImageRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func dialImageTarget(ctx context.Context, network, target string, upstream *url.URL, proxyTLS *tls.Config) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 4 * time.Second}
	if upstream == nil {
		return dialer.DialContext(ctx, network, target)
	}
	switch upstream.Scheme {
	case "http", "https":
		return connectImageProxy(ctx, dialer, upstream, target, proxyTLS)
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if upstream.User != nil {
			password, _ := upstream.User.Password()
			auth = &proxy.Auth{User: upstream.User.Username(), Password: password}
		}
		socks, err := proxy.SOCKS5("tcp", upstream.Host, auth, dialer)
		if err != nil {
			return nil, err
		}
		return socks.(proxy.ContextDialer).DialContext(ctx, network, target)
	default:
		return nil, errors.New("unsupported image proxy protocol")
	}
}

func connectImageProxy(ctx context.Context, dialer *net.Dialer, upstream *url.URL, target string, proxyTLS *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	port := upstream.Port()
	if port == "" {
		port = "80"
		if upstream.Scheme == "https" {
			port = "443"
		}
	}
	address := net.JoinHostPort(upstream.Hostname(), port)
	var conn net.Conn
	var err error
	if upstream.Scheme == "https" {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: proxyTLS}
		conn, err = tlsDialer.DialContext(ctx, "tcp", address)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return nil, err
	}
	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if upstream.User != nil {
		password, _ := upstream.User.Password()
		request.SetBasicAuth(upstream.User.Username(), password)
		request.Header.Set("Proxy-Authorization", request.Header.Get("Authorization"))
		request.Header.Del("Authorization")
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := request.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil || response.StatusCode != http.StatusOK {
		conn.Close()
		return nil, errors.New("image proxy rejected CONNECT")
	}
	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	return &imageTunnel{Conn: conn, reader: reader}, nil
}

type imageTunnel struct {
	net.Conn
	reader *bufio.Reader
}

func (c *imageTunnel) Read(p []byte) (int, error) { return c.reader.Read(p) }
