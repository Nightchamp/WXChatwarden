// Port of bot/chatwarden/emoticon_pipeline.py. The optional deployment hook
// emoticon_local.recover and the Rust animation sheet run in the bridge.
package cw

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/etree"
	"wxchatwarden/bot/internal/pystr"
)

var (
	emoticonMD5Re = regexp.MustCompile(`^[0-9a-f]{32}$`)
	emoticonURLRe = regexp.MustCompile(`https?://[A-Za-z0-9:/?&=._%-]+`)
)

const (
	emoticonCacheVersion  = "v3103"
	emoticonSampleFrames  = 4
	emoticonCellSize      = 300
	emoticonRuntimeMaxAge = 1800.0
)

// EmoticonMeta is the parsed <emoji>/<appattach> metadata.
type EmoticonMeta struct {
	MD5, CDNURL, EncryptURL, AESKey string
	Width, Height, Desc, ProductID  string
	DeclaredLength                  int64
	Type49App8                      bool
}

func (m *EmoticonMeta) asMap() map[string]any {
	return map[string]any{"md5": m.MD5, "cdnurl": m.CDNURL, "encrypturl": m.EncryptURL, "aeskey": m.AESKey,
		"width": m.Width, "height": m.Height, "desc": m.Desc, "productid": m.ProductID,
		"declared_length": m.DeclaredLength, "type49_app8": m.Type49App8}
}

// EmoticonPipeline is emoticon_pipeline.EmoticonPipeline.
type EmoticonPipeline struct {
	CacheDir, RuntimeDir string
	httpTimeout          time.Duration
	maxBytes             int64
	type49MaxBytes       int64
	allowedSuffixes      []string
}

func NewEmoticonPipeline(cacheDir, runtimeDir string) *EmoticonPipeline {
	if cacheDir == "" {
		cacheDir = pyJoin(DATA_DIR, "v312-emoticon-cache")
	}
	if runtimeDir == "" {
		runtimeDir = pyJoin(DATA_DIR, "v312-emoticon-runtime")
	}
	for _, d := range []string{cacheDir, runtimeDir} {
		os.MkdirAll(d, 0o755)
		os.Chmod(d, 0o700)
	}
	var suffixes []string
	for _, x := range strings.Split(pyrt.EnvStr("CW_V312_EMOTICON_ALLOWED_SUFFIXES", "qq.com,qpic.cn,weixin.qq.com,wechat.com"), ",") {
		if pystr.Strip(x) != "" {
			suffixes = append(suffixes, strings.TrimLeft(strings.ToLower(pystr.Strip(x)), "."))
		}
	}
	return &EmoticonPipeline{
		CacheDir: cacheDir, RuntimeDir: runtimeDir,
		httpTimeout:     time.Duration(pyrt.EnvFloat("CW_V312_EMOTICON_HTTP_TIMEOUT", "2.5") * float64(time.Second)),
		maxBytes:        int64(pyrt.EnvInt("CW_V312_EMOTICON_MAX_BYTES", "5242880")),
		type49MaxBytes:  int64(pyrt.EnvInt("CW_V3142_TYPE49_EMOTICON_MAX_BYTES", "8388608")),
		allowedSuffixes: suffixes,
	}
}

func isEmoticonEvent(ev *store.Event) bool {
	_, err := parseEmoticonMeta(ev)
	return err == nil
}

// emoticonFormat is EmoticonPipeline._format; "" is None.
func emoticonFormat(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "jpg"
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp"
	case bytes.HasPrefix(data, []byte("wxgf")):
		return "wxgf"
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		return "isobmff"
	}
	return ""
}

