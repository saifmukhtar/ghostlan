package proc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/saifmukhtar/ghostlan/internal/state"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

func buildEnv(s *state.LanState, g *state.Ghost, extraEnv map[string]string) []string {
	ipOnly := strings.Split(g.IP, "/")[0]
	overrides := map[string]string{
		"HOME":            g.HomeDir,
		"TMPDIR":          filepath.Join(g.HomeDir, "tmp"),
		"XDG_CONFIG_HOME": filepath.Join(g.HomeDir, "config"),
		"XDG_DATA_HOME":   filepath.Join(g.HomeDir, "data"),
		"XDG_STATE_HOME":  filepath.Join(g.HomeDir, "state"),
		"XDG_CACHE_HOME":  filepath.Join(g.HomeDir, "cache"),
		"GHOSTLAN_GHOST":  g.Name,
		"GHOSTLAN_IP":     ipOnly,
		"GHOSTLAN_LAN":    s.Name,
	}

	envMap := make(map[string]string)
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range overrides {
		envMap[k] = v
	}
	if g.Display != "" {
		delete(envMap, "WAYLAND_DISPLAY")
		envMap["DISPLAY"] = g.Display
		if g.XAuthority != "" {
			envMap["XAUTHORITY"] = g.XAuthority
		}
		envMap["QT_QPA_PLATFORM"] = "xcb"
		envMap["GDK_BACKEND"] = "x11"
		envMap["SDL_VIDEODRIVER"] = "x11"
		envMap["ELECTRON_OZONE_PLATFORM_HINT"] = "x11"
		envMap["LIBGL_ALWAYS_SOFTWARE"] = "1"
	}
	if g.XDGRuntimeDir != "" {
		delete(envMap, "PIPEWIRE_REMOTE")
		envMap["XDG_RUNTIME_DIR"] = g.XDGRuntimeDir
		envMap["PULSE_SERVER"] = "unix:" + filepath.Join(g.XDGRuntimeDir, "pulse", "native")
	}
	for k, v := range extraEnv {
		envMap[k] = v
	}

	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	return env
}

func enterArgs(s *state.LanState, g *state.Ghost, userCmd []string) []string {
	resolvPath := ""
	if s.NAT {
		resolvPath = filepath.Join("/etc/netns", g.NetNS, "resolv.conf")
	}
	args := []string{"_enter", g.NetNS, resolvPath, "--"}
	return append(args, userCmd...)
}

// EnterAndExec switches the current process into nsName (and optionally bind-mounts
// resolvPath over /etc/resolv.conf), drops new privileges, and execs userCmd.
func EnterAndExec(nsName, resolvPath string, userCmd []string) error {
	if len(userCmd) == 0 {
		return fmt.Errorf("command is required")
	}
	runtime.LockOSThread()

	targetNS, err := netns.GetFromName(nsName)
	if err != nil {
		return fmt.Errorf("open netns %s: %w", nsName, err)
	}
	if err := netns.Set(targetNS); err != nil {
		_ = targetNS.Close()
		return fmt.Errorf("enter netns %s: %w", nsName, err)
	}
	_ = targetNS.Close()

	if resolvPath != "" {
		if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
			return fmt.Errorf("unshare mount namespace: %w", err)
		}
		if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
			return fmt.Errorf("make root mount private: %w", err)
		}
		if err := unix.Mount(resolvPath, "/etc/resolv.conf", "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind-mount resolv.conf: %w", err)
		}
	}

	// Ensure child process cannot retain or acquire elevated capabilities.
	_ = unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)

	binPath, err := exec.LookPath(userCmd[0])
	if err != nil {
		return fmt.Errorf("lookup %q: %w", userCmd[0], err)
	}
	return syscall.Exec(binPath, userCmd, os.Environ())
}

// Exec runs a one-shot command inside the ghost's network namespace and isolated environment,
// streaming stdout/stderr to the caller and returning the exit code.
func Exec(s *state.LanState, ghostName string, userCmd []string) (int, error) {
	if len(userCmd) == 0 {
		return 1, fmt.Errorf("command is required")
	}
	g, err := s.Ghost(ghostName)
	if err != nil {
		return 1, err
	}

	cmd := exec.Command("/proc/self/exe", enterArgs(s, g, userCmd)...)
	cmd.Env = buildEnv(s, g, nil)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode(), nil
		}
		return 1, fmt.Errorf("exec in %s: %w", ghostName, err)
	}
	return 0, nil
}

