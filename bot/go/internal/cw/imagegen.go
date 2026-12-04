// Port of bot/chatwarden/imagegen.py.
package cw

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

// ImageGenerationRejectedError is core.ImageGenerationRejectedError.
type ImageGenerationRejectedError struct{ msg string }

func (e *ImageGenerationRejectedError) Error() string  { return e.msg }
func (e *ImageGenerationRejectedError) PyName() string { return "ImageGenerationRejectedError" }

// ImageGenerationQuotaError is core.ImageGenerationQuotaError.
type ImageGenerationQuotaError struct{ msg string }

func (e *ImageGenerationQuotaError) Error() string  { return e.msg }
func (e *ImageGenerationQuotaError) PyName() string { return "ImageGenerationQuotaError" }

func isImageGenMarker(text string) bool {
	value := pystr.Strip(text)
	if value == IMAGE_GEN_MARKER {
		return true
	}
	if _IMAGE_GEN_MULTILINE_PREFIX_RE.Match(value) != nil {
		return true
	}
	if _IMAGE_GEN_INLINE_MARKER_RE.FullMatch(value) != nil {
		return true
	}
	m := _IMAGE_GEN_PREFIX_PROMPT_RE.FullMatch(value)
	return m != nil && pystr.Strip(m.Named("prompt")) != ""
}

func isInternalImageGenMarkerLike(text string) bool {
	value := pystr.Strip(strings.ReplaceAll(text, "\x00", ""))
	if isImageGenMarker(value) {
		return false
	}
	return _IMAGE_GEN_MARKER_LIKE_RE.FullMatch(value) != nil || _IMAGE_GEN_MARKER_TRAILING_TEXT_LIKE_RE.FullMatch(value) != nil
}

func imageGenEnabled() bool {
	_, err := os.Stat(IMAGE_GEN_DISABLE_FILE)
	return err != nil
}

var (
	landscapeRe = pyre.MustCompile(`(横版|横图|横向|landscape|16\s*[:：x×]\s*9)`)
	portraitRe  = pyre.MustCompile(`(竖版|竖图|竖向|portrait|9\s*[:：x×]\s*16)`)
)

func imageGenAspectRatio(text string) string {
	value := strings.ToLower(text)
	if landscapeRe.Has(value) {
		return "landscape"
	}
	if portraitRe.Has(value) {
		return "portrait"
	}
	return "square"
}

// imageGenExplicitPrompt returns (prompt, true) when the 生成图片： prefix is
// present, ("", false) when it is absent.
func imageGenExplicitPrompt(text string, botNames ...string) (string, bool) {
	value := pystr.Strip(strings.ReplaceAll(text, "\x00", ""))
	var known []string
	for _, n := range botNames {
		n = pystr.Strip(n)
		if n != "" && !containsString(known, n) {
			known = append(known, n)
		}
	}
	for value != "" {
		removed := false
		for _, name := range known {
			for _, sigil := range []string{"@", "＠"} {
				mention := sigil + name
				if !strings.HasPrefix(value, mention) {
					continue
				}
				rest := value[len(mention):]
				if rest != "" && !strings.ContainsRune(_IMAGE_GEN_MENTION_SPACES, []rune(rest)[0]) {
					continue
				}
				value = strings.TrimLeft(rest, _IMAGE_GEN_MENTION_SPACES)
				removed = true
				break
			}
			if removed {
				break
			}
		}
		if !removed {
			break
		}
	}
	m := _IMAGE_GEN_EXPLICIT_COMMAND_RE.FullMatch(value)
	if m == nil {
		return "", false
	}
	prompt := pystr.Strip(m.Named("prompt"))
	if pystr.Len(prompt) > 4000 {
		prompt = pystr.RStrip(pystr.Head(prompt, 4000))
	}
	return prompt, true
}

var leadingMentionsRe = pyre.MustCompile(`^(?:@\S+[\s   ]*)+`)