// pyB64DecodeLoose is base64.b64decode(s, validate=False) (CPython's
// non-strict a2b_base64): non-alphabet bytes are skipped and decoding ends
// at the first complete padding.
func pyB64DecodeLoose(s string) ([]byte, error) {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return nil, pyrt.NewErr("ValueError", "string argument should contain only ASCII characters")
		}
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var out []byte
	quad, pads := 0, 0
	var left byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '=' {
			if quad >= 2 {
				pads++
				if quad+pads >= 4 {
					return out, nil
				}
			}
			continue
		}
		v := strings.IndexByte(alphabet, ch)
		if v < 0 {
			continue
		}
		b := byte(v)
		pads = 0
		switch quad {
		case 0:
			quad, left = 1, b
		case 1:
			out = append(out, left<<2|b>>4)
			quad, left = 2, b&0x0f
		case 2:
			out = append(out, left<<4|b>>2)
			quad, left = 3, b&0x03
		case 3:
			out = append(out, left<<6|b)
			quad, left = 0, 0
		}
	}
	if quad == 1 {
		return nil, pyrt.NewErr("Error", "Invalid base64-encoded string")
	}
	if quad != 0 {
		return nil, pyrt.NewErr("Error", "Incorrect padding")
	}
	return out, nil
}

// pyUnquote is urllib.parse.unquote (utf-8, errors="replace").
func pyUnquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var raw []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, err := hex.DecodeString(s[i+1 : i+3]); err == nil {
				raw = append(raw, b[0])
				i += 2
				continue
			}
		}
		raw = append(raw, s[i])
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	return strings.ToValidUTF8(string(raw), "�")
}

// pyParseQSFirst is parse_qs(query).get(key, [""])[0].
func pyParseQSFirst(query, key string) string {
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		name, value, ok := strings.Cut(pair, "=")
		if !ok || value == "" {
			continue
		}
		if pyUnquote(strings.ReplaceAll(name, "+", " ")) == key {
			return pyUnquote(strings.ReplaceAll(value, "+", " "))
		}
	}
	return ""
}

// pyURLParts returns urlparse(url)'s (scheme, hostname, query) for the
// simple URLs the pipeline handles.
func pyURLParts(raw string) (string, string, string) {
	scheme := ""
	rest := raw
	if i := strings.Index(raw, ":"); i > 0 {
		cand := raw[:i]
		valid := true
		for j, c := range cand {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || j > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.')) {
				valid = false
				break
			}
		}
		if valid {
			scheme, rest = strings.ToLower(cand), raw[i+1:]
		}
	}
	netloc := ""
	if strings.HasPrefix(rest, "//") {
		rest = rest[2:]
		end := len(rest)
		for _, d := range []string{"/", "?", "#"} {
			if j := strings.Index(rest, d); j >= 0 && j < end {
				end = j
			}
		}
		netloc, rest = rest[:end], rest[end:]
	}
	if j := strings.Index(rest, "#"); j >= 0 {
		rest = rest[:j]
	}
	query := ""
	if j := strings.Index(rest, "?"); j >= 0 {
		query = rest[j+1:]
	}
	host := netloc
	if j := strings.LastIndex(host, "@"); j >= 0 {
		host = host[j+1:]
	}
	if strings.HasPrefix(host, "[") {
		if j := strings.Index(host, "]"); j >= 0 {
			host = host[1:j]
		}
	} else if j := strings.Index(host, ":"); j >= 0 {
		host = host[:j]
	}
	return scheme, strings.ToLower(host), query
}