// ExecResult holds captured output and exit status for ExecCapture.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// ExecCapture runs a one-shot command inside the ghost and captures stdout/stderr.
func ExecCapture(ctx context.Context, s *state.LanState, ghostName string, userCmd []string) (ExecResult, error) {
	return ExecCaptureWithEnv(ctx, s, ghostName, userCmd, nil)
}

// ExecCaptureWithEnv runs a one-shot command inside the ghost with optional extra env vars.
func ExecCaptureWithEnv(ctx context.Context, s *state.LanState, ghostName string, userCmd []string, extraEnv map[string]string) (ExecResult, error) {
	if len(userCmd) == 0 {
		return ExecResult{ExitCode: 1}, fmt.Errorf("command is required")
	}
	g, err := s.Ghost(ghostName)
	if err != nil {
		return ExecResult{ExitCode: 1}, err
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, "/proc/self/exe", enterArgs(s, g, userCmd)...)
	cmd.Env = buildEnv(s, g, extraEnv)
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return ExecResult{
				ExitCode: exitErr.ExitCode(),
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
			}, nil
		}
		return ExecResult{
			ExitCode: 1,
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
		}, fmt.Errorf("exec in %s: %w", ghostName, err)
	}
	return ExecResult{
		ExitCode: 0,
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
	}, nil
}

func nextProcID(g *state.Ghost) string {
	maxN := 0
	for id := range g.Procs {
		if strings.HasPrefix(id, "proc-") {
			if n, err := strconv.Atoi(strings.TrimPrefix(id, "proc-")); err == nil && n > maxN {
				maxN = n
			}
		}
	}
	return fmt.Sprintf("proc-%d", maxN+1)
}

// Start launches a detached background process inside the ghost's netns and isolated env.
func Start(s *state.LanState, ghostName string, userCmd []string) (*state.Proc, error) {
	return StartWithEnv(s, ghostName, userCmd, nil)
}

// StartWithEnv launches a detached background process with optional extra env vars.
func StartWithEnv(s *state.LanState, ghostName string, userCmd []string, extraEnv map[string]string) (*state.Proc, error) {
	if len(userCmd) == 0 {
		return nil, fmt.Errorf("command is required")
	}
	g, err := s.Ghost(ghostName)
	if err != nil {
		return nil, err
	}

	procID := nextProcID(g)
	logPath := filepath.Join(g.HomeDir, "logs", procID+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open log file %s: %w", logPath, err)
	}
	if os.Geteuid() == 0 && s.OwnerUID > 0 {
		_ = os.Chown(logPath, s.OwnerUID, s.OwnerGID)
	}

	cmd := exec.Command("/proc/self/exe", enterArgs(s, g, userCmd)...)
	cmd.Env = buildEnv(s, g, extraEnv)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start in %s: %w", ghostName, err)
	}
	_ = logFile.Close()

	p := &state.Proc{
		ID:        procID,
		PID:       cmd.Process.Pid,
		Command:   userCmd,
		LogFile:   logPath,
		StartedAt: time.Now().UTC(),
		Status:    "running",
	}
	_ = cmd.Process.Release()

	g.Procs[procID] = p
	if err := state.Save(s); err != nil {
		return nil, err
	}
	return p, nil
}

// IsAlive checks whether a tracked process (or its process group) is still running and not a zombie.
func IsAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	statStr := string(statBytes)
	if idx := strings.LastIndex(statStr, ")"); idx != -1 && idx+2 < len(statStr) {
		if statStr[idx+2] == 'Z' {
			return false
		}
	}
	return true
}

// Stop terminates a tracked background process (SIGTERM, then SIGKILL after timeout).
func Stop(s *state.LanState, ghostName, procID string) error {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return err
	}
	p, ok := g.Procs[procID]
	if !ok {
		return fmt.Errorf("process %q not found in ghost %q", procID, ghostName)
	}

	terminateGroup(p.PID)
	p.Status = "stopped"
	return state.Save(s)
}

// StopAll terminates all tracked background processes across every ghost in the LAN.
func StopAll(s *state.LanState) {
	for _, g := range s.Ghosts {
		for _, p := range g.Procs {
			terminateGroup(p.PID)
			p.Status = "stopped"
		}
	}
}

