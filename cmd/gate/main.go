package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultIngressAddr     = ":8080"
	defaultEgressAddr      = ":3128"
	defaultUpstreamURL     = "http://diablet:8080"
	defaultPhoenixUpstream = "http://phoenix:6006"
	maxPhoenixBodyBytes    = 8 << 20
	dialTimeout            = 15 * time.Second
	dnsTimeout             = 8 * time.Second
	tunnelIdleTimeout      = 10 * time.Minute
	maxActiveTunnels       = 128
)

var (
	outLog      = log.New(os.Stdout, "[diablet-gate] ", log.LstdFlags)
	blockedNets []*net.IPNet
)

func init() {
	cidrs := []string{
		"0.0.0.0/8",       // sin especificar / red actual
		"10.0.0.0/8",      // RFC 1918
		"100.64.0.0/10",   // CGNAT / Tailscale
		"127.0.0.0/8",     // Loopback IPv4
		"169.254.0.0/16",  // Link-local / metadatos cloud
		"172.16.0.0/12",   // RFC 1918
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // TEST-NET-1 (documentation)
		"192.168.0.0/16",  // RFC 1918
		"198.18.0.0/15",   // Benchmarking
		"198.51.100.0/24", // TEST-NET-2 (documentation)
		"203.0.113.0/24",  // TEST-NET-3 (documentation)
		"224.0.0.0/4",     // Multicast IPv4
		"240.0.0.0/4",     // Reservado / broadcast
		"::/128",          // Sin especificar IPv6
		"::1/128",         // Loopback IPv6
		"100::/64",        // Discard IPv6
		"2001:db8::/32",   // Documentation IPv6
		"fc00::/7",        // IPv6 ULA
		"fe80::/10",       // Link-local IPv6
		"ff00::/8",        // Multicast IPv6
	}
	for _, c := range cidrs {
		_, ipNet, err := net.ParseCIDR(c)
		if err != nil {
			panic("invalid CIDR: " + c + ": " + err.Error())
		}
		blockedNets = append(blockedNets, ipNet)
	}
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		ip.IsInterfaceLocalMulticast() {
		return true
	}
	for _, n := range blockedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func isLocalhostName(normHost string) bool {
	return normHost == "localhost" || strings.HasSuffix(normHost, ".localhost")
}

func parseCanonicalPort(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" || len(p) > 5 {
		return "", false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return "", false
		}
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return "", false
	}
	return strconv.Itoa(n), true
}

func parseAllowlist(raw string) map[string]bool {
	allowed := make(map[string]bool)
	for _, entry := range strings.Split(raw, ",") {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		host, port, err := net.SplitHostPort(e)
		canonPort, portOK := parseCanonicalPort(port)
		if err != nil || host == "" || !portOK {
			outLog.Printf("WARNING: invalid entry in ALLOWED_PRIVATE_UPSTREAMS ignored: %q (expected host:port)", e)
			continue
		}
		key := net.JoinHostPort(normalizeHost(host), canonPort)
		allowed[key] = true
	}
	return allowed
}

type pinnedAddrKey struct{}

type egressProxy struct {
	allowPrivate map[string]bool
	resolver     *net.Resolver
	transport    *http.Transport
	tunnelSem    chan struct{}
}

func newEgressProxy(allowPrivate map[string]bool) *egressProxy {
	baseDialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	ep := &egressProxy{
		allowPrivate: allowPrivate,
		resolver:     net.DefaultResolver,
		tunnelSem:    make(chan struct{}, maxActiveTunnels),
	}
	ep.transport = &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			pinned, ok := ctx.Value(pinnedAddrKey{}).(string)
			if !ok || pinned == "" {
				return nil, errors.New("validated IP address missing")
			}
			// Conectar siempre directamente a la IP validada (sin re-resolver DNS: anti DNS rebinding).
			return baseDialer.DialContext(ctx, network, pinned)
		},
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return ep
}

func (p *egressProxy) isAllowlisted(host, port string) bool {
	key := net.JoinHostPort(normalizeHost(host), strings.TrimSpace(port))
	return p.allowPrivate[key]
}

