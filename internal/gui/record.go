package gui

import (
	"bytes"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

// RecordResult holds the output metadata of a virtual screen recording.
type RecordResult struct {
	VideoPath     string `json:"video_path"`
	DurationSec   int    `json:"duration_sec"`
	AudioIncluded bool   `json:"audio_included"`
}

// MotionResult reports whether pixels changed between two spaced frames.
type MotionResult struct {
	Moving     bool    `json:"moving"`
	ChangedPct float64 `json:"changed_pct"`
	IntervalMs int     `json:"interval_ms"`
}

func screenWxH(screen string) string {
	if screen == "" {
		return "1280x720"
	}
	parts := strings.Split(screen, "x")
	if len(parts) >= 2 {
		return parts[0] + "x" + parts[1]
	}
	return "1280x720"
}

// RecordScreen records a short MP4 clip of the ghost's virtual Xvfb display
// (and muxes isolated PipeWire audio if --audio-null is enabled).
func RecordScreen(s *state.LanState, ghostName, outPath string, durationSec int) (RecordResult, error) {
	g, err := requireDisplay(s, ghostName)
	if err != nil {
		return RecordResult{}, err
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return RecordResult{}, fmt.Errorf("ffmpeg is required for screen recording: %w", err)
	}
	if durationSec <= 0 {
		durationSec = 3
	}
	if outPath == "" {
		outPath = filepath.Join(g.HomeDir, "logs", fmt.Sprintf("recording-%d.mp4", time.Now().UnixMilli()))
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return RecordResult{}, fmt.Errorf("create recording dir: %w", err)
	}

	videoSize := screenWxH(s.Screen)
	args := []string{
		"-y",
		"-f", "x11grab",
		"-video_size", videoSize,
		"-framerate", "15",
		"-t", fmt.Sprintf("%d", durationSec),
		"-i", g.Display,
	}

	audioIncluded := false
	if g.XDGRuntimeDir != "" {
		audioIncluded = true
		args = append(args,
			"-f", "pulse",
			"-t", fmt.Sprintf("%d", durationSec),
			"-i", "ghostlan_sink.monitor",
		)
	}

	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p")
	if audioIncluded {
		args = append(args, "-c:a", "aac", "-shortest")
	}
	args = append(args, outPath)

	cmd := exec.Command("ffmpeg", args...)
	env := make([]string, 0, len(os.Environ())+4)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "DISPLAY=") || strings.HasPrefix(e, "WAYLAND_DISPLAY=") ||
			strings.HasPrefix(e, "XAUTHORITY=") || strings.HasPrefix(e, "PULSE_SERVER=") ||
			strings.HasPrefix(e, "XDG_RUNTIME_DIR=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env, "DISPLAY="+g.Display)
	if g.XAuthority != "" {
		env = append(env, "XAUTHORITY="+g.XAuthority)
	}
	if audioIncluded {
		env = append(env,
			"XDG_RUNTIME_DIR="+g.XDGRuntimeDir,
			"PULSE_SERVER=unix:"+filepath.Join(g.XDGRuntimeDir, "pulse", "native"),
		)
	}
	cmd.Env = env

	if out, err := cmd.CombinedOutput(); err != nil {
		return RecordResult{}, fmt.Errorf("ffmpeg record: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return RecordResult{
		VideoPath:     outPath,
		DurationSec:   durationSec,
		AudioIncluded: audioIncluded,
	}, nil
}

// CheckMotion captures two screenshots spaced by intervalMs and returns pixel change percentage.
func CheckMotion(s *state.LanState, ghostName string, intervalMs int) (MotionResult, error) {
	if _, err := requireDisplay(s, ghostName); err != nil {
		return MotionResult{}, err
	}
	if intervalMs <= 0 {
		intervalMs = 500
	}

	tmpDir, err := os.MkdirTemp("", "ghostlan-motion-")
	if err != nil {
		return MotionResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	p1 := filepath.Join(tmpDir, "f1.png")
	p2 := filepath.Join(tmpDir, "f2.png")

	if _, err := Screenshot(s, ghostName, p1, ""); err != nil {
		return MotionResult{}, err
	}
	time.Sleep(time.Duration(intervalMs) * time.Millisecond)
	if _, err := Screenshot(s, ghostName, p2, ""); err != nil {
		return MotionResult{}, err
	}

	b1, err := os.ReadFile(p1)
	if err != nil {
		return MotionResult{}, err
	}
	b2, err := os.ReadFile(p2)
	if err != nil {
		return MotionResult{}, err
	}

	changedPct, err := comparePNGBytes(b1, b2)
	if err != nil {
		return MotionResult{}, err
	}
	return MotionResult{
		Moving:     changedPct > 0.05,
		ChangedPct: changedPct,
		IntervalMs: intervalMs,
	}, nil
}

func comparePNGBytes(b1, b2 []byte) (float64, error) {
	if bytes.Equal(b1, b2) {
		return 0, nil
	}
	img1, err := png.Decode(bytes.NewReader(b1))
	if err != nil {
		return 0, fmt.Errorf("decode frame 1: %w", err)
	}
	img2, err := png.Decode(bytes.NewReader(b2))
	if err != nil {
		return 0, fmt.Errorf("decode frame 2: %w", err)
	}
	b := img1.Bounds()
	if !b.Eq(img2.Bounds()) {
		return 100, nil
	}
	total := b.Dx() * b.Dy()
	if total == 0 {
		return 0, nil
	}
	changed := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r1, g1, bl1, _ := img1.At(x, y).RGBA()
			r2, g2, bl2, _ := img2.At(x, y).RGBA()
			if r1 != r2 || g1 != g2 || bl1 != bl2 {
				changed++
			}
		}
	}
	return float64(changed) * 100.0 / float64(total), nil
}