func terminateGroup(pid int) {
	if !IsAlive(pid) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !IsAlive(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// LogResult holds filtered log output and line counts.
type LogResult struct {
	Content      string `json:"content"`
	TotalLines   int    `json:"total_lines"`
	MatchedLines int    `json:"matched_lines"`
}

// WaitLogResult holds the matching line when WaitLog succeeds.
type WaitLogResult struct {
	MatchedLine string `json:"matched_line"`
	LineNumber  int    `json:"line_number"`
	LogFile     string `json:"log_file"`
}

func resolveProc(s *state.LanState, ghostName, procID string) (*state.Proc, error) {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return nil, err
	}
	if procID == "" {
		if len(g.Procs) == 0 {
			return nil, fmt.Errorf("no processes recorded for ghost %q", ghostName)
		}
		if len(g.Procs) == 1 {
			for id := range g.Procs {
				procID = id
			}
		} else {
			return nil, fmt.Errorf("ghost %q has multiple processes; specify --proc <id>", ghostName)
		}
	}
	p, ok := g.Procs[procID]
	if !ok {
		return nil, fmt.Errorf("process %q not found in ghost %q", procID, ghostName)
	}
	return p, nil
}

func compileMatcher(pattern string) func(string) bool {
	if pattern == "" {
		return func(string) bool { return true }
	}
	if re, err := regexp.Compile("(?i)" + pattern); err == nil {
		return re.MatchString
	}
	needle := strings.ToLower(pattern)
	return func(line string) bool {
		return strings.Contains(strings.ToLower(line), needle)
	}
}

// ReadLogs returns the last tailLines lines from a ghost process log file.
func ReadLogs(s *state.LanState, ghostName, procID string, tailLines int) (string, error) {
	res, err := ReadLogsFiltered(s, ghostName, procID, tailLines, 0, "")
	return res.Content, err
}

// ReadLogsFiltered reads a process log with optional sinceLine (1-based), regex/substring filter, and tail limit.
func ReadLogsFiltered(s *state.LanState, ghostName, procID string, tailLines, sinceLine int, filter string) (LogResult, error) {
	p, err := resolveProc(s, ghostName, procID)
	if err != nil {
		return LogResult{}, err
	}
	data, err := os.ReadFile(p.LogFile)
	if err != nil {
		return LogResult{}, fmt.Errorf("read log %s: %w", p.LogFile, err)
	}
	content := strings.TrimRight(string(data), "\n")
	if content == "" {
		return LogResult{}, nil
	}
	lines := strings.Split(content, "\n")
	total := len(lines)

	if sinceLine > 0 {
		if sinceLine >= total {
			return LogResult{TotalLines: total}, nil
		}
		lines = lines[sinceLine:]
	}

	if filter != "" {
		match := compileMatcher(filter)
		filtered := make([]string, 0, len(lines))
		for _, l := range lines {
			if match(l) {
				filtered = append(filtered, l)
			}
		}
		lines = filtered
	}
	matched := len(lines)

	if tailLines > 0 && len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	return LogResult{
		Content:      strings.Join(lines, "\n"),
		TotalLines:   total,
		MatchedLines: matched,
	}, nil
}

// WaitLog polls a process log file until a line matches pattern (regex or case-insensitive substring).
func WaitLog(ctx context.Context, s *state.LanState, ghostName, procID, pattern string, sinceLine int, timeout time.Duration) (WaitLogResult, error) {
	if pattern == "" {
		return WaitLogResult{}, fmt.Errorf("pattern is required")
	}
	p, err := resolveProc(s, ghostName, procID)
	if err != nil {
		return WaitLogResult{}, err
	}
	match := compileMatcher(pattern)
	deadline := time.Now().Add(timeout)

	for {
		if data, err := os.ReadFile(p.LogFile); err == nil {
			content := strings.TrimRight(string(data), "\n")
			if content != "" {
				lines := strings.Split(content, "\n")
				start := 0
				if sinceLine > 0 && sinceLine < len(lines) {
					start = sinceLine
				} else if sinceLine >= len(lines) {
					start = len(lines)
				}
				for i := start; i < len(lines); i++ {
					if match(lines[i]) {
						return WaitLogResult{
							MatchedLine: lines[i],
							LineNumber:  i + 1,
							LogFile:     p.LogFile,
						}, nil
					}
				}
			}
		}
		if time.Now().After(deadline) {
			return WaitLogResult{}, fmt.Errorf("timed out after %s waiting for log pattern %q in %s/%s", timeout, pattern, ghostName, p.ID)
		}
		select {
		case <-ctx.Done():
			return WaitLogResult{}, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}