// resolveAndValidate resuelve el host y valida TODAS las IPs devueltas antes de abrir el socket.
// Devuelve la dirección ip:puerto validada para conectar directamente sin re-resolver DNS.
func (p *egressProxy) resolveAndValidate(ctx context.Context, host, port string) (string, error) {
	cleanHost := normalizeHost(host)
	cleanPort, portOK := parseCanonicalPort(port)
	if cleanHost == "" || !portOK {
		return "", errors.New("invalid destination")
	}
	target := net.JoinHostPort(cleanHost, cleanPort)
	allowlisted := p.isAllowlisted(cleanHost, cleanPort)

	if !allowlisted && isLocalhostName(cleanHost) {
		outLog.Printf("[BLOCKED] target=%s ip=127.0.0.1", target)
		return "", errBlockedTarget
	}

	var ips []net.IP
	if parsed := net.ParseIP(cleanHost); parsed != nil {
		ips = []net.IP{parsed}
	} else {
		lookupCtx, cancel := context.WithTimeout(ctx, dnsTimeout)
		addrs, err := p.resolver.LookupIPAddr(lookupCtx, cleanHost)
		cancel()
		if err != nil {
			return "", fmt.Errorf("DNS resolution error for %s: %w", cleanHost, err)
		}
		if len(addrs) == 0 {
			return "", fmt.Errorf("no DNS records for %s", cleanHost)
		}
		ips = make([]net.IP, 0, len(addrs))
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}

	// Comprobar TODAS las IPs resueltas (si alguna es privada/Tailscale/loopback y no está en allowlist, bloquear).
	if !allowlisted {
		for _, ip := range ips {
			if isBlockedIP(ip) {
				outLog.Printf("[BLOCKED] target=%s ip=%s", target, ip.String())
				return "", errBlockedTarget
			}
		}
	}

	// Preferir IPv4 si hay varias IPs válidas (evita fallos IPv6 en redes bridge sin salida IPv6).
	chosen := ips[0]
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			chosen = ip4
			break
		}
	}
	return net.JoinHostPort(chosen.String(), cleanPort), nil
}

var errBlockedTarget = errors.New("destination in private or restricted network blocked")

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *egressProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		// Permitir CONNECT sin puerto explícito asumiendo 443.
		if !strings.Contains(r.Host, ":") {
			host = r.Host
			port = "443"
		} else {
			http.Error(w, "invalid CONNECT destination", http.StatusBadRequest)
			return
		}
	}

	dialAddr, err := p.resolveAndValidate(r.Context(), host, port)
	if err != nil {
		if errors.Is(err, errBlockedTarget) {
			http.Error(w, "403 Forbidden: access to private/Tailscale network blocked", http.StatusForbidden)
			return
		}
		http.Error(w, "502 Bad Gateway: "+err.Error(), http.StatusBadGateway)
		return
	}

	if p.tunnelSem != nil {
		select {
		case p.tunnelSem <- struct{}{}:
			defer func() { <-p.tunnelSem }()
		default:
			http.Error(w, "429 Too Many Requests: active tunnel limit reached", http.StatusTooManyRequests)
			return
		}
	}

	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	upstreamConn, err := dialer.DialContext(r.Context(), "tcp", dialAddr)
	if err != nil {
		http.Error(w, "502 Bad Gateway: "+err.Error(), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hijacker.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		return
	}

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = upstreamConn.Close()
		_ = clientConn.Close()
		return
	}

	copyWithIdle := func(dst, src net.Conn, preBuffered io.Reader) {
		buf := make([]byte, 32*1024)
		if preBuffered != nil {
			_ = dst.SetWriteDeadline(time.Now().Add(tunnelIdleTimeout))
			_, _ = io.Copy(dst, preBuffered)
		}
		for {
			_ = src.SetReadDeadline(time.Now().Add(tunnelIdleTimeout))
			n, rErr := src.Read(buf)
			if n > 0 {
				_ = dst.SetWriteDeadline(time.Now().Add(tunnelIdleTimeout))
				if _, wErr := dst.Write(buf[:n]); wErr != nil {
					break
				}
			}
			if rErr != nil {
				break
			}
		}
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		var pre io.Reader
		if clientBuf.Reader.Buffered() > 0 {
			pre = io.LimitReader(clientBuf, int64(clientBuf.Reader.Buffered()))
		}
		copyWithIdle(upstreamConn, clientConn, pre)
	}()

	go func() {
		defer wg.Done()
		copyWithIdle(clientConn, upstreamConn, nil)
	}()

	wg.Wait()
	_ = upstreamConn.Close()
	_ = clientConn.Close()
}

var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	for _, connVal := range h.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if f := strings.TrimSpace(field); f != "" {
				h.Del(f)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}