func parseEmoticonMeta(ev *store.Event) (*EmoticonMeta, error) {
	localType := ev.LocalType
	base := localType
	if localType > 0xFFFFFFFF {
		base = localType & 0xFFFFFFFF
	}
	raw := pystr.Strip(ev.RawContent)
	start := strings.Index(raw, "<msg")
	if start < 0 {
		return nil, errors.New("emoticon XML missing <msg>")
	}
	root, err := etree.FromString(raw[start:])
	if err != nil {
		return nil, fmt.Errorf("emoticon XML parse failed: %v", err)
	}
	if base == 49 {
		app := root.Find(".//appmsg")
		if app == nil {
			return nil, errors.New("Type 49 XML missing <appmsg>")
		}
		appType, ok := pystr.Atoi(pyrt.OrStr(pystr.Strip(ftext(app, "type")), "0"))
		if !ok {
			appType = 0
		}
		if appType != 8 {
			return nil, errors.New("Type 49 appmsg is not emoticon attachment")
		}
		attach := app.Find("appattach")
		if attach == nil {
			return nil, errors.New("Type 49 emoticon missing <appattach>")
		}
		md5v := strings.ToLower(pystr.Strip(ftext(attach, "emoticonmd5")))
		if !emoticonMD5Re.MatchString(md5v) {
			return nil, errors.New("Type 49 emoticon md5 invalid")
		}
		decoded, err := pyB64DecodeLoose(pystr.Strip(ftext(attach, "emojiinfo")) + "===")
		if err != nil {
			return nil, errors.New("Type 49 emojiinfo decode failed")
		}
		cdn := ""
		for _, m := range emoticonURLRe.FindAll(decoded, -1) {
			item := string(m)
			_, _, query := pyURLParts(item)
			if strings.ToLower(pyParseQSFirst(query, "m")) == md5v {
				cdn = item
				break
			}
		}
		if cdn == "" {
			return nil, errors.New("Type 49 emoticon CDN URL missing")
		}
		declared, ok := pystr.Atoi(pyrt.OrStr(pystr.Strip(ftext(attach, "totallen")), "0"))
		if !ok {
			declared = 0
		}
		return &EmoticonMeta{MD5: md5v, CDNURL: cdn, Width: pystr.Strip(ftext(attach, "cdnthumbwidth")),
			Height: pystr.Strip(ftext(attach, "cdnthumbheight")), DeclaredLength: int64(pyrt.MaxI(0, declared)), Type49App8: true}, nil
	}
	if base != 47 {
		return nil, errors.New("not a supported emoticon event")
	}
	emoji := root.Find(".//emoji")
	if emoji == nil {
		return nil, errors.New("Type 47 XML missing <emoji>")
	}
	attr := func(name string) string { return pystr.Strip(emoji.Get(name)) }
	md5v := strings.ToLower(attr("md5"))
	if !emoticonMD5Re.MatchString(md5v) {
		return nil, errors.New("Type 47 md5 invalid")
	}
	aes := strings.ToLower(attr("aeskey"))
	if aes != "" && !emoticonMD5Re.MatchString(aes) {
		aes = ""
	}
	return &EmoticonMeta{MD5: md5v, CDNURL: attr("cdnurl"), EncryptURL: attr("encrypturl"), AESKey: aes,
		Width: attr("width"), Height: attr("height"), Desc: attr("desc"), ProductID: attr("productid")}, nil
}

func (p *EmoticonPipeline) hostAllowed(url string) bool {
	scheme, host, _ := pyURLParts(url)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host = strings.TrimRight(pystr.Strip(host), ".")
	if host == "" {
		return false
	}
	for _, s := range p.allowedSuffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}

func (p *EmoticonPipeline) download(url string, budget int64) ([]byte, error) {
	if !p.hostAllowed(url) {
		return nil, pyrt.NewErr("RuntimeError", "emoticon URL host rejected")
	}
	budget = max(1, budget)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, pyrt.NewErr("ValueError", "%v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 WeChat-DB-native-v3.12")
	req.Header.Set("Accept", "*/*")
	client := &http.Client{Transport: socketTimeoutTransport(p.httpTimeout)}
	resp, err := client.Do(req)
	if err != nil {
		return nil, pyrt.NewErr("URLError", "%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		reason := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
		return nil, pyrt.NewErr("HTTPError", "HTTP Error %d: %s", resp.StatusCode, reason)
	}
	if !p.hostAllowed(resp.Request.URL.String()) {
		return nil, pyrt.NewErr("RuntimeError", "emoticon redirect host rejected")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, budget+1))
	if err != nil {
		return nil, pyrt.NewErr("OSError", "%v", err)
	}
	if int64(len(data)) > budget {
		return nil, pyrt.NewErr("RuntimeError", "emoticon payload exceeds max byte budget")
	}
	if len(data) == 0 {
		return nil, pyrt.NewErr("RuntimeError", "empty emoticon payload")
	}
	return data, nil
}

