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
	reply, failure := b.post(ctx, body)
	if failure != nil {
		return "", failure
	}
	return contentText(reply["content"])
}

// post sends one chat request and returns the answer's message object.
func (b *chatBackend) post(ctx context.Context, body map[string]any) (map[string]any, *gatewayError) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, &gatewayError{502, "internal_error"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(payload))
	if err != nil {
		return nil, transportError(err)
	}
	req.Header.Set("Authorization", "Bearer "+b.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	defer resp.Body.Close()
	switch status := resp.StatusCode; {
	case status == 401 || status == 403:
		return nil, &gatewayError{502, "upstream_auth"}
	case status == 429 || status >= 500:
		return nil, &gatewayError{503, "upstream_unavailable"}
	case status < 200 || status >= 300:
		return nil, &gatewayError{502, "upstream_rejected"}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	if err != nil {
		return nil, transportError(err)
	}
	if len(data) > maxUpstreamBody {
		return nil, &gatewayError{503, "upstream_transport"}
	}
	var payloadObject struct {
		Choices []struct {
			Message map[string]any
		}
	}
	if err := json.Unmarshal(data, &payloadObject); err != nil {
		if json.Valid(data) {
			return nil, &gatewayError{502, "upstream_shape"}
		}
		return nil, &gatewayError{503, "upstream_transport"}
	}
	if len(payloadObject.Choices) == 0 {
		return nil, &gatewayError{502, "upstream_shape"}
	}
	return payloadObject.Choices[0].Message, nil
}

func contentText(content any) (string, *gatewayError) {
	switch content := content.(type) {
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