func (p *egressProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || r.URL.Host == "" {
		http.Error(w, "this port (:3128) is an outbound HTTP/HTTPS proxy", http.StatusBadRequest)
		return
	}
	scheme := strings.ToLower(r.URL.Scheme)
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		http.Error(w, "unsupported scheme", http.StatusBadRequest)
		return
	}

	host := r.URL.Hostname()
	port := r.URL.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}

	dialAddr, err := p.resolveAndValidate(r.Context(), host, port)
	if err != nil {
		if errors.Is(err, errBlockedTarget) {
			http.Error(w, "403 Forbidden: access to private/Tailscale network blocked", http.StatusForbidden)
			return
		}
		http.Error(w, "502 Bad Gateway: "+err.Error(), http.StatusBadGateway)
		return
	}

	outCtx := context.WithValue(r.Context(), pinnedAddrKey{}, dialAddr)
	outReq := r.Clone(outCtx)
	outReq.RequestURI = ""
	outReq.URL.Scheme = scheme
	outReq.URL.Host = r.URL.Host
	stripHopByHopHeaders(outReq.Header)

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		http.Error(w, "502 Bad Gateway: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	respHeaders := resp.Header.Clone()
	stripHopByHopHeaders(respHeaders)
	for k, vals := range respHeaders {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// Streaming inmediato para respuestas SSE por HTTP plano (ej. llama-server local).
	if flusher, ok := w.(http.Flusher); ok && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		buf := make([]byte, 4096)
		for {
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				if _, wErr := w.Write(buf[:n]); wErr != nil {
					break
				}
				flusher.Flush()
			}
			if rErr != nil {
				break
			}
		}
		return
	}

	_, _ = io.Copy(w, resp.Body)
}

func newIngressProxy(upstreamRaw string) (http.Handler, error) {
	upstreamURL, err := url.Parse(upstreamRaw)
	if err != nil || upstreamURL.Scheme == "" || upstreamURL.Host == "" {
		return nil, fmt.Errorf("invalid UPSTREAM_URL %q", upstreamRaw)
	}
	transport := &http.Transport{
		Proxy: nil, // Nunca pasar tráfico interno diablet-gate -> diablet por ningún proxy
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          64,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1, // Streaming SSE sin buffering
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstreamURL)
			// Preserve canonical host and sanitized forwarding metadata for Secure cookies and CSWSH checks.
			pr.Out.Host = pr.In.Host
			if pr.In.TLS != nil {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			} else if xfp := strings.ToLower(strings.TrimSpace(pr.In.Header.Get("X-Forwarded-Proto"))); xfp == "https" || xfp == "http" {
				pr.Out.Header.Set("X-Forwarded-Proto", xfp)
			} else {
				pr.Out.Header.Del("X-Forwarded-Proto")
			}
			if pr.In.Host != "" {
				pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			} else {
				pr.Out.Header.Del("X-Forwarded-Host")
			}
			if origin := pr.In.Header.Get("Origin"); origin != "" {
				pr.Out.Header.Set("Origin", origin)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			outLog.Printf("ingress error (%s %s): %v", r.Method, r.URL.Path, err)
			http.Error(w, "Diablet temporarily unavailable", http.StatusBadGateway)
		},
	}
	return proxy, nil
}

func extractAllowedPhoenixProject(rawPath string) (string, bool) {
	if !strings.HasPrefix(rawPath, "/v1/projects/") || !strings.HasSuffix(rawPath, "/spans") {
		return "", false
	}
	lower := strings.ToLower(rawPath)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%2e") || strings.Contains(lower, "%00") {
		return "", false
	}
	proj := strings.TrimSuffix(strings.TrimPrefix(rawPath, "/v1/projects/"), "/spans")
	if proj == "" || len(proj) > 64 || proj == "." || proj == ".." {
		return "", false
	}
	for _, r := range proj {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
		if !ok {
			return "", false
		}
	}
	return proj, true
}

func isAllowedPhoenixSpanPath(rawPath string) bool {
	_, ok := extractAllowedPhoenixProject(rawPath)
	return ok
}

