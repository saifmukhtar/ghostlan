package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/saifmukhtar/ghostlan/internal/state"
)

const (
	DefaultPort = 7332
	DefaultFPS  = 30

	frameTypeVideo byte = 0x01
	frameTypeAudio byte = 0x02

	audioSampleRate = 48000
	audioChannels   = 2
	// 20ms of 48kHz stereo s16le PCM = 48000 * 0.02 * 2 * 2 = 3840 bytes.
	audioChunkBytes = 3840
)

// Options configures the local ghostlan serve HTTP/WebSocket viewer.
type Options struct {
	LanName   string
	GhostName string
	Port      int
	FPS       int
}

// GhostInfo describes a single GUI-enabled ghost exposed to the web UI.
type GhostInfo struct {
	Name    string `json:"name"`
	IP      string `json:"ip"`
	Display string `json:"display"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

// InfoResponse is returned by GET /api/info.
type InfoResponse struct {
	Lan           string      `json:"lan"`
	AudioNull     bool        `json:"audio_null"`
	SelectedGhost string      `json:"selected_ghost,omitempty"`
	FPS           int         `json:"fps"`
	Ghosts        []GhostInfo `json:"ghosts"`
}

type inputEvent struct {
	Type   string `json:"type"`
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
	Button int    `json:"button,omitempty"`
	DeltaY int    `json:"deltaY,omitempty"`
	Key    string `json:"key,omitempty"`
	Ctrl   bool   `json:"ctrl,omitempty"`
	Alt    bool   `json:"alt,omitempty"`
	Shift  bool   `json:"shift,omitempty"`
	Meta   bool   `json:"meta,omitempty"`
}

type statsMessage struct {
	Type      string  `json:"type"`
	FPS       float64 `json:"fps"`
	CaptureMs int64   `json:"capture_ms"`
	Audio     bool    `json:"audio"`
}

// Server serves the live web viewer for one or all GUI ghosts in a LAN.
type Server struct {
	state *state.LanState
	opts  Options
	mux   *http.ServeMux
}

// New validates options against the active LAN state and builds the HTTP/WS handler.
func New(s *state.LanState, opts Options) (*Server, error) {
	if s == nil {
		return nil, fmt.Errorf("nil LAN state")
	}
	if !s.GUI {
		return nil, fmt.Errorf("lan %q was started without --gui", s.Name)
	}
	if opts.GhostName != "" {
		if _, ok := s.Ghosts[opts.GhostName]; !ok {
			return nil, fmt.Errorf("ghost %q does not exist in lan %q", opts.GhostName, s.Name)
		}
	}
	if opts.Port <= 0 {
		opts.Port = DefaultPort
	}
	if opts.FPS <= 0 {
		opts.FPS = DefaultFPS
	}
	if opts.FPS > 60 {
		opts.FPS = 60
	}

	srv := &Server{
		state: s,
		opts:  opts,
		mux:   http.NewServeMux(),
	}

	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		return nil, fmt.Errorf("embed ui: %w", err)
	}
	fileServer := http.FileServer(http.FS(sub))

	srv.mux.Handle("/", fileServer)
	srv.mux.HandleFunc("/api/info", srv.handleInfo)
	srv.mux.HandleFunc("/ws/ghost/", srv.handleGhostWS)

	return srv, nil
}

// ListenAddr returns the strict loopback listen address (127.0.0.1:<port>).
func (s *Server) ListenAddr() string {
	return fmt.Sprintf("127.0.0.1:%d", s.opts.Port)
}

// Handler returns the HTTP handler for testing or serving.
func (s *Server) Handler() http.Handler {
	return s.mux
}

// ListenAndServe binds strictly to 127.0.0.1:<port> and blocks until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.ListenAddr())
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.ListenAddr(), err)
	}
	return s.Serve(ctx, ln)
}

// Serve runs the HTTP server on ln until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	httpSrv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.buildInfo())
}

func (s *Server) buildInfo() InfoResponse {
	w, h := parseScreenDimensions(s.state.Screen)
	names := make([]string, 0, len(s.state.Ghosts))
	for name := range s.state.Ghosts {
		names = append(names, name)
	}
	sort.Strings(names)

	ghosts := make([]GhostInfo, 0, len(names))
	for _, name := range names {
		g := s.state.Ghosts[name]
		if g.Display == "" {
			continue
		}
		ghosts = append(ghosts, GhostInfo{
			Name:    name,
			IP:      g.IP,
			Display: g.Display,
			Width:   w,
			Height:  h,
		})
	}

	return InfoResponse{
		Lan:           s.state.Name,
		AudioNull:     s.state.AudioNull,
		SelectedGhost: s.opts.GhostName,
		FPS:           s.opts.FPS,
		Ghosts:        ghosts,
	}
}

func (s *Server) handleGhostWS(w http.ResponseWriter, r *http.Request) {
	if !isAllowedOrigin(r.Header.Get("Origin")) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}

	ghostName := strings.TrimPrefix(r.URL.Path, "/ws/ghost/")
	if ghostName == "" || strings.Contains(ghostName, "/") {
		http.Error(w, "invalid ghost name", http.StatusBadRequest)
		return
	}

	g, ok := s.state.Ghosts[ghostName]
	if !ok {
		http.Error(w, "ghost not found", http.StatusNotFound)
		return
	}
	if g.Display == "" {
		http.Error(w, "ghost has no display", http.StatusBadRequest)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Validated explicitly via isAllowedOrigin above.
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var writeMu sync.Mutex
	writeMsg := func(msgType websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wCtx, wCancel := context.WithTimeout(ctx, 2*time.Second)
		defer wCancel()
		return conn.Write(wCtx, msgType, data)
	}

	wPx, hPx := parseScreenDimensions(s.state.Screen)
	hasAudio := s.state.AudioNull && g.XDGRuntimeDir != ""

	var wg sync.WaitGroup

	// Video capture stream.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		_ = s.streamVideo(ctx, g, wPx, hPx, hasAudio, writeMsg)
	}()

	// Audio capture stream (when --audio-null is enabled).
	if hasAudio {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.streamAudio(ctx, g, writeMsg)
		}()
	}

	// Input worker (serializes xdotool calls and coalesces mousemove).
	inputCh := make(chan inputEvent, 32)
	wg.Add(1)
	go func() {
		defer wg.Done()
		runInputWorker(ctx, g, inputCh)
	}()

	// Read input events from browser until closed.
	for {
		msgType, payload, err := conn.Read(ctx)
		if err != nil {
			cancel()
			break
		}
		if msgType != websocket.MessageText {
			continue
		}
		var ev inputEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			continue
		}
		select {
		case inputCh <- ev:
		default:
			// Drop oldest queued event if full to keep input responsive.
			select {
			case <-inputCh:
			default:
			}
			select {
			case inputCh <- ev:
			default:
			}
		}
	}

	wg.Wait()
}

func (s *Server) streamVideo(
	ctx context.Context,
	g *state.Ghost,
	width, height int,
	hasAudio bool,
	writeMsg func(websocket.MessageType, []byte) error,
) error {
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "x11grab",
		"-framerate", strconv.Itoa(s.opts.FPS),
		"-video_size", fmt.Sprintf("%dx%d", width, height),
		"-i", g.Display,
		"-f", "mjpeg",
		"-q:v", "6",
		"pipe:1",
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Env = append(os.Environ(),
		"DISPLAY="+g.Display,
		"XAUTHORITY="+g.XAuthority,
	)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Wait() }()

	frameCount := 0
	windowStart := time.Now()
	var totalCapture time.Duration

	return splitJPEGFrames(stdout, func(frame []byte) error {
		t0 := time.Now()
		buf := make([]byte, 1+len(frame))
		buf[0] = frameTypeVideo
		copy(buf[1:], frame)
		if err := writeMsg(websocket.MessageBinary, buf); err != nil {
			return err
		}
		totalCapture += time.Since(t0)
		frameCount++

		elapsed := time.Since(windowStart)
		if elapsed >= time.Second {
			avgMs := totalCapture.Milliseconds() / int64(frameCount)
			fps := float64(frameCount) / elapsed.Seconds()
			raw, _ := json.Marshal(statsMessage{
				Type:      "stats",
				FPS:       float64(int(fps*10+0.5)) / 10,
				CaptureMs: avgMs,
				Audio:     hasAudio,
			})
			_ = writeMsg(websocket.MessageText, raw)
			frameCount = 0
			totalCapture = 0
			windowStart = time.Now()
		}
		return nil
	})
}

func (s *Server) streamAudio(
	ctx context.Context,
	g *state.Ghost,
	writeMsg func(websocket.MessageType, []byte) error,
) error {
	pulseSock := filepath.Join(g.XDGRuntimeDir, "pulse", "native")
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "pulse",
		"-i", "ghostlan_sink.monitor",
		"-ac", strconv.Itoa(audioChannels),
		"-ar", strconv.Itoa(audioSampleRate),
		"-f", "s16le",
		"pipe:1",
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Env = append(os.Environ(),
		"PULSE_SERVER=unix:"+pulseSock,
		"XDG_RUNTIME_DIR="+g.XDGRuntimeDir,
	)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Wait() }()

	chunk := make([]byte, 1+audioChunkBytes)
	chunk[0] = frameTypeAudio
	for {
		n, err := io.ReadFull(stdout, chunk[1:])
		if n > 0 {
			if wErr := writeMsg(websocket.MessageBinary, chunk[:1+n]); wErr != nil {
				return wErr
			}
		}
		if err != nil {
			return err
		}
	}
}

func runInputWorker(ctx context.Context, g *state.Ghost, ch <-chan inputEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			// Coalesce queued mousemove events to avoid lagging behind.
			if ev.Type == "mousemove" {
			drain:
				for {
					select {
					case next := <-ch:
						if next.Type == "mousemove" {
							ev = next
							continue
						}
						executeInput(ctx, g, ev)
						ev = next
						break drain
					default:
						break drain
					}
				}
			}
			executeInput(ctx, g, ev)
		}
	}
}

func executeInput(ctx context.Context, g *state.Ghost, ev inputEvent) {
	var args []string
	switch ev.Type {
	case "mousemove":
		args = []string{"mousemove", strconv.Itoa(ev.X), strconv.Itoa(ev.Y)}
	case "mousedown":
		btn := normalizeMouseButton(ev.Button)
		args = []string{"mousemove", strconv.Itoa(ev.X), strconv.Itoa(ev.Y), "mousedown", btn}
	case "mouseup":
		btn := normalizeMouseButton(ev.Button)
		args = []string{"mousemove", strconv.Itoa(ev.X), strconv.Itoa(ev.Y), "mouseup", btn}
	case "wheel":
		btn := "4"
		if ev.DeltaY > 0 {
			btn = "5"
		}
		args = []string{"mousemove", strconv.Itoa(ev.X), strconv.Itoa(ev.Y), "click", btn}
	case "keydown":
		keysym := mapJSKeyToX11(ev.Key, ev.Ctrl, ev.Alt, ev.Shift, ev.Meta)
		if keysym == "" {
			return
		}
		args = []string{"key", "--clearmodifiers", keysym}
	default:
		return
	}

	cCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cCtx, "xdotool", args...)
	cmd.Env = append(os.Environ(),
		"DISPLAY="+g.Display,
		"XAUTHORITY="+g.XAuthority,
	)
	_ = cmd.Run()
}

func normalizeMouseButton(btn int) string {
	switch btn {
	case 2:
		return "2"
	case 3:
		return "3"
	default:
		return "1"
	}
}

// splitJPEGFrames reads an MJPEG byte stream and invokes onFrame for each SOI..EOI JPEG image.
func splitJPEGFrames(r io.Reader, onFrame func([]byte) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var buf bytes.Buffer
	inFrame := false
	var prev byte
	hasPrev := false

	for {
		b, err := br.ReadByte()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		if !inFrame {
			if hasPrev && prev == 0xFF && b == 0xD8 {
				buf.Reset()
				buf.WriteByte(0xFF)
				buf.WriteByte(0xD8)
				inFrame = true
				hasPrev = false
				continue
			}
			prev = b
			hasPrev = true
			continue
		}

		buf.WriteByte(b)
		if hasPrev && prev == 0xFF && b == 0xD9 {
			if err := onFrame(buf.Bytes()); err != nil {
				return err
			}
			inFrame = false
			hasPrev = false
			continue
		}
		prev = b
		hasPrev = true
	}
}

// isAllowedOrigin permits empty Origin (non-browser WS) or loopback HTTP origins.
func isAllowedOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// parseScreenDimensions extracts width and height from WxH or WxHxD, defaulting to 1280x720.
func parseScreenDimensions(screen string) (int, int) {
	parts := strings.Split(strings.TrimSpace(screen), "x")
	if len(parts) < 2 {
		return 1280, 720
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 1280, 720
	}
	return w, h
}

// mapJSKeyToX11 translates browser KeyboardEvent.key + modifiers to an xdotool keysym.
func mapJSKeyToX11(key string, ctrl, alt, shift, meta bool) string {
	if key == "" {
		return ""
	}
	var base string
	switch key {
	case "Control", "Shift", "Alt", "Meta":
		return ""
	case " ":
		base = "space"
	case "Enter":
		base = "Return"
	case "Backspace":
		base = "BackSpace"
	case "Tab":
		base = "Tab"
	case "Escape":
		base = "Escape"
	case "Delete":
		base = "Delete"
	case "Insert":
		base = "Insert"
	case "Home":
		base = "Home"
	case "End":
		base = "End"
	case "PageUp":
		base = "Prior"
	case "PageDown":
		base = "Next"
	case "ArrowUp":
		base = "Up"
	case "ArrowDown":
		base = "Down"
	case "ArrowLeft":
		base = "Left"
	case "ArrowRight":
		base = "Right"
	case "F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "F10", "F11", "F12":
		base = key
	default:
		if len([]rune(key)) == 1 {
			base = key
		} else {
			return ""
		}
	}

	var mods []string
	if ctrl {
		mods = append(mods, "ctrl")
	}
	if alt {
		mods = append(mods, "alt")
	}
	if meta {
		mods = append(mods, "super")
	}
	if shift && len([]rune(key)) > 1 {
		mods = append(mods, "shift")
	}
	if len(mods) == 0 {
		return base
	}
	return strings.Join(mods, "+") + "+" + base
}
