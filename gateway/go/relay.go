package main

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var relayPath = regexp.MustCompile(`^/[a-zA-Z0-9_-]+(?:/[a-zA-Z0-9_-]+)*$`)

func relayHandler(host string, port int, upstream, allowed string) (http.Handler, error) {
	bind, err := netip.ParseAddr(host)
	if err != nil || !(bind.IsLoopback() || bind.IsPrivate()) || bind.Zone() != "" {
		return nil, errors.New("relay requires a literal private or loopback listen address")
	}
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
		DialContext:        (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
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