func md5Bytes(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func (p *EmoticonPipeline) recoverOriginal(meta *EmoticonMeta) ([]byte, string, string, error) {
	expected := meta.MD5
	var errs []string
	budget := p.maxBytes
	if meta.Type49App8 {
		budget = min(p.type49MaxBytes, max(p.maxBytes, meta.DeclaredLength))
	}
	if meta.CDNURL != "" {
		data, err := p.download(meta.CDNURL, budget)
		if err == nil && md5Bytes(data) != expected {
			err = pyrt.NewErr("RuntimeError", "cdn md5 mismatch")
		}
		f := ""
		if err == nil {
			if f = emoticonFormat(data); f == "" {
				err = pyrt.NewErr("RuntimeError", "cdn format unrecognized")
			}
		}
		if err == nil {
			return data, f, "cdn", nil
		}
		errs = append(errs, "cdn="+pyrt.ErrName(err)+":"+pystr.Head(err.Error(), 120))
	}
	if pybridge.HasLocalModule("emoticon_local") {
		var out *struct {
			Data   string `json:"data"`
			Format string `json:"format"`
			Source string `json:"source"`
		}
		err := pybridge.Call("emoticon.local_recover", map[string]any{"meta": meta.asMap(), "budget": budget, "expected": expected}, 2*time.Minute, &out)
		if err == nil && out != nil {
			data, derr := base64.StdEncoding.DecodeString(out.Data)
			if derr == nil {
				return data, out.Format, out.Source, nil
			}
			err = derr
		}
		if err != nil {
			msg := err.Error()
			var be *pybridge.Error
			if errors.As(err, &be) {
				msg = be.Message
			}
			errs = append(errs, "local="+pyrt.ErrName(err)+":"+pystr.Head(msg, 120))
		}
	}
	if len(errs) > 2 {
		errs = errs[len(errs)-2:]
	}
	return nil, "", "", pyrt.NewErr("RuntimeError", "emoticon recovery failed; %s", strings.Join(errs, "; "))
}

func runCapture(timeout time.Duration, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.Command(name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return stdout.Bytes(), stderr.Bytes(), err
	case <-time.After(timeout):
		cmd.Process.Kill()
		<-done
		return stdout.Bytes(), stderr.Bytes(), pyrt.NewErr("TimeoutExpired", "%s timed out", name)
	}
}

func emoticonFFmpegJPEG(data []byte) ([]byte, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, errors.New("ffmpeg not found")
	}
	out, stderr, err := runCapture(15*time.Second, data, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", "pipe:0",
		"-map_metadata", "-1", "-frames:v", "1", "-c:v", "mjpeg", "-q:v", pyrt.EnvStr("CW_V312_EMOTICON_JPEG_QSCALE", "3"),
		"-f", "image2", "pipe:1")
	if pyrt.ErrName(err) == "TimeoutExpired" {
		return nil, err
	}
	if err != nil || !bytes.HasPrefix(out, []byte{0xff, 0xd8, 0xff}) {
		msg := []rune(strings.ToValidUTF8(string(stderr), "�"))
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return nil, errors.New("emoticon ffmpeg JPEG conversion failed: " + string(msg))
	}
	return out, nil
}

func randHex(n int) string {
	b := make([]byte, (n+1)/2)
	rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

func atomicBytes(path string, data []byte) error {
	tmp := path + ".tmp-" + randHex(8)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	os.Chmod(tmp, 0o600)
	return os.Rename(tmp, path)
}

func (p *EmoticonPipeline) probeAnimation(data []byte) (int, string) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return 0, ""
	}
	source := filepath.Join(p.RuntimeDir, "probe-"+randHex(12)+".media")
	if atomicBytes(source, data) != nil {
		return 0, ""
	}
	out, _, err := runCapture(10*time.Second, nil, ffprobe, "-v", "error", "-count_frames", "-select_streams", "v:0",
		"-show_entries", "stream=width,height,nb_frames,nb_read_frames", "-of", "default=noprint_wrappers=1", source)
	if pyrt.ErrName(err) == "TimeoutExpired" {
		os.Remove(source)
		return 0, ""
	}
	values := map[string]string{}
	for _, line := range pystr.SplitLines(string(out)) {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			values[pystr.Strip(k)] = pystr.Strip(v)
		}
	}
	frames, ok := pystr.Atoi(pyrt.OrStr(values["nb_read_frames"], values["nb_frames"]))
	if !ok || frames <= 1 {
		os.Remove(source)
		return 0, ""
	}
	return frames, source
}