// newPhoenixIngestHandler expone un canal de solo escritura (POST /v1/projects/<proj>/spans)
// sobre un socket Unix 0600 dentro de un directorio 0700 inaccesible para el usuario agent.
func newPhoenixIngestHandler(upstreamRaw string) (http.Handler, error) {
	upstreamURL, err := url.Parse(upstreamRaw)
	if err != nil || upstreamURL.Scheme == "" || upstreamURL.Host == "" {
		return nil, fmt.Errorf("invalid PHOENIX_UPSTREAM_URL %q", upstreamRaw)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   3 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:    8,
			IdleConnTimeout: 60 * time.Second,
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.RawPath
		if rawPath == "" {
			rawPath = r.URL.Path
		}
		proj, ok := extractAllowedPhoenixProject(rawPath)
		if r.Method != http.MethodPost || !ok {
			http.Error(w, "403 Forbidden: write-only POST /v1/projects/<project>/spans", http.StatusForbidden)
			return
		}
		canonPath := "/v1/projects/" + proj + "/spans"
		target := upstreamURL.ResolveReference(&url.URL{Path: canonPath})
		body := http.MaxBytesReader(w, r.Body, maxPhoenixBodyBytes)
		outReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.String(), body)
		if err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			outReq.Header.Set("Content-Type", ct)
		} else {
			outReq.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(outReq)
		if err != nil {
			http.Error(w, "502 Bad Gateway: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			http.Error(w, "502 Bad Gateway: unexpected upstream redirect", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_, _ = io.WriteString(w, `{"ok":true}`)
		} else {
			_, _ = io.WriteString(w, `{"ok":false}`)
		}
	}), nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func main() {
	ingressAddr := envOr("GATE_INGRESS_ADDR", defaultIngressAddr)
	egressAddr := envOr("GATE_EGRESS_ADDR", defaultEgressAddr)
	upstreamRaw := envOr("UPSTREAM_URL", defaultUpstreamURL)
	allowRaw := strings.TrimSpace(os.Getenv("ALLOWED_PRIVATE_UPSTREAMS"))
	phoenixSock := strings.TrimSpace(os.Getenv("PHOENIX_SOCK_PATH"))
	phoenixUpstream := envOr("PHOENIX_UPSTREAM_URL", defaultPhoenixUpstream)

	ingressHandler, err := newIngressProxy(upstreamRaw)
	if err != nil {
		outLog.Fatalf("error configuring ingress: %v", err)
	}
	allowMap := parseAllowlist(allowRaw)
	egressHandler := newEgressProxy(allowMap)

	ingressSrv := &http.Server{
		Addr:              ingressAddr,
		Handler:           ingressHandler,
		ReadHeaderTimeout: 15 * time.Second,
	}
	egressSrv := &http.Server{
		Addr:              egressAddr,
		Handler:           egressHandler,
		ReadHeaderTimeout: 15 * time.Second,
	}

	var phoenixSrv *http.Server
	var phoenixLn net.Listener
	if phoenixSock != "" {
		phoenixHandler, err := newPhoenixIngestHandler(phoenixUpstream)
		if err != nil {
			outLog.Fatalf("error configuring Phoenix channel: %v", err)
		}
		if err := os.Chmod(filepath.Dir(phoenixSock), 0o700); err != nil {
			outLog.Fatalf("error setting 0700 permissions on %s: %v", filepath.Dir(phoenixSock), err)
		}
		_ = os.Remove(phoenixSock)
		ln, err := net.Listen("unix", phoenixSock)
		if err != nil {
			outLog.Fatalf("error creating Phoenix socket %s: %v", phoenixSock, err)
		}
		if err := os.Chmod(phoenixSock, 0o600); err != nil {
			_ = ln.Close()
			_ = os.Remove(phoenixSock)
			outLog.Fatalf("error setting 0600 permissions on %s: %v", phoenixSock, err)
		}
		phoenixLn = ln
		phoenixSrv = &http.Server{
			Handler:           phoenixHandler,
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	var allowedList []string
	for k := range allowMap {
		allowedList = append(allowedList, k)
	}
	outLog.Printf("Starting Diablet gate (Go stdlib, 0 deps)")
	outLog.Printf("Ingress %s -> %s (SSE + WebSocket /vnc/*)", ingressAddr, upstreamRaw)
	outLog.Printf("Egress  %s (blocks RFC1918/Tailscale/Loopback/LinkLocal/ULA; allowlist=%v)", egressAddr, allowedList)
	if phoenixSrv != nil {
		outLog.Printf("Phoenix socket %s (0600, write-only POST spans) -> %s", phoenixSock, phoenixUpstream)
	}

	errCh := make(chan error, 3)
	go func() {
		if err := ingressSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("ingress %s: %w", ingressAddr, err)
		}
	}()
	go func() {
		if err := egressSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("egress %s: %w", egressAddr, err)
		}
	}()
	if phoenixSrv != nil {
		go func() {
			if err := phoenixSrv.Serve(phoenixLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("phoenix socket %s: %w", phoenixSock, err)
			}
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	select {
	case sig := <-sigCh:
		outLog.Printf("Signal %v received, shutting down gate...", sig)
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = ingressSrv.Shutdown(shutCtx)
		_ = egressSrv.Shutdown(shutCtx)
		if phoenixSrv != nil {
			_ = phoenixSrv.Shutdown(shutCtx)
			_ = os.Remove(phoenixSock)
		}
	case err := <-errCh:
		if phoenixSock != "" {
			_ = os.Remove(phoenixSock)
		}
		outLog.Fatalf("fatal error: %v", err)
	}
}