func imageGenPrompt(text string) string {
	value := pystr.Strip(strings.ReplaceAll(text, "\x00", ""))
	value = pystr.Strip(leadingMentionsRe.Sub("", value))
	if pystr.Len(value) > 4000 {
		value = pystr.RStrip(pystr.Head(value, 4000))
	}
	return value
}

func imageGenRoutedPrompt(routeReply, currentText string) string {
	value := pystr.Strip(strings.ReplaceAll(routeReply, "\x00", ""))
	if value == IMAGE_GEN_MARKER {
		return imageGenPrompt(currentText)
	}
	if m := _IMAGE_GEN_INLINE_MARKER_RE.FullMatch(value); m != nil {
		return imageGenPrompt(m.Named("prompt"))
	}
	if m := _IMAGE_GEN_PREFIX_PROMPT_RE.FullMatch(value); m != nil {
		if compiled := pystr.Strip(m.Named("prompt")); compiled != "" {
			return imageGenPrompt(compiled)
		}
	}
	m := _IMAGE_GEN_MULTILINE_PREFIX_RE.Match(value)
	if m == nil {
		return ""
	}
	compiled := pystr.Strip(pystr.From(value, m.End()))
	if compiled == "" {
		return imageGenPrompt(currentText)
	}
	return imageGenPrompt(compiled)
}

func imageEditPrompt(text string) string {
	request := imageGenPrompt(text)
	if request == "" {
		return ""
	}
	prefix := "请以提供的参考图片为基础进行编辑或生成。除非用户明确要求改变，" +
		"尽量保持参考图中主体的身份、脸部特征、发型和主要外观一致，" +
		"只改变用户明确指定的内容。用户要求："
	return pystr.RStrip(pystr.Head(prefix+request, 4000))
}

var stickerWordRe = pyre.MustCompile(`(?:表情|贴纸|sticker|emoji)`, pyre.I)

func imageEditIntent(text string) bool {
	value := pystr.Strip(strings.ReplaceAll(text, "\x00", ""))
	if stickerWordRe.Has(value) {
		return false
	}
	for _, p := range _IMAGE_EDIT_PATTERNS {
		if p.Has(value) {
			return true
		}
	}
	return false
}

var genericCorrectionTargets = pyrt.StrSet("这个", "这样", "这张图", "这幅图", "这个图", "这版", "这一版")

func _image_edit_correction_intent(text string) bool {
	value := imageGenPrompt(text)
	if value == "" {
		return false
	}
	if _IMAGE_EDIT_CORRECTION_EXPLICIT_RE.Has(value) {
		return true
	}
	for _, p := range []*pyre.Regexp{_IMAGE_EDIT_CORRECTION_TARGET_FIRST_RE, _IMAGE_EDIT_CORRECTION_TARGET_SUFFIX_RE} {
		m := p.Search(value)
		if m == nil {
			continue
		}
		target := strings.Trim(m.Named("target"), " 「『“\"」』”")
		if target != "" && !genericCorrectionTargets[target] {
			return true
		}
	}
	return false
}

var (
	editAdviceRe = pyre.MustCompile(`(?:哪个|哪种|哪一个|如何|怎么|怎么样|为什么|是否|会不会|`+
		`是不是|对不对|错没错|错了吗|写错了吗|改错了吗|弄错了吗|搞错了吗|`+
		`重写吗|重做吗|重新写吗|重新做吗|再来一版吗|再做一版吗|`+
		`好看吗|合适吗|建议|觉得)`, pyre.I)
	editQuestionTailRe = pyre.MustCompile(`(?:`+
		`(?:应(?:该|当)?|正确(?:的)?|准确(?:的)?).{1,80}[？?]`+
		`|(?:才对|才正确|才是对的)\s*[？?]`+
		`)\s*$`, pyre.I)
)

