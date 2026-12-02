package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRelayPreservesBackendAuthorizationAndEnvelope(t *testing.T) {
	const normalKey = "Bearer synthetic-normal"
	const ownerKey = "Bearer synthetic-owner"
	var submissions atomic.Int32

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := normalKey
		if strings.HasPrefix(r.URL.Path, "/v1/private-job") {
			key = ownerKey
		}
		if r.Header.Get("Authorization") != key {
			fail(w, 401, "unauthorized")
			return
		}
		if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" {
			t.Error("untrusted forwarding headers reached upstream")
		}
		if r.Method == "GET" {
			reply(w, 200, map[string]string{"id": r.URL.Query().Get("id")})
			return
		}
		submissions.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(202)
		_, _ = w.Write(body)
	}))
	defer backend.Close()

	handler, err := relayHandler("127.0.0.1", 8643, backend.URL,
		"POST /v1/execute,POST /v1/private-job,GET /v1/private-job/status", "", "")
	if err != nil {
		t.Fatal(err)
	}
	const testBody = `{"urls":["https://example.com/"],"request_id":"test","media":{"a":"b"}}`
	for _, tc := range []struct {
		method, path, key string
		status            int
		wantBody          string
	}{
		{"POST", "/v1/execute", normalKey, 202, testBody},
		{"POST", "/v1/private-job", normalKey, 401, ""},
		{"POST", "/v1/private-job", ownerKey, 202, testBody},
		{"GET", "/v1/private-job/status?id=test%3A1", ownerKey, 200, `{"id":"test:1"}`},
		{"GET", "/v1/private-job/status?id=test%3A1", normalKey, 401, ""},
		{"POST", "/v1/unlisted", ownerKey, 404, ""},
		{"POST", "/v1/%65xecute", normalKey, 404, ""},
	} {
		t.Run(tc.method+" "+tc.path+" "+tc.key, func(t *testing.T) {
			body := ""
			if tc.method == "POST" {
				body = testBody
			}
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(body))
			req.Header.Set("Authorization", tc.key)
			req.Header.Set("X-Forwarded-For", "198.51.100.1")
			req.Header.Set("Forwarded", "for=198.51.100.1")
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != tc.status || (tc.wantBody != "" && strings.TrimSpace(res.Body.String()) != tc.wantBody) {
				t.Fatalf("got %d %s, want %d %s", res.Code, res.Body, tc.status, tc.wantBody)
			}
		})
	}
	if got := submissions.Load(); got != 2 {
		t.Fatalf("unexpected upstream submission count: %d", got)
	}
}

func TestRelayRejectsUntrustedTargetsAndSelf(t *testing.T) {
	for _, target := range []string{
		"http://127.0.0.1:8643", "http://localhost:8645", "http://192.0.2.1:8645",
		"http://user@127.0.0.1:8645", "http://127.0.0.1:8645/path", "http://127.0.0.1:8645?",
	} {
		if _, err := relayHandler("127.0.0.1", 8643, target, "GET /healthz", "", ""); err == nil {
			t.Fatalf("accepted %s", target)
		}
	}
	if _, err := relayHandler("0.0.0.0", 8643, "http://127.0.0.1:8645", "GET /healthz", "", ""); err == nil {
		t.Fatal("accepted a wildcard relay listener")
	}
}

func TestRelayUpstreamDownReturnsJSON(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	endpoint := backend.URL
	backend.Close()
	target, _ := url.Parse(endpoint)
	host, port, _ := net.SplitHostPort(target.Host)
	closedPort, _ := strconv.Atoi(port)
	listenPort := 8643
	if closedPort == listenPort {
		listenPort++
	}
	handler, err := relayHandler(host, listenPort, endpoint, "GET /healthz", "", "")
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest("GET", "/healthz", nil))
	if res.Code != 503 || !strings.Contains(res.Body.String(), "upstream_transport") {
		t.Fatalf("unexpected relay failure: %d %s", res.Code, res.Body)
	}
}

func TestUnixRelayChecksDirectPeerBeforeForwarding(t *testing.T) {
	directory, err := os.MkdirTemp("", "cw-relay-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	path := filepath.Join(directory, "backend.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	backend := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("X-Forwarded-For") != "" {
			t.Error("unexpected forwarded headers")
		}
		w.WriteHeader(202)
	})}
	defer backend.Close()
	go backend.Serve(listener)
	for _, opts := range []struct{ url, path, peers string }{
		{"", path, ""}, {"", "relative.sock", "192.0.2.2"},
		{"http://127.0.0.1:9643", path, "192.0.2.2"}, {"", path, "localhost"},
	} {
		if _, err := relayHandler("127.0.0.1", 8643, opts.url, "POST /v1/example", opts.path, opts.peers); err == nil {
			t.Fatalf("accepted invalid socket or peer configuration: %+v", opts)
		}
	}
	handler, err := relayHandler("127.0.0.1", 8643, "", "POST /v1/example", path, "192.0.2.2")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		peer   string
		status int
	}{
		{"192.0.2.1:1234", 403}, {"192.0.2.2:1234", 202},
	} {
		req := httptest.NewRequest("POST", "/v1/example", strings.NewReader("{}"))
		req.RemoteAddr = tc.peer
		req.Header.Set("Authorization", "Bearer synthetic")
		req.Header.Set("X-Forwarded-For", "192.0.2.2")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != tc.status {
			t.Fatalf("got %d, want %d", res.Code, tc.status)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected upstream calls: %d", calls.Load())
	}
}
