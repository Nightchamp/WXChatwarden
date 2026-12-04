// Port of bot/chatwarden/image_pipeline.py and image_codec.py. A
// deployment's image_codec_local.py (if present) runs in the Python bridge.
package cw

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"
)

var imageTokenRe = regexp.MustCompile(`[0-9a-fA-F]{32}`)

// ImageResourceIncompleteError: the exact image exists only as an
// unreadably small thumbnail.
type ImageResourceIncompleteError struct{ msg string }

func (e *ImageResourceIncompleteError) Error() string  { return e.msg }
func (e *ImageResourceIncompleteError) PyName() string { return "ImageResourceIncompleteError" }

// ImageNotReadable is image_codec.ImageNotReadable.
type ImageNotReadable struct{ msg string }

func (e *ImageNotReadable) Error() string  { return e.msg }
func (e *ImageNotReadable) PyName() string { return "ImageNotReadable" }

var jpegSOFMarkers = map[byte]bool{0xC0: true, 0xC1: true, 0xC2: true, 0xC3: true, 0xC5: true, 0xC6: true,
	0xC7: true, 0xC9: true, 0xCA: true, 0xCB: true, 0xCD: true, 0xCE: true, 0xCF: true}

// ImageCodec turns a stored image file into image bytes.
type ImageCodec interface {
	Decode(raw []byte) (decoded []byte, format, mode string, err error)
}

type plainImageCodec struct{}

func (plainImageCodec) Decode(raw []byte) ([]byte, string, string, error) {
	f := imageFormat(raw)
	if f == "" {
		return nil, "", "", &ImageNotReadable{"stored image is not a readable image file"}
	}
	return raw, f, "plain", nil
}

// bridgeImageCodec runs the deployment's image_codec_local.Codec.
type bridgeImageCodec struct{}

func (bridgeImageCodec) Decode(raw []byte) ([]byte, string, string, error) {
	var out struct {
		Data   string `json:"data"`
		Format string `json:"format"`
		Mode   string `json:"mode"`
	}
	err := pybridge.Call("image_codec.decode", map[string]any{"data": base64.StdEncoding.EncodeToString(raw)}, 2*time.Minute, &out)
	if err != nil {
		var be *pybridge.Error
		if errors.As(err, &be) && be.Type == "ImageNotReadable" {
			return nil, "", "", &ImageNotReadable{be.Message}
		}
		return nil, "", "", err
	}
	data, err := base64.StdEncoding.DecodeString(out.Data)
	return data, out.Format, out.Mode, err
}

func loadImageCodec() ImageCodec {
	if pybridge.HasLocalModule("image_codec_local") {
		return bridgeImageCodec{}
	}
	return plainImageCodec{}
}

// ImagePipeline is image_pipeline.ImagePipeline.
type ImagePipeline struct {
	db           *store.MessageDb
	CacheDir     string
	maxAge       float64
	resourceWait float64
	mu           sync.Mutex
	lastGC       float64
	codec        ImageCodec
	sleep        func(float64)
}

func NewImagePipeline(db *store.MessageDb, cacheDir string) *ImagePipeline {
	if cacheDir == "" {
		cacheDir = path.Join(DATA_DIR, "db-image-cache-v3")
	}
	os.MkdirAll(cacheDir, 0o755)
	os.Chmod(cacheDir, 0o700)
	return &ImagePipeline{
		db: db, CacheDir: cacheDir,
		maxAge:       pyrt.EnvFloat("CW_V3_IMAGE_CACHE_MAX_AGE", "600"),
		resourceWait: pyrt.EnvFloat("CW_V3_RESOURCE_WAIT", "8"),
		sleep:        func(s float64) { time.Sleep(time.Duration(s * float64(time.Second))) },
	}
}

func (p *ImagePipeline) GC(force bool) {
	t := pyrt.Now()
	p.mu.Lock()
	if !force && t-p.lastGC < 300 {
		p.mu.Unlock()
		return
	}
	p.lastGC = t
	p.mu.Unlock()
	removed := 0
	entries, _ := os.ReadDir(p.CacheDir)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if t-float64(info.ModTime().UnixNano())/1e9 <= p.maxAge {
			continue
		}
		if os.Remove(filepath.Join(p.CacheDir, e.Name())) == nil {
			removed++
		}
	}
	if removed > 0 {
		pyrt.Log(fmt.Sprintf("image-cache GC removed %d stale file(s)", removed))
	}
}

func (p *ImagePipeline) Cleanup(path string) {
	if path != "" {
		os.Remove(path)
	}
}

