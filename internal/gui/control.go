package gui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

// WindowInfo describes an X11 window inside a ghost's virtual display.
type WindowInfo struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	PID    int    `json:"pid,omitempty"`
}

func requireDisplay(s *state.LanState, ghostName string) (*state.Ghost, error) {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return nil, err
	}
	if g.Display == "" {
		return nil, fmt.Errorf("ghost %q has no virtual display (start LAN with `ghostlan up --gui`)", ghostName)
	}
	return g, nil
}

func runWithDisplay(g *state.Ghost, bin string, args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	env := make([]string, 0, len(os.Environ())+2)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "DISPLAY=") || strings.HasPrefix(e, "WAYLAND_DISPLAY=") || strings.HasPrefix(e, "XAUTHORITY=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env, "DISPLAY="+g.Display)
	if g.XAuthority != "" {
		env = append(env, "XAUTHORITY="+g.XAuthority)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w (%s)", bin, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Windows lists visible X11 windows inside the ghost's virtual display.
func Windows(s *state.LanState, ghostName string) ([]WindowInfo, error) {
	g, err := requireDisplay(s, ghostName)
	if err != nil {
		return nil, err
	}

	out, err := runWithDisplay(g, "xdotool", "search", "--onlyvisible", "--name", ".*")
	if err != nil {
		if strings.TrimSpace(out) == "" {
			return []WindowInfo{}, nil
		}
		return []WindowInfo{}, nil
	}

	var result []WindowInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		wid := strings.TrimSpace(line)
		if wid == "" {
			continue
		}
		info := WindowInfo{ID: wid}
		if titleOut, err := runWithDisplay(g, "xdotool", "getwindowname", wid); err == nil {
			info.Title = strings.TrimSpace(titleOut)
		}
		if pidOut, err := runWithDisplay(g, "xdotool", "getwindowpid", wid); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(pidOut)); err == nil {
				info.PID = p
			}
		}
		if geomOut, err := runWithDisplay(g, "xdotool", "getwindowgeometry", "--shell", wid); err == nil {
			for _, gl := range strings.Split(geomOut, "\n") {
				k, v, ok := strings.Cut(strings.TrimSpace(gl), "=")
				if !ok {
					continue
				}
				val, _ := strconv.Atoi(v)
				switch k {
				case "X":
					info.X = val
				case "Y":
					info.Y = val
				case "WIDTH":
					info.Width = val
				case "HEIGHT":
					info.Height = val
				}
			}
		}
		result = append(result, info)
	}
	return result, nil
}

func resolveWindowID(s *state.LanState, g *state.Ghost, selector string) (string, error) {
	if selector == "" {
		return "", nil
	}
	if _, err := strconv.ParseInt(selector, 0, 64); err == nil {
		return selector, nil
	}
	wins, err := Windows(s, g.Name)
	if err != nil {
		return "", err
	}
	needle := strings.ToLower(selector)
	for _, w := range wins {
		if strings.Contains(strings.ToLower(w.Title), needle) {
			return w.ID, nil
		}
	}
	return "", fmt.Errorf("no visible window matching %q in ghost %q", selector, g.Name)
}

// WaitWindow polls until a visible window matching titlePattern appears or timeout expires.
func WaitWindow(s *state.LanState, ghostName, titlePattern string, timeout time.Duration) (*WindowInfo, error) {
	if _, err := requireDisplay(s, ghostName); err != nil {
		return nil, err
	}
	needle := strings.ToLower(titlePattern)
	deadline := time.Now().Add(timeout)
	for {
		wins, err := Windows(s, ghostName)
		if err != nil {
			return nil, err
		}
		for i := range wins {
			if needle == "" || strings.Contains(strings.ToLower(wins[i].Title), needle) {
				return &wins[i], nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out after %s waiting for window %q in ghost %q", timeout, titlePattern, ghostName)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Screenshot captures the ghost's virtual screen (or a specific window) to a PNG file.
func Screenshot(s *state.LanState, ghostName, outPath, windowSelector string) (string, error) {
	g, err := requireDisplay(s, ghostName)
	if err != nil {
		return "", err
	}
	if outPath == "" {
		outPath = filepath.Join(g.HomeDir, "logs", fmt.Sprintf("screenshot-%d.png", time.Now().UnixMilli()))
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return "", fmt.Errorf("create screenshot dir: %w", err)
	}

	target := "root"
	if windowSelector != "" {
		wid, err := resolveWindowID(s, g, windowSelector)
		if err != nil {
			return "", err
		}
		target = wid
	}

	if _, err := runWithDisplay(g, "import", "-window", target, outPath); err != nil {
		return "", err
	}
	return outPath, nil
}

func focusWindow(g *state.Ghost, wid string) error {
	if _, err := runWithDisplay(g, "xdotool", "windowactivate", "--sync", wid); err == nil {
		return nil
	}
	// Fallback when no EWMH window manager is running inside Xvfb (_NET_ACTIVE_WINDOW unsupported).
	_, _ = runWithDisplay(g, "xdotool", "windowraise", wid)
	_, err := runWithDisplay(g, "xdotool", "windowfocus", "--sync", wid)
	return err
}

// Click moves the pointer and clicks inside the ghost's virtual display (or relative to a window).
func Click(s *state.LanState, ghostName string, x, y, button int, double bool, windowSelector string) error {
	g, err := requireDisplay(s, ghostName)
	if err != nil {
		return err
	}
	if button <= 0 {
		button = 1
	}

	args := []string{"mousemove"}
	if windowSelector != "" {
		wid, err := resolveWindowID(s, g, windowSelector)
		if err != nil {
			return err
		}
		_ = focusWindow(g, wid)
		args = append(args, "--window", wid)
	}
	args = append(args, strconv.Itoa(x), strconv.Itoa(y), "click")
	if double {
		args = append(args, "--repeat", "2", "--delay", "50")
	}
	args = append(args, strconv.Itoa(button))

	_, err = runWithDisplay(g, "xdotool", args...)
	return err
}

// Type types text into the ghost's display (optionally activating a target window first).
func Type(s *state.LanState, ghostName, text, windowSelector string) error {
	g, err := requireDisplay(s, ghostName)
	if err != nil {
		return err
	}
	if windowSelector != "" {
		wid, err := resolveWindowID(s, g, windowSelector)
		if err != nil {
			return err
		}
		_ = focusWindow(g, wid)
	}
	_, err = runWithDisplay(g, "xdotool", "type", "--clearmodifiers", "--delay", "15", "--", text)
	return err
}

// Key sends a keystroke or key combo (e.g. Return, ctrl+s, Escape) to the ghost's display.
func Key(s *state.LanState, ghostName, key, windowSelector string) error {
	g, err := requireDisplay(s, ghostName)
	if err != nil {
		return err
	}
	if windowSelector != "" {
		wid, err := resolveWindowID(s, g, windowSelector)
		if err != nil {
			return err
		}
		_ = focusWindow(g, wid)
	}
	_, err = runWithDisplay(g, "xdotool", "key", "--clearmodifiers", "--", key)
	return err
}
