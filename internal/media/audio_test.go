package media

import (
	"os/exec"
	"strings"
	"testing"
)

func TestStartAndStopAudio(t *testing.T) {
	if _, err := exec.LookPath("pipewire"); err != nil {
		t.Skip("pipewire not installed")
	}
	if _, err := exec.LookPath("pipewire-pulse"); err != nil {
		t.Skip("pipewire-pulse not installed")
	}
	if _, err := exec.LookPath("pactl"); err != nil {
		t.Skip("pactl not installed")
	}

	dir := t.TempDir()
	runtimeDir, pwPID, wpPID, pulsePID, err := StartAudio(dir)
	if err != nil {
		t.Fatalf("StartAudio failed: %v", err)
	}
	defer StopAudio(pwPID, wpPID, pulsePID)

	cmd := exec.Command("pactl", "list", "short", "sinks")
	cmd.Env = isolatedMediaEnv(dir, runtimeDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pactl list short sinks failed: %v (%s)", err, string(out))
	}
	sinks := string(out)
	if !strings.Contains(sinks, "ghostlan_sink") || !strings.Contains(sinks, "ghostlan_mic") {
		t.Fatalf("expected ghostlan_sink and ghostlan_mic in sinks, got:\n%s", sinks)
	}
}