func (p *ImagePipeline) resourceToken(ev *store.Event) (string, error) {
	deadline := pyrt.Monotonic() + p.resourceWait
	attempt := 0
	for pyrt.Monotonic() < deadline {
		attempt++
		packed, err := p.lookupPacked(ev)
		if err != nil {
			return "", err
		}
		if m := imageTokenRe.Find(packed); m != nil {
			if attempt > 1 {
				pyrt.Log(fmt.Sprintf("resource token became ready after %d attempt(s); group=%s local_id=%d",
					attempt, pyrt.Repr(ev.ChatName), ev.LocalID))
			}
			return strings.ToLower(string(m)), nil
		}
		p.sleep(0.35)
	}
	return "", errors.New("message_resource token not ready before timeout")
}

func (p *ImagePipeline) lookupPacked(ev *store.Event) ([]byte, error) {
	path, err := p.db.ResourceDBPath()
	if err != nil {
		return nil, err
	}
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var chatID sql.NullInt64
	err = conn.QueryRow("SELECT rowid FROM ChatName2Id WHERE user_name=? ORDER BY rowid DESC LIMIT 1", ev.ChatUsername).Scan(&chatID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var packed any
	scan := func(q string, args ...any) error {
		var v any
		err := conn.QueryRow(q, args...).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			packed = v
			if packed == nil {
				packed = sql.NullString{}
			}
		}
		return err
	}
	if err == nil {
		if ev.ServerID != 0 {
			if err := scan("SELECT packed_info FROM MessageResourceInfo WHERE chat_id=? AND message_local_id=? AND message_svr_id=? ORDER BY rowid DESC LIMIT 1",
				chatID.Int64, ev.LocalID, ev.ServerID); err != nil {
				return nil, err
			}
		}
		if packed == nil {
			if err := scan("SELECT packed_info FROM MessageResourceInfo WHERE chat_id=? AND message_local_id=? ORDER BY rowid DESC LIMIT 1",
				chatID.Int64, ev.LocalID); err != nil {
				return nil, err
			}
		}
	} else if ev.ServerID != 0 {
		if err := scan("SELECT packed_info FROM MessageResourceInfo WHERE message_svr_id=? AND message_local_id=? ORDER BY rowid DESC LIMIT 1",
			ev.ServerID, ev.LocalID); err != nil {
			return nil, err
		}
	}
	b, _ := packed.([]byte)
	return b, nil
}

func (p *ImagePipeline) resourcePaths(ev *store.Event, token string) (string, string) {
	chatHash := pyrt.Md5hex(ev.ChatUsername)
	month := localStamp(float64(ev.Timestamp), "2006-01")
	dir := filepath.Join(p.db.AccountRootDir(), "msg", "attach", chatHash, month, "Img")
	return filepath.Join(dir, token+".dat"), filepath.Join(dir, token+"_t.dat")
}

func isFile(path string) bool { return pyrt.FileExists(path) }

func (p *ImagePipeline) datPath(ev *store.Event, token string) (string, error) {
	original, thumbnail := p.resourcePaths(ev, token)
	started := pyrt.Monotonic()
	deadline := started + p.resourceWait
	grace := pyrt.MinF(p.resourceWait, pyrt.MaxF(0, pyrt.EnvFloat("CW_V3_ORIGINAL_GRACE", "1.5")))
	for pyrt.Monotonic() < deadline {
		if isFile(original) {
			return original, nil
		}
		if isFile(thumbnail) && pyrt.Monotonic()-started >= grace {
			pyrt.Log("image resource original pending; group=" + pyrt.Repr(ev.ChatName) +
				fmt.Sprintf(" local_id=%d using exact-token thumbnail fallback", ev.LocalID))
			return thumbnail, nil
		}
		p.sleep(0.2)
	}
	if isFile(thumbnail) {
		pyrt.Log("image resource original unavailable; group=" + pyrt.Repr(ev.ChatName) +
			fmt.Sprintf(" local_id=%d using exact-token thumbnail fallback", ev.LocalID))
		return thumbnail, nil
	}
	return "", fmt.Errorf("original image DAT not ready for token=%s", token)
}

func (p *ImagePipeline) waitForOriginalDat(ev *store.Event, token string, timeout float64) string {
	original, _ := p.resourcePaths(ev, token)
	deadline := pyrt.Monotonic() + pyrt.MaxF(0, timeout)
	for pyrt.Monotonic() < deadline {
		if isFile(original) {
			return original
		}
		p.sleep(0.2)
	}
	if isFile(original) {
		return original
	}
	return ""
}