func imageEditFollowupIntent(text string) bool {
	value := pystr.Strip(strings.ReplaceAll(text, "\x00", ""))
	if value == "" {
		return false
	}
	if editAdviceRe.Has(value) {
		return false
	}
	if imageEditIntent(value) {
		return true
	}
	if _IMAGE_EDIT_FOLLOWUP_ACTION_RE.Has(value) {
		return true
	}
	if _IMAGE_EDIT_REFERENCE_REPEAT_RE.FullMatch(imageGenPrompt(value)) != nil {
		return true
	}
	if editQuestionTailRe.Has(imageGenPrompt(value)) {
		return false
	}
	return _image_edit_correction_intent(value)
}

func imageEditNeedsRecentContext(text string) bool {
	return _IMAGE_EDIT_GENERIC_EXECUTION_RE.Has(pystr.Strip(strings.ReplaceAll(text, "\x00", "")))
}

func imageEditContextualPrompt(currentText, quoteContext string) string {
	current := imageGenPrompt(currentText)
	context := pystr.Strip(strings.ReplaceAll(quoteContext, "\x00", ""))
	if pystr.Len(context) > 1800 {
		context = pystr.Tail(context, 1800)
	}
	if current == "" || context == "" {
		return current
	}
	return pystr.RStrip(pystr.Head("执行当前用户对这张参考图的修改请求。当前命令："+
		current+
		"\n\n这张图附近最近对话中已经明确过修改方向；只提取其中与当前参考图直接相关、"+
		"最近一次已经说清楚的视觉修改要求并落实，不要把无关聊天内容当成编辑指令。"+
		"\n最近引用上下文：\n"+
		context, 3800))
}

// ImageGenResult is call_image_gen's result.
type ImageGenResult struct {
	Path           string
	Provider       string
	Model          string
	AspectRatio    string
	Bytes          int
	Elapsed        float64
	QueueWait      float64
	ReferenceImage bool
}

var _IMAGE_GEN_SEM = make(chan struct{}, 1)

// imageReferencePayload is core._image_reference_payload.
func imageReferencePayload(path string) (string, string, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", pyrt.NewErr("RuntimeError", "image generation reference missing: %s", path)
	}
	if info.Size() <= 0 || info.Size() > int64(IMAGE_GEN_REFERENCE_MAX_BYTES) {
		return "", "", errors.New("image generation reference has invalid size")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	mime := ""
	switch {
	case bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")):
		mime = "image/png"
	case bytes.HasPrefix(raw, []byte("\xff\xd8\xff")):
		mime = "image/jpeg"
	case bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")):
		mime = "image/gif"
	case bytes.HasPrefix(raw, []byte("RIFF")) && len(raw) >= 12 && string(raw[8:12]) == "WEBP":
		mime = "image/webp"
	default:
		return "", "", errors.New("image generation reference is not a supported raster image")
	}
	return mime, b64(raw), nil
}

