package media

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

func isolatedMediaEnv(homeDir, runtimeDir string) []string {
	env := make([]string, 0, len(os.Environ())+6)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "XDG_RUNTIME_DIR=") ||
			strings.HasPrefix(e, "PULSE_SERVER=") ||
			strings.HasPrefix(e, "PIPEWIRE_REMOTE=") ||
			strings.HasPrefix(e, "DBUS_SESSION_BUS_ADDRESS=") ||
			strings.HasPrefix(e, "HOME=") ||
			strings.HasPrefix(e, "XDG_CONFIG_HOME=") {
			continue
		}
		env = append(env, e)
	}
	return append(env,
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+filepath.Join(homeDir, "config"),
		"XDG_RUNTIME_DIR="+runtimeDir,
		"PULSE_SERVER=unix:"+filepath.Join(runtimeDir, "pulse", "native"),
	)
}

func startDaemon(bin string, env []string, logPath string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(bin)
	cmd.Env = env
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return 0, err
	}
	_ = f.Close()
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

func waitSocket(sockPath string, pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			return nil
		}
		if err := syscall.Kill(pid, 0); err != nil {
			return fmt.Errorf("process %d exited while waiting for %s", pid, sockPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for socket %s", sockPath)
}

const wireplumberDisableHWConf = `wireplumber.profiles = {
  main = {
    monitor.alsa = disabled
    monitor.alsa-midi = disabled
    monitor.bluez = disabled
    monitor.v4l2 = disabled
    monitor.libcamera = disabled
  }
}
`

// StartAudio launches an isolated PipeWire + WirePlumber (hardware monitors disabled) + pipewire-pulse
// instance in homeDir/run with virtual null sinks (no host hardware/mic/speaker bleed).
func StartAudio(homeDir string) (runtimeDir string, pwPID, wpPID, pulsePID int, err error) {
	runtimeDir = filepath.Join(homeDir, "run")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return "", 0, 0, 0, fmt.Errorf("create runtime dir %s: %w", runtimeDir, err)
	}
	_ = os.Chmod(runtimeDir, 0o700)

	wpConfDir := filepath.Join(homeDir, "config", "wireplumber", "wireplumber.conf.d")
	if err := os.MkdirAll(wpConfDir, 0o755); err != nil {
		return "", 0, 0, 0, fmt.Errorf("create wireplumber config dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(wpConfDir, "90-disable-hw.conf"), []byte(wireplumberDisableHWConf), 0o644); err != nil {
		return "", 0, 0, 0, fmt.Errorf("write wireplumber config: %w", err)
	}

	env := isolatedMediaEnv(homeDir, runtimeDir)

	defer func() {
		if err != nil {
			StopAudio(pwPID, wpPID, pulsePID)
		}
	}()

	pwPID, err = startDaemon("pipewire", env, filepath.Join(homeDir, "logs", "pipewire.log"))
	if err != nil {
		return "", 0, 0, 0, fmt.Errorf("start pipewire: %w", err)
	}
	if err = waitSocket(filepath.Join(runtimeDir, "pipewire-0"), pwPID, 3*time.Second); err != nil {
		return "", 0, 0, 0, fmt.Errorf("pipewire socket: %w", err)
	}

	if _, wpErr := exec.LookPath("wireplumber"); wpErr == nil {
		wpPID, err = startDaemon("wireplumber", env, filepath.Join(homeDir, "logs", "wireplumber.log"))
		if err != nil {
			return "", 0, 0, 0, fmt.Errorf("start wireplumber: %w", err)
		}
	}

	pulsePID, err = startDaemon("pipewire-pulse", env, filepath.Join(homeDir, "logs", "pipewire-pulse.log"))
	if err != nil {
		return "", 0, 0, 0, fmt.Errorf("start pipewire-pulse: %w", err)
	}
	if err = waitSocket(filepath.Join(runtimeDir, "pulse", "native"), pulsePID, 3*time.Second); err != nil {
		return "", 0, 0, 0, fmt.Errorf("pipewire-pulse socket: %w", err)
	}

	// Create virtual null output sink (+ monitor) and virtual null mic sink.
	cmds := [][]string{
		{"pactl", "load-module", "module-null-sink", "sink_name=ghostlan_sink", "sink_properties=device.description=Ghostlan_Null_Sink"},
		{"pactl", "load-module", "module-null-sink", "sink_name=ghostlan_mic", "sink_properties=device.description=Ghostlan_Null_Mic"},
	}
	for _, args := range cmds {
		c := exec.Command(args[0], args[1:]...)
		c.Env = env
		if out, cErr := c.CombinedOutput(); cErr != nil {
			return "", 0, 0, 0, fmt.Errorf("%s: %w (%s)", strings.Join(args, " "), cErr, strings.TrimSpace(string(out)))
		}
	}
	// Best-effort defaults
	for _, args := range [][]string{
		{"pactl", "set-default-sink", "ghostlan_sink"},
		{"pactl", "set-default-source", "ghostlan_sink.monitor"},
	} {
		c := exec.Command(args[0], args[1:]...)
		c.Env = env
		_ = c.Run()
	}

	return runtimeDir, pwPID, wpPID, pulsePID, nil
}

func killProc(pid int) {
	if pid > 0 && syscall.Kill(pid, 0) == nil {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if syscall.Kill(pid, 0) != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// StopAudio terminates per-ghost pipewire-pulse, wireplumber, and pipewire daemons.
func StopAudio(pwPID, wpPID, pulsePID int) {
	killProc(pulsePID)
	killProc(wpPID)
	killProc(pwPID)
}

// StopAllAudio stops isolated audio daemons for every ghost in the LAN.
func StopAllAudio(s *state.LanState) {
	for _, g := range s.Ghosts {
		if g.PipeWirePID > 0 || g.WirePlumberPID > 0 || g.PulsePID > 0 {
			StopAudio(g.PipeWirePID, g.WirePlumberPID, g.PulsePID)
			g.PipeWirePID = 0
			g.WirePlumberPID = 0
			g.PulsePID = 0
		}
	}
}