// imageVisionDimensions reads PNG/JPEG width and height; ok=false is None.
func imageVisionDimensions(data []byte) (int, int, bool) {
	if len(data) >= 24 && bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		w := int(binary.BigEndian.Uint32(data[16:20]))
		h := int(binary.BigEndian.Uint32(data[20:24]))
		return w, h, w > 0 && h > 0
	}
	if !bytes.HasPrefix(data, []byte{0xff, 0xd8}) {
		return 0, 0, false
	}
	pos, size := 2, len(data)
	for pos+4 <= size {
		if data[pos] != 0xFF {
			pos++
			continue
		}
		for pos < size && data[pos] == 0xFF {
			pos++
		}
		if pos >= size {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0x01 || marker == 0xD8 || marker == 0xD9 {
			continue
		}
		if pos+2 > size {
			break
		}
		seg := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if seg < 2 || pos+seg > size {
			break
		}
		if jpegSOFMarkers[marker] && seg >= 7 {
			h := int(binary.BigEndian.Uint16(data[pos+3 : pos+5]))
			w := int(binary.BigEndian.Uint16(data[pos+5 : pos+7]))
			return w, h, w > 0 && h > 0
		}
		pos += seg
	}
	return 0, 0, false
}

func imageBytesAreTiny(data []byte) bool {
	w, h, ok := imageVisionDimensions(data)
	if !ok {
		return false
	}
	minEdge := pyrt.MaxI(1, pyrt.EnvInt("CW_V396_THUMB_MIN_LONG_EDGE", "160"))
	minPixels := pyrt.MaxI(1, pyrt.EnvInt("CW_V396_THUMB_MIN_PIXELS", "12000"))
	return pyrt.MaxI(w, h) < minEdge || w*h < minPixels
}

func (p *ImagePipeline) VisionFileIsTiny(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return imageBytesAreTiny(data)
}

// imageFormat is ImagePipeline._format; "" is None.
func imageFormat(data []byte) string {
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
	}
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "avif", "avis":
			return "avif"
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "hevm", "hevs", "mif1", "msf1", "avic", "avcs":
			return "heif"
		}
	}
	return ""
}

// wxgfPartition returns the largest HEVC partition of a WXGF payload.
func wxgfPartition(data []byte) ([]byte, error) {
	if len(data) < 15 || !bytes.HasPrefix(data, []byte("wxgf")) {
		return nil, errors.New("not a WXGF payload")
	}
	headerLen := int(data[4])
	if headerLen >= len(data) {
		return nil, errors.New("invalid WXGF header")
	}
	for _, pattern := range [][]byte{{0, 0, 0, 1}, {0, 0, 1}} {
		type part struct{ idx, length int }
		var parts []part
		offset := 0
		for headerLen+offset <= len(data) {
			start := headerLen + offset
			rel := bytes.Index(data[start:], pattern)
			if rel < 0 {
				break
			}
			idx := start + rel
			if idx < 4 {
				offset++
				continue
			}
			length := int(binary.BigEndian.Uint32(data[idx-4 : idx]))
			if length <= 0 || idx+length > len(data) {
				offset = idx - headerLen + 1
				continue
			}
			parts = append(parts, part{idx, length})
			offset = idx - headerLen + length
		}
		if len(parts) > 0 {
			best := parts[0]
			for _, pt := range parts[1:] {
				if pt.length > best.length {
					best = pt
				}
			}
			return data[best.idx : best.idx+best.length], nil
		}
	}
	return nil, errors.New("WXGF HEVC partition not found")
}

func ffmpegJPEG(data []byte, inputKind string) ([]byte, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, errors.New("ffmpeg not found")
	}
	args := []string{"-hide_banner", "-loglevel", "error"}
	if inputKind == "hevc" {
		args = append(args, "-f", "hevc")
	}
	args = append(args, "-i", "pipe:0", "-map_metadata", "-1", "-frames:v", "1", "-c:v", "mjpeg",
		"-q:v", pyrt.EnvStr("CW_V3_JPEG_QSCALE", "3"), "-f", "image2", "pipe:1")
	cmd := exec.Command(ffmpeg, args...)
	cmd.Stdin = bytes.NewReader(data)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		<-done
		return nil, pyrt.NewErr("TimeoutExpired", "ffmpeg timed out")
	}
	out := stdout.Bytes()
	if err != nil || len(out) == 0 || !bytes.HasPrefix(out, []byte{0xff, 0xd8, 0xff}) {
		msg := []rune(strings.ToValidUTF8(stderr.String(), "�"))
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return nil, errors.New("ffmpeg JPEG conversion failed: " + string(msg))
	}
	return out, nil
}

