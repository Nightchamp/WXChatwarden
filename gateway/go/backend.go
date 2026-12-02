package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
)

const maxUpstreamBody = 8 << 20

type gatewayError struct {
	status int
	kind   string
}

type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type chatBackend struct {
	url, key string
	models   map[string]string
	client   *http.Client
}

func (b *chatBackend) model(tier string) string {
	if model := b.models[tier]; model != "" {
		return model
	}
	return b.models["default"]
}

func transportError(err error) *gatewayError {
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout()) {
		return &gatewayError{504, "timeout"}
	}
	return &gatewayError{503, "upstream_transport"}
}

func (b *chatBackend) complete(ctx context.Context, messages []message, tier string, jsonMode bool) (string, *gatewayError) {
	body := map[string]any{"model": b.model(tier), "messages": messages}
	if jsonMode {
		body["response_format"] = map[string]string{"type": "json_object"}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", &gatewayError{502, "internal_error"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(payload))
	if err != nil {
		return "", transportError(err)
	}
	req.Header.Set("Authorization", "Bearer "+b.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return "", transportError(err)
	}
	defer resp.Body.Close()
	switch status := resp.StatusCode; {
	case status == 401 || status == 403:
		return "", &gatewayError{502, "upstream_auth"}
	case status == 429 || status >= 500:
		return "", &gatewayError{503, "upstream_unavailable"}
	case status < 200 || status >= 300:
		return "", &gatewayError{502, "upstream_rejected"}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	if err != nil {
		return "", transportError(err)
	}
	if len(data) > maxUpstreamBody {
		return "", &gatewayError{503, "upstream_transport"}
	}
	var payloadObject struct {
		Choices []struct {
			Message struct{ Content any }
		}
	}
	if err := json.Unmarshal(data, &payloadObject); err != nil {
		if json.Valid(data) {
			return "", &gatewayError{502, "upstream_shape"}
		}
		return "", &gatewayError{503, "upstream_transport"}
	}
	if len(payloadObject.Choices) == 0 {
		return "", &gatewayError{502, "upstream_shape"}
	}
	switch content := payloadObject.Choices[0].Message.Content.(type) {
	case string:
		return content, nil
	case []any:
		var buffer bytes.Buffer
		for _, part := range content {
			if obj, ok := part.(map[string]any); ok {
				text, exists := obj["text"]
				if !exists {
					continue
				}
				value, ok := text.(string)
				if !ok {
					return "", &gatewayError{502, "upstream_shape"}
				}
				buffer.WriteString(value)
			}
		}
		return buffer.String(), nil
	default:
		return "", &gatewayError{502, "upstream_shape"}
	}
}
