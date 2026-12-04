// Port of bot/chatwarden/voice_pipeline.py. SILK decoding stays in Python
// (pysilk) and runs in the bridge; everything else is Go.
package cw

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"
)

const (
	VOICE_SAMPLE_RATE    = 24000
	VOICE_MAX_SILK_BYTES = 2 * 1024 * 1024
	VOICE_MAX_PCM_BYTES  = 16 * 1024 * 1024
)

var VOICE_MEDIA_RETRY_DELAYS = []float64{0.5, 1.0, 1.5, 2.0, 3.0}

// silkDecode is replaceable in tests; it returns 16-bit mono PCM.
var silkDecode = func(silk []byte, sampleRate int) ([]byte, error) {
	var out string
	err := pybridge.Call("silk.decode", map[string]any{
		"data": base64.StdEncoding.EncodeToString(silk), "sample_rate": sampleRate,
	}, 2*time.Minute, &out)
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out)
}

// VoicePipeline resolves exact WeChat Type34 SILK and decodes it to a
// bounded PCM WAV. It performs no speech recognition.
type VoicePipeline struct {
	db       *store.MessageDb
	CacheDir string
	maxAge   float64
	mu       sync.Mutex
	lastGC   float64
	sleep    func(float64)
}

func NewVoicePipeline(db *store.MessageDb, cacheDir string) *VoicePipeline {
	if cacheDir == "" {
		cacheDir = path.Join(DATA_DIR, "db-voice-cache-v1")
	}
	os.MkdirAll(cacheDir, 0o755)
	os.Chmod(cacheDir, 0o700)
	return &VoicePipeline{db: db, CacheDir: cacheDir, maxAge: 600,
		sleep: func(s float64) { time.Sleep(time.Duration(s * float64(time.Second))) }}
}

func (v *VoicePipeline) GC(force bool) {
	t := pyrt.Now()
	v.mu.Lock()
	if !force && t-v.lastGC < 300 {
		v.mu.Unlock()
		return
	}
	v.lastGC = t
	v.mu.Unlock()
	entries, _ := os.ReadDir(v.CacheDir)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".wav") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if t-float64(info.ModTime().UnixNano())/1e9 > v.maxAge {
			os.Remove(filepath.Join(v.CacheDir, e.Name()))
		}
	}
}

func (v *VoicePipeline) Cleanup(path string) {
	if path != "" {
		os.Remove(path)
	}
}

func (v *VoicePipeline) voiceDataWithRetry(ev *store.Event) ([]byte, error) {
	waited := 0.0
	attempt := 0
	for {
		attempt++
		silk, err := v.db.VoiceDataForEvent(ev)
		var nf *store.ErrVoiceMediaNotFound
		if errors.As(err, &nf) {
			if attempt > len(VOICE_MEDIA_RETRY_DELAYS) {
				pyrt.Log(fmt.Sprintf("[v3.183-voice-media] local_id=%d found=no attempts=%d waited=%.1fs", ev.LocalID, attempt, waited))
				return nil, err
			}
			delay := VOICE_MEDIA_RETRY_DELAYS[attempt-1]
			v.sleep(delay)
			waited += delay
			continue
		}
		if err != nil {
			return nil, err
		}
		if attempt > 1 {
			pyrt.Log(fmt.Sprintf("[v3.183-voice-media] local_id=%d found=yes attempts=%d waited=%.1fs", ev.LocalID, attempt, waited))
		}
		return silk, nil
	}
}

// wavBytes is a mono 16-bit PCM WAV file as Python's wave module writes it.
func wavBytes(pcm []byte, rate int) []byte {
	var b bytes.Buffer
	w := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + len(pcm)))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1)) // PCM
	w(uint16(1)) // channels
	w(uint32(rate))
	w(uint32(rate * 2))
	w(uint16(2))
	w(uint16(16))
	b.WriteString("data")
	w(uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

// DecodeEvent returns the path of a WAV file for one voice event.
func (v *VoicePipeline) DecodeEvent(ev *store.Event) (string, error) {
	v.GC(false)
	silk, err := v.voiceDataWithRetry(ev)
	if err != nil {
		return "", err
	}
	if len(silk) == 0 || len(silk) > VOICE_MAX_SILK_BYTES {
		return "", errors.New("invalid voice media payload")
	}
	headEnd := pyrt.MinI(16, len(silk))
	if !bytes.Contains(silk[:headEnd], []byte("#!SILK_V3")) {
		return "", errors.New("unsupported WeChat voice codec")
	}
	pcm, err := silkDecode(silk, VOICE_SAMPLE_RATE)
	if err != nil {
		return "", errors.New("WeChat SILK decode failed")
	}
	if len(pcm) == 0 || len(pcm)%2 != 0 || len(pcm) > VOICE_MAX_PCM_BYTES {
		return "", errors.New("decoded voice PCM outside budget")
	}
	chatHash := pyrt.Sha256hex(ev.ChatUsername)[:12]
	final := filepath.Join(v.CacheDir, fmt.Sprintf("%s-%d-%d.wav", chatHash, ev.LocalID, ev.ServerID))
	f, err := os.CreateTemp(v.CacheDir, ".voice-next-*.wav")
	if err != nil {
		return "", err
	}
	stage := f.Name()
	defer os.Remove(stage)
	_, werr := f.Write(wavBytes(pcm, VOICE_SAMPLE_RATE))
	cerr := f.Close()
	if werr != nil || cerr != nil {
		return "", errors.Join(werr, cerr)
	}
	os.Chmod(stage, 0o600)
	if err := os.Rename(stage, final); err != nil {
		return "", err
	}
	pyrt.Log(fmt.Sprintf("[v3.135-voice-media] local_id=%d silk_bytes=%d pcm_bytes=%d duration=%.2fs codec=silk-to-pcm asr=no",
		ev.LocalID, len(silk), len(pcm), float64(len(pcm))/float64(VOICE_SAMPLE_RATE*2)))
	return final, nil
}
