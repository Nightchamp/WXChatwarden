package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

func reply(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Server", "chatwarden-gateway")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func fail(w http.ResponseWriter, status int, kind string) {
	reply(w, status, map[string]any{"ok": false, "error": map[string]string{"kind": kind}})
}

func nativeHandler(m *manager, key string) http.Handler {
	expected := []byte("Bearer " + key)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		policy := m.search != nil && r.RequestURI == searchPolicyRoute
		switch r.Method {
		case http.MethodGet:
			if r.RequestURI != "/health" && !policy {
				fail(w, 404, "not_found")
				return
			}
		case http.MethodPost:
		default:
			w.Header().Set("Allow", "GET, POST")
			fail(w, 405, "method_not_allowed")
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), expected) != 1 {
			fail(w, 401, "unauthorized")
			return
		}
		if policy {
			m.searchPolicy(w, r)
			return
		}
		if r.Method == http.MethodGet {
			reply(w, 200, m.health())
			return
		}
		if r.RequestURI != "/v1/execute" {
			fail(w, 404, "not_found")
			return
		}
		if r.ContentLength <= 0 || r.ContentLength > maxBody {
			fail(w, 400, "invalid_request")
			return
		}
		var data map[string]any
		body := make([]byte, r.ContentLength)
		if _, err := io.ReadFull(r.Body, body); err != nil || json.Unmarshal(body, &data) != nil {
			fail(w, 400, "invalid_request")
			return
		}
		t, ok := parseTask(data)
		if !ok {
			fail(w, 400, "invalid_request")
			return
		}
		result, failure := m.execute(r.Context(), t)
		if failure != nil {
			fail(w, failure.status, failure.kind)
			return
		}
		reply(w, 200, result)
	})
}

func getEnv(name, defaultValue string) string {
	if value, exists := os.LookupEnv(name); exists {
		return value
	}
	return defaultValue
}

func initKey(path string) error {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gateway-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.WriteString(base64.RawURLEncoding.EncodeToString(random[:]))
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	// Publish a complete key without overwriting an existing key.
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func loadKey(path string, initialize bool) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && initialize {
		if err = initKey(path); err == nil {
			data, err = os.ReadFile(path)
		}
	}
	if err != nil {
		return "", fmt.Errorf("read gateway key: %w", err)
	}
	key := strings.TrimSpace(string(data))
	if utf8.RuneCountInString(key) < 32 {
		return "", errors.New("gateway key must be at least 32 characters")
	}
	return key, nil
}

func nativeFromEnv() (http.Handler, error) {
	base := strings.TrimSpace(os.Getenv("CW_LLM_BASE_URL"))
	apiKey := strings.TrimSpace(os.Getenv("CW_LLM_API_KEY"))
	defaultModel := strings.TrimSpace(os.Getenv("CW_LLM_MODEL"))
	if base == "" || apiKey == "" || defaultModel == "" {
		return nil, errors.New("CW_LLM_BASE_URL, CW_LLM_API_KEY and CW_LLM_MODEL are required")
	}
	endpoint, err := url.Parse(base)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return nil, errors.New("invalid CW_LLM_BASE_URL")
	}
	turns, err := strconv.Atoi(strings.TrimSpace(getEnv("CW_SESSION_TURNS", "3")))
	if err != nil {
		return nil, errors.New("invalid CW_SESSION_TURNS")
	}
	key, err := loadKey(getEnv("CW_GATEWAY_KEY_FILE", "/etc/chatwarden/secrets/gateway.key"),
		os.Getenv("CW_GATEWAY_INIT_KEY") == "1")
	if err != nil {
		return nil, err
	}
	models := map[string]string{"default": defaultModel}
	for _, tier := range []string{"fast", "vision", "audio"} {
		value := strings.TrimSpace(os.Getenv("CW_LLM_MODEL_" + strings.ToUpper(tier)))
		if value != "" {
			models[tier] = value
		}
	}
	backend := &chatBackend{
		url: strings.TrimRight(base, "/") + "/chat/completions",
		key: apiKey, models: models,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	m := newManager(backend, max(2, min(6, turns)))
	if config := os.Getenv("CW_SEARCH_CONFIG"); config != "" {
		state := getEnv("CW_SEARCH_STATE_FILE", "")
		if state == "" { // next to the key, the gateway's own volume
			state = filepath.Join(filepath.Dir(getEnv("CW_GATEWAY_KEY_FILE", "/etc/chatwarden/secrets/gateway.key")), "search-provider")
		}
		if m.search, err = newSearcher(config, state, os.Getenv("CW_SEARCH_PROVIDER")); err != nil {
			return nil, err
		}
	}
	return nativeHandler(m, key), nil
}

func runServer() error {
	host := getEnv("CW_GATEWAY_HOST", "127.0.0.1")
	port, err := strconv.Atoi(getEnv("CW_GATEWAY_PORT", "8643"))
	if err != nil || port < 1 || port > 65535 {
		return errors.New("invalid CW_GATEWAY_PORT")
	}
	var handler http.Handler
	target, socket := os.Getenv("CW_GATEWAY_RELAY_URL"), os.Getenv("CW_GATEWAY_RELAY_SOCKET")
	if target != "" || socket != "" {
		handler, err = relayHandler(host, port, target, os.Getenv("CW_GATEWAY_RELAY_ROUTES"),
			socket, os.Getenv("CW_GATEWAY_RELAY_PEERS"))
	} else {
		handler, err = nativeFromEnv()
	}
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr: net.JoinHostPort(host, strconv.Itoa(port)), Handler: handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
		}
	}()
	log.Printf("chatwarden gateway listening on %s", listener.Addr())
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		stop()
		<-closed
		return err
	}
	<-closed
	return nil
}

func main() {
	if err := runServer(); err != nil {
		log.Fatal(err)
	}
}
