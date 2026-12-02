package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const maxBody = 17 << 20

var (
	requestIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	modelTokenPattern = regexp.MustCompile(`^⟦cw-model-[0-9a-f]{16}⟧$`)
	modelLabelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	thinkBlock        = regexp.MustCompile(`(?is)<think>.*?</think>`)
)

var imageMIME = map[string]bool{
	"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true,
}
var audioFormat = map[string]string{
	"audio/wav": "wav", "audio/x-wav": "wav", "audio/mpeg": "mp3",
}

type task struct {
	kind, id, session, prompt, modelToken string
	media                                 *attachment
}

type attachment struct {
	mime, encoded string
}

func parseTask(data map[string]any) (task, bool) {
	var t task
	for key := range data {
		switch key {
		case "task_kind", "request_id", "session_key", "prompt", "media", "explicit", "model_token":
		default:
			return t, false
		}
	}
	t.kind, _ = data["task_kind"].(string)
	t.id, _ = data["request_id"].(string)
	t.prompt, _ = data["prompt"].(string)
	p, known := profiles[t.kind]
	if !known || !requestIDPattern.MatchString(t.id) || strings.TrimSpace(t.prompt) == "" ||
		utf8.RuneCountInString(t.prompt) > 200000 {
		return t, false
	}
	if session, exists := data["session_key"]; exists {
		var ok bool
		t.session, ok = session.(string)
		if !ok || utf8.RuneCountInString(t.session) > 256 {
			return t, false
		}
	}
	if p.reusable && t.session == "" {
		return t, false
	}
	if explicit, exists := data["explicit"]; exists {
		if _, ok := explicit.(bool); !ok {
			return t, false
		}
	}
	if token := data["model_token"]; token != nil {
		t.modelToken, _ = token.(string)
		if !modelTokenPattern.MatchString(t.modelToken) || !strings.Contains(t.prompt, t.modelToken) {
			return t, false
		}
	}

	media := data["media"]
	image := t.kind == "vision" || (t.kind == "proactive" && media != nil)
	audio := t.kind == "voice_transcript"
	if !image && !audio {
		return t, media == nil
	}
	obj, ok := media.(map[string]any)
	if !ok || len(obj) != 2 {
		return t, false
	}
	mime, _ := obj["mime_type"].(string)
	encoded, _ := obj["data_base64"].(string)
	if (image && !imageMIME[mime]) || (audio && audioFormat[mime] == "") ||
		encoded == "" || len(encoded) > 16<<20 || strings.ContainsAny(encoded, "\r\n") {
		return t, false
	}
	if _, err := base64.StdEncoding.DecodeString(encoded); err != nil {
		return t, false
	}
	t.media = &attachment{mime, encoded}
	return t, true
}

func (t task) modelTier(p profile) string {
	if p.tier == "default" && t.media != nil && imageMIME[t.media.mime] {
		return "vision"
	}
	return p.tier
}

func filledPrompt(prompt, token, model string) string {
	if token == "" {
		return prompt
	}
	label, _, _ := strings.Cut(strings.TrimSpace(model), "@")
	if i := strings.LastIndexByte(label, '/'); i >= 0 {
		label = label[i+1:]
	}
	if !modelLabelPattern.MatchString(label) {
		label = "未知"
	}
	return strings.ReplaceAll(prompt, token, label)
}

func userContent(prompt string, media *attachment) any {
	if media == nil {
		return prompt
	}
	parts := []map[string]any{{"type": "text", "text": prompt}}
	if imageMIME[media.mime] {
		return append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]string{"url": "data:" + media.mime + ";base64," + media.encoded},
		})
	}
	return append(parts, map[string]any{
		"type":        "input_audio",
		"input_audio": map[string]string{"data": media.encoded, "format": audioFormat[media.mime]},
	})
}

func schemaHint(fields []field) string {
	var hint strings.Builder
	hint.WriteString("Return exactly this JSON object (all keys required, no others):")
	for _, f := range fields {
		fmt.Fprintf(&hint, "\n  %q: ", f.name)
		switch {
		case f.boolean:
			hint.WriteString("true or false")
		case len(f.enum) != 0:
			values := make([]string, len(f.enum))
			for i, value := range f.enum {
				values[i] = fmt.Sprintf("%q", value)
			}
			hint.WriteString("one of " + strings.Join(values, ", "))
		default:
			fmt.Fprintf(&hint, "string, at most %d characters", f.max)
			if f.nonempty {
				hint.WriteString(", not empty")
			}
		}
	}
	for _, f := range fields {
		switch f.name {
		case "decision":
			hint.WriteString("\nWhen decision is \"SILENT\" the draft must be an empty string.")
		case "mode":
			hint.WriteString("\nstart and end are filled only when mode is \"window\"; otherwise both are \"\".")
		case "speech_detected":
			hint.WriteString("\nWhen speech_detected is false the transcript must be an empty string.")
		}
	}
	return hint.String()
}

func parseStructured(text string, fields []field) map[string]any {
	start := strings.IndexByte(text, '{')
	if start < 0 {
		return nil
	}
	var value map[string]any
	if err := json.NewDecoder(strings.NewReader(text[start:])).Decode(&value); err != nil || len(value) != len(fields) {
		return nil
	}
	for _, f := range fields {
		if f.boolean {
			if _, ok := value[f.name].(bool); !ok {
				return nil
			}
			continue
		}
		s, ok := value[f.name].(string)
		if !ok || utf8.RuneCountInString(s) > f.max || (f.nonempty && strings.TrimSpace(s) == "") ||
			strings.Contains(strings.ToLower(s), "<think>") || (len(f.enum) != 0 && !slices.Contains(f.enum, s)) {
			return nil
		}
	}

	if decision, ok := value["decision"].(string); ok {
		draft, reason := value["draft"].(string), value["reason"].(string)
		if strings.TrimSpace(reason) == "" || (decision == "SILENT" && draft != "") ||
			(decision == "SPEAK" && strings.TrimSpace(draft) == "") {
			return nil
		}
	}
	if mode, ok := value["mode"].(string); ok {
		start, end := value["start"].(string), value["end"].(string)
		if mode == "window" {
			if strings.TrimSpace(start) == "" || strings.TrimSpace(end) == "" {
				return nil
			}
		} else if start != "" || end != "" {
			return nil
		}
	}
	if speech, ok := value["speech_detected"].(bool); ok {
		if speech != (strings.TrimSpace(value["transcript"].(string)) != "") {
			return nil
		}
	}
	return value
}