func toVisionJPEG(decoded []byte, format string) ([]byte, string, error) {
	limit := pyrt.EnvInt("CW_V3_DIRECT_JPEG_MAX_BYTES", "1000000")
	if format == "jpg" && len(decoded) <= limit {
		return decoded, "direct-jpeg", nil
	}
	if format == "wxgf" {
		hevc, err := wxgfPartition(decoded)
		if err != nil {
			return nil, "", err
		}
		out, err := ffmpegJPEG(hevc, "hevc")
		return out, "wxgf-hevc-jpeg", err
	}
	out, err := ffmpegJPEG(decoded, "auto")
	return out, format + "-jpeg", err
}

type decodedImage struct {
	decoded, vision    []byte
	format, mode, vmod string
}

func (p *ImagePipeline) decodeDat(path string) (*decodedImage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.codec == nil {
		p.codec = loadImageCodec()
	}
	codec := p.codec
	p.mu.Unlock()
	decoded, format, mode, err := codec.Decode(raw)
	if err != nil {
		return nil, err
	}
	vision, vmode, err := toVisionJPEG(decoded, format)
	if err != nil {
		return nil, err
	}
	return &decodedImage{decoded, vision, format, mode, vmode}, nil
}

func dimsRepr(w, h int, ok bool) string {
	if !ok {
		return "None"
	}
	return fmt.Sprintf("(%d, %d)", w, h)
}

// DecodeEvent writes a fresh JPEG for Vision and returns its path.
func (p *ImagePipeline) DecodeEvent(ev *store.Event, requireVisionQuality bool) (string, error) {
	p.GC(false)
	token, err := p.resourceToken(ev)
	if err != nil {
		return "", err
	}
	datPath, err := p.datPath(ev, token)
	if err != nil {
		return "", err
	}
	variant := "original"
	if filepath.Base(datPath) == token+"_t.dat" {
		variant = "thumbnail"
	}
	img, err := p.decodeDat(datPath)
	if err != nil {
		return "", err
	}
	if requireVisionQuality && variant == "thumbnail" && imageBytesAreTiny(img.vision) {
		w, h, ok := imageVisionDimensions(img.vision)
		waitCap := pyrt.MaxF(0, pyrt.EnvFloat("CW_V396_TINY_THUMB_ORIGINAL_WAIT_SEC", "35"))
		window := pyrt.MaxF(0, pyrt.EnvFloat("CW_V396_ORIGINAL_ARRIVAL_WINDOW_SEC", "35"))
		messageTS := float64(ev.Timestamp)
		age := 0.0
		if messageTS > 0 {
			age = pyrt.MaxF(0, pyrt.Now()-messageTS)
		}
		wait := waitCap
		if messageTS > 0 {
			wait = pyrt.MinF(waitCap, pyrt.MaxF(0, window-age))
		}
		pyrt.Log("[v3.96-vision-quality] group=" + pyrt.Repr(ev.ChatName) +
			fmt.Sprintf(" local_id=%d thumbnail_dims=%s tiny=yes message_age=%.1fs wait_original=%.1fs",
				ev.LocalID, dimsRepr(w, h, ok), age, wait))
		original := p.waitForOriginalDat(ev, token, wait)
		if original == "" {
			return "", &ImageResourceIncompleteError{"tiny thumbnail is not sufficient for Vision and the original image is still unavailable"}
		}
		variant = "original"
		if img, err = p.decodeDat(original); err != nil {
			return "", err
		}
		pyrt.Log("[v3.96-vision-quality] group=" + pyrt.Repr(ev.ChatName) + fmt.Sprintf(" local_id=%d original_ready=yes upgraded=yes", ev.LocalID))
	}
	// Each consumer owns its decoded Vision file; never share a path.
	prefix := fmt.Sprintf("%s-%d-%s-", ev.ChatName, ev.LocalID, token)
	f, err := os.CreateTemp(p.CacheDir, prefix+"*.jpg")
	if err != nil {
		return "", err
	}
	out := f.Name()
	if _, err := f.Write(img.vision); err != nil {
		f.Close()
		os.Remove(out)
		return "", err
	}
	f.Close()
	os.Chmod(out, 0o600)
	ratio := float64(len(img.vision)) / float64(pyrt.MaxI(1, len(img.decoded)))
	pyrt.Log("image ready group=" + pyrt.Repr(ev.ChatName) + fmt.Sprintf(" local_id=%d source_format=%s mode=%s vision_format=jpeg vision_mode=%s bytes=%d decoded_bytes=%d ratio=%.3f source=message_resource; resource_variant=%s; screenshot=no",
		ev.LocalID, img.format, img.mode, img.vmod, len(img.vision), len(img.decoded), ratio, variant))
	return out, nil
}
