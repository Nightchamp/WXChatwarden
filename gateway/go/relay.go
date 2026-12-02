package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var relayPath = regexp.MustCompile(`^/[a-zA-Z0-9_-]+(?:/[a-zA-Z0-9_-]+)*$`)

func relayHandler(host string, port int, upstream, allowed, socket, allowedPeers string) (http.Handler, error) {
	bind, err := netip.ParseAddr(host)
	if err != nil || !(bind.IsLoopback() || bind.IsPrivate()) || bind.Zone() != "" {
		return nil, errors.New("relay requires a literal private or loopback listen address")
	}
	peers := make(map[netip.Addr]bool)
	if allowedPeers != "" {
		for _, raw := range strings.Split(allowedPeers, ",") {
			peer, err := netip.ParseAddr(strings.TrimSpace(raw))
			if err != nil || peer.Zone() != "" || peer.IsUnspecified() {
				return nil, errors.New("CW_GATEWAY_RELAY_PEERS requires comma-separated literal IP addresses")
			}
			peers[peer.Unmap()] = true
		}
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	dial := dialer.DialContext
	var target *url.URL
	if socket != "" {
		if upstream != "" || len(peers) == 0 || !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
			return nil, errors.New("Unix relay requires an absolute socket path, explicit peers and no relay URL")
		}
		target = &url.URL{Scheme: "http", Host: "localhost"}
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		}
	} else {
		target, err = loopbackRelayTarget(upstream, bind, port)
		if err != nil {
			return nil, err
		}
	}
	routes := make(map[string]bool)
	for _, entry := range strings.Split(allowed, ",") {
		method, path, found := strings.Cut(strings.TrimSpace(entry), " ")
		if !found || (method != "GET" && method != "POST") || !relayPath.MatchString(path) {
			return nil, errors.New("CW_GATEWAY_RELAY_ROUTES requires comma-separated METHOD /path entries")
		}
		routes[method+" "+path] = true
	}

	// Use a dedicated direct transport. Proxy environment variables and inbound
	// forwarding headers must not redirect requests or credentials.
	transport := &http.Transport{
		DialContext:        dial,
		IdleConnTimeout:    30 * time.Second,
		DisableCompression: true,
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(target)
			// The upstream owns endpoint authentication and query validation.
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.URL.ForceQuery = p.In.URL.ForceQuery
			p.Out.Header.Del("Idempotency-Key")
			p.Out.Header.Del("X-Idempotency-Key")
			p.Out.GetBody = nil
		},
		Transport: transport,
		ErrorLog:  log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			failure := transportError(err)
			fail(w, failure.status, failure.kind)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(peers) != 0 {
			source, err := netip.ParseAddrPort(r.RemoteAddr)
			if err != nil || !peers[source.Addr().Unmap()] {
				fail(w, 403, "wrong_peer")
				return
			}
		}
		if !routes[r.Method+" "+r.URL.EscapedPath()] {
			fail(w, 404, "not_found")
			return
		}
		if len(r.Header.Values("Authorization")) > 1 || r.Header.Get("Upgrade") != "" ||
			(r.Method == "POST" && (r.ContentLength <= 0 || r.ContentLength > maxBody)) ||
			(r.Method == "GET" && r.ContentLength != 0) {
			fail(w, 400, "invalid_request")
			return
		}
		proxy.ServeHTTP(w, r)
	}), nil
}

func loopbackRelayTarget(upstream string, bind netip.Addr, port int) (*url.URL, error) {
	target, err := url.Parse(upstream)
	if err != nil || target.Scheme != "http" || target.User != nil ||
		target.Path != "" || target.RawQuery != "" || target.ForceQuery || target.Fragment != "" {
		return nil, errors.New("relay upstream must be a loopback HTTP origin")
	}
	address, err := netip.ParseAddr(target.Hostname())
	targetPort, portErr := strconv.Atoi(target.Port())
	if err != nil || !address.IsLoopback() || address.Zone() != "" ||
		portErr != nil || targetPort < 1 || targetPort > 65535 || (address == bind && port == targetPort) {
		return nil, errors.New("relay upstream must use a distinct loopback listener and explicit port")
	}
	return target, nil
}
