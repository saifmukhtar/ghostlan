package media

import (
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

var (
	meanVolRe = regexp.MustCompile(`mean_volume:\s*(-?[0-9]+(?:\.[0-9]+)?)\s*dB`)
	maxVolRe  = regexp.MustCompile(`max_volume:\s*(-?[0-9]+(?:\.[0-9]+)?)\s*dB`)
)

// AudioCheckResult reports measured volume levels on the ghost's virtual null sink monitor.
type AudioCheckResult struct {
	MeanDB      float64 `json:"mean_db"`
	MaxDB       float64 `json:"max_db"`
	Silent      bool    `json:"silent"`
	DurationSec int     `json:"duration_sec"`
}

// CheckAudio samples audio from ghostlan_sink.monitor via ffmpeg volumedetect.
func CheckAudio(s *state.LanState, ghostName string, durationSec int) (AudioCheckResult, error) {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return AudioCheckResult{}, err
	}
	if g.XDGRuntimeDir == "" {
		return AudioCheckResult{}, fmt.Errorf("ghost %q has no isolated audio (start LAN with --audio-null)", ghostName)
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return AudioCheckResult{}, fmt.Errorf("ffmpeg is required for audio check: %w", err)
	}
	if durationSec <= 0 {
		durationSec = 2
	}

	cmd := exec.Command(
		"ffmpeg",
		"-t", strconv.Itoa(durationSec),
		"-f", "pulse",
		"-i", "ghostlan_sink.monitor",
		"-af", "volumedetect",
		"-f", "null", "-",
	)
	cmd.Env = isolatedMediaEnv(g.HomeDir, g.XDGRuntimeDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return AudioCheckResult{}, fmt.Errorf("ffmpeg volumedetect: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	meanDB, maxDB, err := parseVolumeDetect(string(out))
	if err != nil {
		return AudioCheckResult{}, err
	}
	return AudioCheckResult{
		MeanDB:      meanDB,
		MaxDB:       maxDB,
		Silent:      meanDB <= -60.0,
		DurationSec: durationSec,
	}, nil
}

func parseVolumeDetect(output string) (meanDB, maxDB float64, err error) {
	m1 := meanVolRe.FindStringSubmatch(output)
	m2 := maxVolRe.FindStringSubmatch(output)
	if m1 == nil || m2 == nil {
		return 0, 0, fmt.Errorf("could not parse volumedetect output")
	}
	meanDB, err = strconv.ParseFloat(m1[1], 64)
	if err != nil {
		return 0, 0, err
	}
	maxDB, err = strconv.ParseFloat(m2[1], 64)
	if err != nil {
		return 0, 0, err
	}
	return meanDB, maxDB, nil
}