// emoticonAccelerated is EmoticonPipeline._animation_accelerator() is not None.
func emoticonAccelerated() bool {
	if pyrt.EnvStr("CW_V312_EMOTICON_JPEG_QSCALE", "3") != "3" {
		return false
	}
	enabled := false
	for _, part := range strings.Split(os.Getenv("CW_RUST_ACCEL"), ",") {
		if pystr.Strip(part) == "emoticon" {
			enabled = true
		}
	}
	if !enabled {
		return false
	}
	accelOnce.Do(func() {
		var ok bool
		accelAvailable = pybridge.Call("emoticon.accel_available", nil, 30*time.Second, &ok) == nil && ok
	})
	return accelAvailable
}

var (
	accelOnce      sync.Once
	accelAvailable bool
)

func (p *EmoticonPipeline) animatedContactSheet(data []byte) ([]byte, int, int, bool) {
	if emoticonAccelerated() {
		var out *struct {
			Data    string `json:"data"`
			Frames  int    `json:"frames"`
			Samples int    `json:"samples"`
		}
		if pybridge.Call("emoticon.animation_sheet", map[string]any{"data": base64.StdEncoding.EncodeToString(data)}, time.Minute, &out) == nil && out != nil {
			if sheet, err := base64.StdEncoding.DecodeString(out.Data); err == nil {
				return sheet, out.Frames, out.Samples, true
			}
		}
	}
	frames, source := p.probeAnimation(data)
	if source == "" {
		return nil, 0, 0, false
	}
	defer os.Remove(source)
	samples := min(emoticonSampleFrames, frames)
	if samples <= 1 {
		return nil, 0, 0, false
	}
	var indexes []int
	for i := 0; i < samples; i++ {
		f := pyRound(float64(i*(frames-1)) / float64(samples-1))
		if !containsInt(indexes, f) {
			indexes = append(indexes, f)
		}
	}
	if len(indexes) <= 1 {
		return nil, 0, 0, false
	}
	var sel []string
	for _, f := range indexes {
		sel = append(sel, fmt.Sprintf("eq(n,%d)", f))
	}
	cell := emoticonCellSize
	vf := fmt.Sprintf("select='%s',scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,tile=%dx1:padding=4:margin=4",
		strings.Join(sel, "+"), cell, cell, cell, cell, len(indexes))
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, 0, 0, false
	}
	out, _, err := runCapture(15*time.Second, nil, ffmpeg, "-hide_banner", "-loglevel", "error", "-err_detect", "ignore_err",
		"-i", source, "-vf", vf, "-frames:v", "1", "-c:v", "mjpeg", "-q:v", pyrt.EnvStr("CW_V312_EMOTICON_JPEG_QSCALE", "3"),
		"-f", "image2", "pipe:1")
	if pyrt.ErrName(err) != "TimeoutExpired" && bytes.HasPrefix(out, []byte{0xff, 0xd8, 0xff}) {
		return out, frames, len(indexes), true
	}
	return nil, 0, 0, false
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (p *EmoticonPipeline) cachePath(md5v, mode string) string {
	version := emoticonCacheVersion
	if emoticonAccelerated() {
		version += "-rust1"
	}
	return filepath.Join(p.CacheDir, md5v+"-"+version+"-"+mode+".jpg")
}

func validJPEGCache(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 3)
	n, _ := io.ReadFull(f, head)
	return n == 3 && bytes.Equal(head, []byte{0xff, 0xd8, 0xff})
}

func (p *EmoticonPipeline) cachedVisual(md5v string) (string, string) {
	for _, mode := range []string{"dynamic", "static"} {
		if c := p.cachePath(md5v, mode); validJPEGCache(c) {
			return c, mode
		}
	}
	return "", ""
}