func callImageGen(prompt, aspect, chatName, referencePath string) (*ImageGenResult, error) {
	if !imageGenEnabled() {
		return nil, errors.New("image generation is disabled by runtime kill switch")
	}
	prompt = pystr.Strip(prompt)
	if aspect == "" {
		aspect = "square"
	}
	aspect = strings.ToLower(pystr.Strip(aspect))
	if prompt == "" {
		return nil, errors.New("image generation prompt is empty")
	}
	if aspect != "square" && aspect != "landscape" && aspect != "portrait" {
		return nil, pyrt.NewErr("RuntimeError", "invalid image generation aspect ratio: %s", pyrt.Repr(aspect))
	}
	if IMAGE_GEN_ENDPOINT == "" {
		return nil, errors.New("image generation endpoint is empty")
	}
	rawKey, err := os.ReadFile(IMAGE_GEN_KEY_FILE)
	if err != nil {
		return nil, pyrt.NewErr("RuntimeError", "image generation auth key missing: %s", IMAGE_GEN_KEY_FILE)
	}
	key := pystr.Strip(string(rawKey))
	if key == "" {
		return nil, errors.New("image generation auth key is empty")
	}
	payload := pyjson.NewObject().Set("prompt", prompt).Set("aspect_ratio", aspect)
	if referencePath != "" {
		mime, data, err := imageReferencePayload(referencePath)
		if err != nil {
			return nil, err
		}
		payload.Set("reference_image_mime", mime).Set("reference_image_b64", data)
	}
	chat := chatName
	if chat == "" {
		chat = "unknown"
	}
	waitStarted := pyrt.Monotonic()
	_IMAGE_GEN_SEM <- struct{}{}
	defer func() { <-_IMAGE_GEN_SEM }()
	queueWait := pyrt.Monotonic() - waitStarted
	started := pyrt.Monotonic()
	pyrt.Log("[v3.22-imagegen] " +
		"chat=" + pyrt.Repr(chat) + " " +
		"generate_start=yes aspect=" + aspect + " " +
		fmt.Sprintf("prompt_chars=%d ", pystr.Len(prompt)) +
		"reference=" + pyrt.YesNo(referencePath != "") + " " +
		"queue_wait=" + pyrt.F2(queueWait) + "s")
	req, _ := http.NewRequest("POST", IMAGE_GEN_ENDPOINT, strings.NewReader(pyjson.MustDumps(payload, pyjson.Options{})))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "image/png")
	// Per socket operation, like urlopen(timeout=...): a large image that
	// keeps arriving is not cut off by a total deadline.
	client := &http.Client{Transport: socketTimeoutTransport(time.Duration(IMAGE_GEN_HTTP_TIMEOUT) * time.Second)}
	resp, err := client.Do(req)
	if err != nil {
		return nil, pyrt.NewErr("RuntimeError", "image generation transport failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		text := pystr.ValidUTF8(body)
		kind := ""
		var parsed map[string]any
		if json.Unmarshal(body, &parsed) == nil {
			if e, ok := parsed["error"].(map[string]any); ok {
				kind = pystr.Strip(pyrt.PyStr(pyrt.OrAny(e["kind"], "")))
			}
		}
		switch kind {
		case "request_rejected":
			return nil, &ImageGenerationRejectedError{"image provider rejected this request"}
		case "quota_exhausted":
			return nil, &ImageGenerationQuotaError{"image provider quota is currently unavailable"}
		}
		return nil, pyrt.NewErr("RuntimeError", "image generation HTTP %d: %s", resp.StatusCode, pystr.Head(text, 500))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(IMAGE_GEN_MAX_BYTES)+1))
	if err != nil {
		return nil, pyrt.NewErr("RuntimeError", "image generation transport failed: %v", err)
	}
	provider := pystr.Strip(resp.Header.Get("X-Imagegen-Provider"))
	model := pystr.Strip(resp.Header.Get("X-Imagegen-Model"))
	returned := strings.ToLower(pystr.Strip(pyrt.OrStr(resp.Header.Get("X-Imagegen-Aspect"), aspect)))
	if len(raw) > IMAGE_GEN_MAX_BYTES {
		return nil, errors.New("generated image exceeds 25MB cap")
	}
	if !bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, errors.New("image generation gateway returned non-PNG data")
	}
	f, err := os.CreateTemp("/tmp", "wechat-imagegen-*.png")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	f.Close()
	os.Chmod(path, 0o644)
	elapsed := pyrt.Monotonic() - started
	pyrt.Log("[v3.22-imagegen] " +
		"chat=" + pyrt.Repr(chat) + " " +
		"generate_success=yes aspect=" + returned + " " +
		"provider=" + pyrt.OrStr(provider, "unknown") + " model=" + pyrt.OrStr(model, "unknown") + " " +
		fmt.Sprintf("bytes=%d elapsed=", len(raw)) + pyrt.F2(elapsed) + "s")
	return &ImageGenResult{Path: path, Provider: provider, Model: model, AspectRatio: returned,
		Bytes: len(raw), Elapsed: elapsed, QueueWait: queueWait, ReferenceImage: referencePath != ""}, nil
}
