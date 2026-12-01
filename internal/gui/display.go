package gui

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

const DefaultScreen = "1280x720x24"

var screenRe = regexp.MustCompile(`^(\d{3,4})x(\d{3,4})(?:x(\d{1,2}))?$`)

// NormalizeScreen validates WxH or WxHxD and defaults depth to 24.
func NormalizeScreen(s string) (string, error) {
	if s == "" {
		return DefaultScreen, nil
	}
	m := screenRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", fmt.Errorf("invalid screen %q: expected WxH or WxHxD (e.g. 1280x720)", s)
	}
	depth := m[3]
	if depth == "" {
		depth = "24"
	}
	return fmt.Sprintf("%sx%sx%s", m[1], m[2], depth), nil
}

func findFreeDisplay() (int, error) {
	for n := 99; n < 300; n++ {
		lock := fmt.Sprintf("/tmp/.X%d-lock", n)
		sock := fmt.Sprintf("/tmp/.X11-unix/X%d", n)
		if _, err := os.Stat(lock); err == nil {
			continue
		}
		if _, err := os.Stat(sock); err == nil {
			continue
		}
		return n, nil
	}
	return 0, fmt.Errorf("no free X11 display found in :99..:299")
}

func writeXAuthority(authPath, display string) error {
	cookieBytes := make([]byte, 16)
	if _, err := rand.Read(cookieBytes); err != nil {
		return fmt.Errorf("generate xauth cookie: %w", err)
	}
	cookie := hex.EncodeToString(cookieBytes)

	// Ensure 0600 file exists before xauth writes to it.
	if err := os.WriteFile(authPath, nil, 0o600); err != nil {
		return fmt.Errorf("create xauthority %s: %w", authPath, err)
	}
	_ = os.Chmod(authPath, 0o600)

	c := exec.Command("xauth", "-q", "-f", authPath, "add", display, ".", cookie)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("xauth add %s: %w (%s)", display, err, strings.TrimSpace(string(out)))
	}
	_ = os.Chmod(authPath, 0o600)
	return nil
}

// StartDisplay launches a dedicated headless Xvfb instance with per-ghost Xauthority
// and waits for its X11 socket.
func StartDisplay(homeDir, screen string) (string, string, int, error) {
	normScreen, err := NormalizeScreen(screen)
	if err != nil {
		return "", "", 0, err
	}
	n, err := findFreeDisplay()
	if err != nil {
		return "", "", 0, err
	}
	display := fmt.Sprintf(":%d", n)

	authPath := filepath.Join(homeDir, "Xauthority")
	if err := writeXAuthority(authPath, display); err != nil {
		return "", "", 0, err
	}

	logPath := filepath.Join(homeDir, "logs", "xvfb.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return "", "", 0, fmt.Errorf("create xvfb log dir: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", "", 0, fmt.Errorf("open xvfb log %s: %w", logPath, err)
	}

	cmd := exec.Command("Xvfb", display, "-screen", "0", normScreen, "-nolisten", "tcp", "-auth", authPath)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return "", "", 0, fmt.Errorf("start Xvfb on %s: %w", display, err)
	}
	_ = logFile.Close()
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()

	sock := fmt.Sprintf("/tmp/.X11-unix/X%d", n)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			return display, authPath, pid, nil
		}
		if err := syscall.Kill(pid, 0); err != nil {
			return "", "", 0, fmt.Errorf("Xvfb on %s exited prematurely (see %s)", display, logPath)
		}
		time.Sleep(50 * time.Millisecond)
	}

	StopDisplay(pid, display)
	return "", "", 0, fmt.Errorf("timed out waiting for Xvfb socket %s", sock)
}

// StopDisplay terminates an Xvfb (and optional WM) process and cleans up its lock/socket files.
func StopDisplay(pid int, display string) {
	killProc(pid)
	if strings.HasPrefix(display, ":") {
		if n, err := strconv.Atoi(strings.TrimPrefix(display, ":")); err == nil {
			_ = os.Remove(fmt.Sprintf("/tmp/.X%d-lock", n))
			_ = os.Remove(fmt.Sprintf("/tmp/.X11-unix/X%d", n))
		}
	}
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

// StartWM launches a lightweight window manager (openbox or fluxbox if installed) inside display.
// Returns (0, nil) if no supported WM binary is installed on the host.
func StartWM(homeDir, display, authPath string) (int, error) {
	var wmBin string
	for _, candidate := range []string{"openbox", "fluxbox"} {
		if p, err := exec.LookPath(candidate); err == nil {
			wmBin = p
			break
		}
	}
	if wmBin == "" {
		return 0, nil
	}

	logPath := filepath.Join(homeDir, "logs", "wm.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open wm log %s: %w", logPath, err)
	}

	cmd := exec.Command(wmBin)
	env := make([]string, 0, len(os.Environ())+5)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "DISPLAY=") || strings.HasPrefix(e, "WAYLAND_DISPLAY=") ||
			strings.HasPrefix(e, "XAUTHORITY=") || strings.HasPrefix(e, "HOME=") ||
			strings.HasPrefix(e, "XDG_CONFIG_HOME=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env,
		"DISPLAY="+display,
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+filepath.Join(homeDir, "config"),
	)
	if authPath != "" {
		env = append(env, "XAUTHORITY="+authPath)
	}
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return 0, fmt.Errorf("start %s on %s: %w", filepath.Base(wmBin), display, err)
	}
	_ = logFile.Close()
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

// StopAllDisplays tears down Xvfb and WM processes for all ghosts in the LAN.
func StopAllDisplays(s *state.LanState) {
	for _, g := range s.Ghosts {
		if g.WMPID > 0 {
			killProc(g.WMPID)
			g.WMPID = 0
		}
		if g.XvfbPID > 0 || g.Display != "" {
			StopDisplay(g.XvfbPID, g.Display)
			g.XvfbPID = 0
		}
	}
}