func (p *EmoticonPipeline) cacheJPEG(md5v string, original []byte, format string) (string, string, int, int, error) {
	vision, frames, sampled, ok := p.animatedContactSheet(original)
	mode := "dynamic"
	if !ok {
		frames, sampled, mode = 1, 1, "static"
		if format == "jpg" {
			vision = original
		} else {
			var err error
			if vision, err = emoticonFFmpegJPEG(original); err != nil {
				return "", "", 0, 0, err
			}
		}
	}
	cache := p.cachePath(md5v, mode)
	if err := p.writeCache(cache, vision); err != nil {
		return "", "", 0, 0, err
	}
	return cache, mode, frames, sampled, nil
}

func (p *EmoticonPipeline) lease(cache, md5v string, ev *store.Event) (string, error) {
	lease := filepath.Join(p.RuntimeDir, fmt.Sprintf("%s-%d-%s.jpg", md5v, ev.LocalID, randHex(10)))
	if err := os.Link(cache, lease); err != nil {
		data, rerr := os.ReadFile(cache)
		if rerr != nil {
			return "", rerr
		}
		if err := os.WriteFile(lease, data, 0o600); err != nil {
			return "", err
		}
	}
	os.Chmod(lease, 0o600)
	return lease, nil
}

// DecodeEvent returns a private JPEG lease for one emoticon event.
func (p *EmoticonPipeline) DecodeEvent(ev *store.Event) (string, error) {
	meta, err := parseEmoticonMeta(ev)
	if err != nil {
		return "", err
	}
	lease, mode, err := p.leaseCached(meta.MD5, ev)
	if err != nil {
		return "", err
	}
	hit := lease != ""
	source := "cache"
	framesText, sampledText := "cached", "cached"
	if !hit {
		original, format, src, err := p.recoverOriginal(meta)
		if err != nil {
			return "", err
		}
		source = src
		var cache string
		var frames, sampled int
		if cache, mode, frames, sampled, err = p.cacheJPEG(meta.MD5, original, format); err != nil {
			return "", err
		}
		framesText, sampledText = fmt.Sprint(frames), fmt.Sprint(sampled)
		if lease, err = p.lease(cache, meta.MD5, ev); err != nil {
			return "", err
		}
	}
	p.maybePruneCache()
	info, err := os.Stat(lease)
	if err != nil {
		return "", err
	}
	pyrt.Log(fmt.Sprintf("[v3.12-emoticon] local_id=%d source=%s cache_hit=%s vision_bytes=%d vision_mode=%s "+
		"source_frames=%s sampled_frames=%s md5_verified=yes secret_fields_logged=no",
		ev.LocalID, source, pyrt.YesNo(hit), info.Size(), mode, framesText, sampledText))
	return lease, nil
}

func (p *EmoticonPipeline) GC() {
	t := pyrt.Now()
	entries, _ := os.ReadDir(p.RuntimeDir)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jpg") {
			continue
		}
		if info, err := e.Info(); err == nil && t-float64(info.ModTime().UnixNano())/1e9 > emoticonRuntimeMaxAge {
			os.Remove(filepath.Join(p.RuntimeDir, e.Name()))
		}
	}
}

// ftext is str(el.findtext(path) or "").
func ftext(el *etree.Element, path string) string {
	s, _ := el.FindText(path)
	return s
}

// socketTimeoutTransport mirrors urlopen(timeout=t): the limit applies to
// each connect and each socket read, not to the whole transfer, so a slow
// but steady download is not cut off.
func socketTimeoutTransport(t time.Duration) *http.Transport {
	dialer := &net.Dialer{Timeout: t}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   t,
		ResponseHeaderTimeout: t,
		DisableKeepAlives:     true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &deadlineConn{Conn: c, timeout: t}, nil
		},
	}
}

type deadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *deadlineConn) Read(b []byte) (int, error) {
	c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(b)
}

func (c *deadlineConn) Write(b []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(b)
}
