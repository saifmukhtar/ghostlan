package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/saifmukhtar/ghostlan"
	"github.com/saifmukhtar/ghostlan/internal/doctor"
	"github.com/saifmukhtar/ghostlan/internal/gui"
	"github.com/saifmukhtar/ghostlan/internal/media"
	glnet "github.com/saifmukhtar/ghostlan/internal/net"
	"github.com/saifmukhtar/ghostlan/internal/proc"
	"github.com/saifmukhtar/ghostlan/internal/serve"
	"github.com/saifmukhtar/ghostlan/internal/state"
)

// NewServer creates and configures the ghostlan MCP server with all tools.
func NewServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "ghostlan",
		Version: "0.3.0",
	}, &mcp.ServerOptions{
		Instructions: `ghostlan spins up 1..N isolated Linux virtual PCs ("ghosts") on a named virtual LAN (netns + bridge + tc netem + headless Xvfb + isolated PipeWire).

Quick Guide (no tool call needed):
1. Always run ghostlan_doctor first on a new host or when any tool fails—it checks capabilities (setcap), ip_forward, Xvfb/xauth/xdotool/import, openbox, and pipewire/pactl. If base tools are missing, tell the user which packages/setup step to run instead of retrying blindly.
2. Storage mode: Before calling ghostlan_up on a new LAN when unspecified, ask the user if they want default (/tmp/ghostlan, fast tmpfs), private=true ($XDG_RUNTIME_DIR/ghostlan, 0700 per-user), or dir="<path>" (disk-backed for multi-GB files).
3. Paths & Env: Each ghost isolates HOME, TMPDIR, XDG_CONFIG_HOME (<home_dir>/config), and XDG_DATA_HOME (<home_dir>/data). Write app configs to xdg_config_home (from ghostlan_up/status), NOT <home_dir>/.config.
4. GUI (--gui): Each ghost gets its own headless Xvfb (:99+) with xauth + auto-started openbox/fluxbox if installed. If wm_ready=false or a popup ignores keys, take ghostlan_gui_screenshot and click coordinates directly.
5. Audio (audio_null=true): Isolated per-ghost PipeWire + null sinks (ghostlan_sink, ghostlan_mic), zero host mic/speaker bleed. No virtual /dev/video* webcam exists; use OBS color_source/xshm_input or ffmpeg testsrc.
6. Logs & Waiting: Prefer ghostlan_wait_log and ghostlan_logs (supports filter + since_line) over exec sleep/grep.
7. Quirks & Cleanup: Child processes run as $USER with PR_SET_NO_NEW_PRIVS (unprivileged ping works; tcpdump inside a ghost does not—use ghostlan_capture + ghostlan_capture_inspect on the host veth, or ghostlan_status counters). Always call ghostlan_down when finished (or ghostlan clean on CLI if a previous run crashed).

Full docs are also in MCP resource ghostlan://readme.`,
	})

	s.AddResource(&mcp.Resource{
		URI:         "ghostlan://readme",
		Name:        "ghostlan-readme",
		Description: "Complete ghostlan documentation, command reference, and FAQs",
		MIMEType:    "text/markdown",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      req.Params.URI,
					MIMEType: "text/markdown",
					Text:     ghostlan.Readme,
				},
			},
		}, nil
	})

	mgr := &serveManager{}
	registerLanTools(s, mgr)
	registerProcTools(s)
	registerNetTools(s)
	registerGUITools(s, mgr)
	return s
}

// ServeStdio runs the MCP server over stdin/stdout JSON-RPC.
func ServeStdio(ctx context.Context) error {
	return NewServer().Run(ctx, &mcp.StdioTransport{})
}

// HTTPOptions configures the Streamable HTTP MCP listener.
type HTTPOptions struct {
	Addr        string
	Token       string
	AllowRemote bool
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isAllowedOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return strings.EqualFold(h, "localhost") || h == "127.0.0.1" || h == "::1"
}

func httpSecurityMiddleware(token string, next http.Handler) http.Handler {
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAllowedOrigin(r.Header.Get("Origin")) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		auth := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(auth, expected) != 1 {
			http.Error(w, "unauthorized: missing or invalid bearer token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ServeHTTP runs the MCP server over Streamable HTTP with loopback enforcement,
// Origin validation, and Bearer token authentication.
func ServeHTTP(ctx context.Context, opts HTTPOptions) error {
	if !opts.AllowRemote && !isLoopbackAddr(opts.Addr) {
		return fmt.Errorf("refusing non-loopback --http address %q without --allow-remote", opts.Addr)
	}
	token := opts.Token
	if token == "" {
		token = os.Getenv("GHOSTLAN_MCP_TOKEN")
	}
	if token == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return fmt.Errorf("generate auth token: %w", err)
		}
		token = hex.EncodeToString(buf)
		fmt.Fprintf(os.Stderr, "ghostlan MCP HTTP bearer token: %s\n", token)
	}

	srv := NewServer()
	handler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, nil)

	mux := http.NewServeMux()
	mux.Handle("/mcp", httpSecurityMiddleware(token, handler))
	mux.Handle("/", httpSecurityMiddleware(token, handler))

	httpSrv := &http.Server{
		Addr:              opts.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "ghostlan MCP HTTP server listening on http://%s/mcp\n", opts.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}

// --- LAN Tools ---

type lsIn struct{}
type lsOut struct {
	LANs []*state.LanState `json:"lans"`
}

type upIn struct {
	LAN       string   `json:"lan" jsonschema:"Name of the virtual LAN (e.g. openavx-test)"`
	Ghosts    []string `json:"ghosts,omitempty" jsonschema:"Optional custom ghost names (e.g. ['tx','rx'])"`
	Count     int      `json:"count,omitempty" jsonschema:"Number of ghosts to create if ghosts is omitted (defaults to 2)"`
	NAT       bool     `json:"nat,omitempty" jsonschema:"Enable NAT internet access and DNS"`
	GUI       bool     `json:"gui,omitempty" jsonschema:"Start an isolated Xvfb virtual display per ghost"`
	AudioNull bool     `json:"audio_null,omitempty" jsonschema:"Start an isolated per-ghost PipeWire + null audio sink (no host audio bleed)"`
	Private   bool     `json:"private,omitempty" jsonschema:"Store ghost dirs under $XDG_RUNTIME_DIR/ghostlan (0700) for per-user isolation on shared hosts"`
	Dir       string   `json:"dir,omitempty" jsonschema:"Custom base directory for ghost dirs (e.g. disk path for large test files)"`
	Screen    string   `json:"screen,omitempty" jsonschema:"Virtual display resolution (default 1280x720x24)"`
	LossPct   float64  `json:"loss_pct,omitempty" jsonschema:"Default packet loss % for all ghosts"`
	DelayMs   uint32   `json:"delay_ms,omitempty" jsonschema:"Default latency in ms for all ghosts"`
	JitterMs  uint32   `json:"jitter_ms,omitempty" jsonschema:"Default jitter in ms for all ghosts"`
	RateKbps  uint64   `json:"rate_kbps,omitempty" jsonschema:"Default bandwidth cap in kbps for all ghosts"`
}

type lanIn struct {
	LAN string `json:"lan" jsonschema:"Name of the virtual LAN"`
}

type statusGhost struct {
	*state.Ghost
	Stats *glnet.IfaceStats `json:"stats,omitempty"`
}

type statusOut struct {
	Name      string                  `json:"name"`
	Bridge    string                  `json:"bridge"`
	Subnet    string                  `json:"subnet"`
	GatewayIP string                  `json:"gateway_ip"`
	NAT       bool                    `json:"nat"`
	GUI       bool                    `json:"gui"`
	Ghosts    map[string]*statusGhost `json:"ghosts"`
}

type msgOut struct {
	Message string `json:"message"`
}

func registerLanTools(s *mcp.Server, mgr *serveManager) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_doctor",
		Description: "Check host capabilities, kernel forwarding, and optional GUI/audio tools readiness",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ lsIn) (*mcp.CallToolResult, doctor.Report, error) {
		return nil, doctor.Run(), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_ls",
		Description: "List all active virtual LANs and their ghosts",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ lsIn) (*mcp.CallToolResult, lsOut, error) {
		lans, err := state.List()
		if err != nil {
			return nil, lsOut{}, err
		}
		sort.Slice(lans, func(i, j int) bool { return lans[i].Name < lans[j].Name })
		if lans == nil {
			lans = []*state.LanState{}
		}
		return nil, lsOut{LANs: lans}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_up",
		Description: "Create a named virtual LAN with 1..N isolated ghosts, optional --nat, --gui (Xvfb), and default netem",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in upIn) (*mcp.CallToolResult, *state.LanState, error) {
		names := in.Ghosts
		if len(names) == 0 {
			n := in.Count
			if n <= 0 {
				n = 2
			}
			for i := 0; i < n; i++ {
				names = append(names, fmt.Sprintf("ghost%d", i+1))
			}
		}
		var defNetem *state.NetemConfig
		if in.LossPct > 0 || in.DelayMs > 0 || in.JitterMs > 0 || in.RateKbps > 0 {
			defNetem = &state.NetemConfig{
				LossPct:  in.LossPct,
				DelayMs:  in.DelayMs,
				JitterMs: in.JitterMs,
				RateKbps: in.RateKbps,
			}
		}
		var st *state.LanState
		err := state.WithLock(in.LAN, func() error {
			var upErr error
			st, upErr = glnet.Up(glnet.UpOptions{
				LanName:      in.LAN,
				GhostNames:   names,
				NAT:          in.NAT,
				GUI:          in.GUI,
				AudioNull:    in.AudioNull,
				Private:      in.Private,
				Dir:          in.Dir,
				Screen:       in.Screen,
				DefaultNetem: defNetem,
				OwnerUID:     os.Getuid(),
				OwnerGID:     os.Getgid(),
			})
			return upErr
		})
		if err != nil {
			return nil, nil, err
		}
		return nil, st, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_status",
		Description: "Get live status, IPs, displays, netem rules, interface counters, and process states for a LAN",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in lanIn) (*mcp.CallToolResult, statusOut, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, statusOut{}, err
		}
		out := statusOut{
			Name:      st.Name,
			Bridge:    st.Bridge,
			Subnet:    st.Subnet,
			GatewayIP: st.GatewayIP,
			NAT:       st.NAT,
			GUI:       st.GUI,
			Ghosts:    make(map[string]*statusGhost, len(st.Ghosts)),
		}
		for name, g := range st.Ghosts {
			for _, p := range g.Procs {
				if p.Status == "running" && !proc.IsAlive(p.PID) {
					p.Status = "exited"
				}
			}
			sg := &statusGhost{Ghost: g}
			if stats, err := glnet.GhostStats(g); err == nil {
				sg.Stats = stats
			}
			out.Ghosts[name] = sg
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_down",
		Description: "Stop all processes and displays and tear down a virtual LAN",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in lanIn) (*mcp.CallToolResult, msgOut, error) {
		var lanNameOut string
		err := state.WithLock(in.LAN, func() error {
			st, err := state.Load(in.LAN)
			if err != nil {
				return err
			}
			lanNameOut = st.Name
			proc.StopAll(st)
			return glnet.Down(st)
		})
		if err != nil {
			return nil, msgOut{}, err
		}
		mgr.stopIfLan(lanNameOut)
		return nil, msgOut{Message: fmt.Sprintf("ghostlan %q torn down", lanNameOut)}, nil
	})
}

// --- Process Tools ---

type execIn struct {
	LAN        string            `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost      string            `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Command    []string          `json:"command" jsonschema:"Command and arguments to execute"`
	Env        map[string]string `json:"env,omitempty" jsonschema:"Optional environment variable overrides"`
	TimeoutSec int               `json:"timeout_sec,omitempty" jsonschema:"Timeout in seconds (default 30)"`
}

type startIn struct {
	LAN     string            `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost   string            `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Command []string          `json:"command" jsonschema:"Command and arguments to run in background"`
	Env     map[string]string `json:"env,omitempty" jsonschema:"Optional environment variable overrides"`
}

type stopIn struct {
	LAN    string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost  string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	ProcID string `json:"proc_id" jsonschema:"Process ID (e.g. proc-1)"`
}

type logsIn struct {
	LAN       string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost     string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	ProcID    string `json:"proc_id,omitempty" jsonschema:"Process ID (optional if ghost has one process)"`
	Tail      int    `json:"tail,omitempty" jsonschema:"Trailing lines to read (default 100, -1 or 0 for all when filtering)"`
	SinceLine int    `json:"since_line,omitempty" jsonschema:"Skip the first N lines (1-based offset)"`
	Filter    string `json:"filter,omitempty" jsonschema:"Case-insensitive regex or substring filter"`
}

type waitLogIn struct {
	LAN        string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost      string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Pattern    string `json:"pattern" jsonschema:"Case-insensitive regex or substring to wait for"`
	ProcID     string `json:"proc_id,omitempty" jsonschema:"Process ID (optional if ghost has one process)"`
	SinceLine  int    `json:"since_line,omitempty" jsonschema:"Only match lines after this 1-based line number"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Timeout in seconds (default 10)"`
}

func registerProcTools(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_exec",
		Description: "Run a one-shot command inside a ghost and capture stdout, stderr, and exit_code",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in execIn) (*mcp.CallToolResult, proc.ExecResult, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, proc.ExecResult{}, err
		}
		timeout := 30 * time.Second
		if in.TimeoutSec > 0 {
			timeout = time.Duration(in.TimeoutSec) * time.Second
		}
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		res, err := proc.ExecCaptureWithEnv(runCtx, st, in.Ghost, in.Command, in.Env)
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_start",
		Description: "Start a detached background process inside a ghost",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in startIn) (*mcp.CallToolResult, *state.Proc, error) {
		var p *state.Proc
		err := state.WithLock(in.LAN, func() error {
			st, err := state.Load(in.LAN)
			if err != nil {
				return err
			}
			p, err = proc.StartWithEnv(st, in.Ghost, in.Command, in.Env)
			return err
		})
		return nil, p, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_stop",
		Description: "Stop a background process inside a ghost",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in stopIn) (*mcp.CallToolResult, msgOut, error) {
		err := state.WithLock(in.LAN, func() error {
			st, err := state.Load(in.LAN)
			if err != nil {
				return err
			}
			return proc.Stop(st, in.Ghost, in.ProcID)
		})
		if err != nil {
			return nil, msgOut{}, err
		}
		return nil, msgOut{Message: fmt.Sprintf("stopped %s in %s/%s", in.ProcID, in.LAN, in.Ghost)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_logs",
		Description: "Read stdout/stderr log lines from a background process in a ghost (supports tail, since_line, and regex/substring filter)",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in logsIn) (*mcp.CallToolResult, proc.LogResult, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, proc.LogResult{}, err
		}
		tail := in.Tail
		if tail == 0 && in.Filter == "" && in.SinceLine == 0 {
			tail = 100
		}
		res, err := proc.ReadLogsFiltered(st, in.Ghost, in.ProcID, tail, in.SinceLine, in.Filter)
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_wait_log",
		Description: "Poll a ghost's background process log until a line matches pattern or timeout expires",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in waitLogIn) (*mcp.CallToolResult, proc.WaitLogResult, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, proc.WaitLogResult{}, err
		}
		timeout := 10 * time.Second
		if in.TimeoutSec > 0 {
			timeout = time.Duration(in.TimeoutSec) * time.Second
		}
		res, err := proc.WaitLog(ctx, st, in.Ghost, in.ProcID, in.Pattern, in.SinceLine, timeout)
		return nil, res, err
	})
}

// --- Network Fault Tools ---

type netemSetIn struct {
	LAN          string  `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost        string  `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	LossPct      float64 `json:"loss_pct,omitempty" jsonschema:"Packet loss percentage (0-100)"`
	DelayMs      uint32  `json:"delay_ms,omitempty" jsonschema:"Added latency in ms"`
	JitterMs     uint32  `json:"jitter_ms,omitempty" jsonschema:"Latency jitter in ms"`
	CorruptPct   float64 `json:"corrupt_pct,omitempty" jsonschema:"Packet corruption percentage (0-100)"`
	DuplicatePct float64 `json:"duplicate_pct,omitempty" jsonschema:"Packet duplication percentage (0-100)"`
	RateKbps     uint64  `json:"rate_kbps,omitempty" jsonschema:"Bandwidth cap in kbps (0 = unlimited)"`
}

type ghostIn struct {
	LAN   string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
}

type linkIn struct {
	LAN   string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Up    bool   `json:"up" jsonschema:"true to bring link up, false to bring link down"`
}

func registerNetTools(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_netem_set",
		Description: "Apply live tc netem packet loss, delay, jitter, corruption, duplication, or bandwidth cap to a ghost",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in netemSetIn) (*mcp.CallToolResult, msgOut, error) {
		cfg := state.NetemConfig{
			LossPct:      in.LossPct,
			DelayMs:      in.DelayMs,
			JitterMs:     in.JitterMs,
			CorruptPct:   in.CorruptPct,
			DuplicatePct: in.DuplicatePct,
			RateKbps:     in.RateKbps,
		}
		err := state.WithLock(in.LAN, func() error {
			st, err := state.Load(in.LAN)
			if err != nil {
				return err
			}
			return glnet.SetNetem(st, in.Ghost, cfg)
		})
		if err != nil {
			return nil, msgOut{}, err
		}
		return nil, msgOut{Message: fmt.Sprintf("netem applied to %s/%s", in.LAN, in.Ghost)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_netem_clear",
		Description: "Clear active netem impairments from a ghost",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in ghostIn) (*mcp.CallToolResult, msgOut, error) {
		err := state.WithLock(in.LAN, func() error {
			st, err := state.Load(in.LAN)
			if err != nil {
				return err
			}
			return glnet.ClearNetem(st, in.Ghost)
		})
		if err != nil {
			return nil, msgOut{}, err
		}
		return nil, msgOut{Message: fmt.Sprintf("netem cleared on %s/%s", in.LAN, in.Ghost)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_link",
		Description: "Simulate Ethernet cable plug/unplug (link up/down) on a ghost",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in linkIn) (*mcp.CallToolResult, msgOut, error) {
		err := state.WithLock(in.LAN, func() error {
			st, err := state.Load(in.LAN)
			if err != nil {
				return err
			}
			return glnet.SetLink(st, in.Ghost, in.Up)
		})
		if err != nil {
			return nil, msgOut{}, err
		}
		stateStr := "down"
		if in.Up {
			stateStr = "up"
		}
		return nil, msgOut{Message: fmt.Sprintf("link %s on %s/%s", stateStr, in.LAN, in.Ghost)}, nil
	})

	type captureIn struct {
		LAN         string `json:"lan" jsonschema:"Name of the virtual LAN"`
		Ghost       string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
		DurationSec int    `json:"duration_sec,omitempty" jsonschema:"Capture duration in seconds (default 5)"`
		MaxPackets  int    `json:"max_packets,omitempty" jsonschema:"Max packets to capture (default 2000)"`
		OutPath     string `json:"out_path,omitempty" jsonschema:"Optional output .pcap file path"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_capture",
		Description: "Capture live packets on a ghost's host-side veth into a .pcap file (requires CAP_NET_RAW)",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in captureIn) (*mcp.CallToolResult, glnet.CaptureResult, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, glnet.CaptureResult{}, err
		}
		res, err := glnet.CaptureGhost(st, in.Ghost, in.OutPath, in.DurationSec, in.MaxPackets)
		return nil, res, err
	})

	type inspectIn struct {
		PcapPath string `json:"pcap_path" jsonschema:"Path to saved .pcap file"`
		Filter   string `json:"filter,omitempty" jsonschema:"Optional tcpdump BPF filter (e.g. 'udp port 7960')"`
		Limit    int    `json:"limit,omitempty" jsonschema:"Max decoded packet lines to return (default 50)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_capture_inspect",
		Description: "Summarize a saved .pcap file (packet/byte/TCP/UDP/ICMP counts + decoded lines via tcpdump -r)",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in inspectIn) (*mcp.CallToolResult, glnet.InspectResult, error) {
		res, err := glnet.InspectPcap(in.PcapPath, in.Filter, in.Limit)
		return nil, res, err
	})
}

// --- GUI Tools ---

type windowsOut struct {
	Windows []gui.WindowInfo `json:"windows"`
}

type waitWindowIn struct {
	LAN        string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost      string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Title      string `json:"title" jsonschema:"Window title substring to wait for"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Timeout in seconds (default 10)"`
}

type screenshotIn struct {
	LAN     string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost   string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Window  string `json:"window,omitempty" jsonschema:"Optional window ID or title substring"`
	OutPath string `json:"out_path,omitempty" jsonschema:"Optional output PNG file path"`
}

type clickIn struct {
	LAN    string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost  string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	X      int    `json:"x" jsonschema:"X coordinate"`
	Y      int    `json:"y" jsonschema:"Y coordinate"`
	Button int    `json:"button,omitempty" jsonschema:"Mouse button (1=left, 2=middle, 3=right)"`
	Double bool   `json:"double,omitempty" jsonschema:"Double-click if true"`
	Window string `json:"window,omitempty" jsonschema:"Optional window ID or title (coordinates become window-relative)"`
}

type typeIn struct {
	LAN    string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost  string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Text   string `json:"text" jsonschema:"Text to type"`
	Window string `json:"window,omitempty" jsonschema:"Optional window ID or title to focus first"`
}

type keyIn struct {
	LAN    string `json:"lan" jsonschema:"Name of the virtual LAN"`
	Ghost  string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
	Key    string `json:"key" jsonschema:"Key or combo (e.g. Return, ctrl+s, Escape)"`
	Window string `json:"window,omitempty" jsonschema:"Optional window ID or title to focus first"`
}

func registerGUITools(s *mcp.Server, mgr *serveManager) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_windows",
		Description: "List visible X11 windows inside a ghost's virtual display",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in ghostIn) (*mcp.CallToolResult, windowsOut, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, windowsOut{}, err
		}
		wins, err := gui.Windows(st, in.Ghost)
		if err != nil {
			return nil, windowsOut{}, err
		}
		return nil, windowsOut{Windows: wins}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_wait_window",
		Description: "Wait until a visible window matching title appears in a ghost's virtual display",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in waitWindowIn) (*mcp.CallToolResult, *gui.WindowInfo, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, nil, err
		}
		timeout := 10 * time.Second
		if in.TimeoutSec > 0 {
			timeout = time.Duration(in.TimeoutSec) * time.Second
		}
		win, err := gui.WaitWindow(st, in.Ghost, in.Title, timeout)
		return nil, win, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_screenshot",
		Description: "Capture a PNG screenshot of a ghost's virtual display (or specific window) and return it as an image",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in screenshotIn) (*mcp.CallToolResult, any, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, nil, err
		}
		savedPath, err := gui.Screenshot(st, in.Ghost, in.OutPath, in.Window)
		if err != nil {
			return nil, nil, err
		}
		imgBytes, err := os.ReadFile(savedPath)
		if err != nil {
			return nil, nil, fmt.Errorf("read screenshot %s: %w", savedPath, err)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.ImageContent{
					Data:     imgBytes,
					MIMEType: "image/png",
				},
				&mcp.TextContent{
					Text: savedPath,
				},
			},
		}, nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_click",
		Description: "Click at coordinates inside a ghost's virtual display",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in clickIn) (*mcp.CallToolResult, msgOut, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, msgOut{}, err
		}
		if err := gui.Click(st, in.Ghost, in.X, in.Y, in.Button, in.Double, in.Window); err != nil {
			return nil, msgOut{}, err
		}
		return nil, msgOut{Message: fmt.Sprintf("clicked (%d,%d) in %s/%s", in.X, in.Y, in.LAN, in.Ghost)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_type",
		Description: "Type text into a ghost's virtual display",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in typeIn) (*mcp.CallToolResult, msgOut, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, msgOut{}, err
		}
		if err := gui.Type(st, in.Ghost, in.Text, in.Window); err != nil {
			return nil, msgOut{}, err
		}
		return nil, msgOut{Message: fmt.Sprintf("typed text in %s/%s", in.LAN, in.Ghost)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_key",
		Description: "Send a key or key combo (e.g. Return, ctrl+s, Escape) to a ghost's virtual display",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in keyIn) (*mcp.CallToolResult, msgOut, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, msgOut{}, err
		}
		if err := gui.Key(st, in.Ghost, in.Key, in.Window); err != nil {
			return nil, msgOut{}, err
		}
		return nil, msgOut{Message: fmt.Sprintf("sent key %q in %s/%s", in.Key, in.LAN, in.Ghost)}, nil
	})

	type recordIn struct {
		LAN         string `json:"lan" jsonschema:"Name of the virtual LAN"`
		Ghost       string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
		DurationSec int    `json:"duration_sec,omitempty" jsonschema:"Recording duration in seconds (default 3)"`
		OutPath     string `json:"out_path,omitempty" jsonschema:"Optional output MP4 path"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_record",
		Description: "Record a short MP4 video clip (and audio if audio_null=true) of a ghost's virtual display",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in recordIn) (*mcp.CallToolResult, gui.RecordResult, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, gui.RecordResult{}, err
		}
		res, err := gui.RecordScreen(st, in.Ghost, in.OutPath, in.DurationSec)
		return nil, res, err
	})

	type motionIn struct {
		LAN        string `json:"lan" jsonschema:"Name of the virtual LAN"`
		Ghost      string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
		IntervalMs int    `json:"interval_ms,omitempty" jsonschema:"Interval between compared frames in ms (default 500)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_gui_motion",
		Description: "Compare two spaced frames on a ghost's virtual display to verify video motion vs frozen screen",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in motionIn) (*mcp.CallToolResult, gui.MotionResult, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, gui.MotionResult{}, err
		}
		res, err := gui.CheckMotion(st, in.Ghost, in.IntervalMs)
		return nil, res, err
	})

	type audioCheckIn struct {
		LAN         string `json:"lan" jsonschema:"Name of the virtual LAN"`
		Ghost       string `json:"ghost" jsonschema:"Ghost name inside the LAN"`
		DurationSec int    `json:"duration_sec,omitempty" jsonschema:"Sample duration in seconds (default 2)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_audio_check",
		Description: "Sample ghostlan_sink.monitor via ffmpeg volumedetect to measure dB levels and detect silence",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in audioCheckIn) (*mcp.CallToolResult, media.AudioCheckResult, error) {
		st, err := state.Load(in.LAN)
		if err != nil {
			return nil, media.AudioCheckResult{}, err
		}
		res, err := media.CheckAudio(st, in.Ghost, in.DurationSec)
		return nil, res, err
	})

	type serveIn struct {
		Action string `json:"action" jsonschema:"Action to perform: start, stop, or status"`
		LAN    string `json:"lan,omitempty" jsonschema:"Name of the virtual LAN (required for start)"`
		Ghost  string `json:"ghost,omitempty" jsonschema:"Optional ghost name (omit to serve all GUI ghosts)"`
		Port   int    `json:"port,omitempty" jsonschema:"Localhost TCP port to bind (default 7332)"`
		FPS    int    `json:"fps,omitempty" jsonschema:"Target capture framerate 1..60 (default 30)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "ghostlan_serve",
		Description: "Start, stop, or inspect the localhost web viewer (video, audio, mouse/keyboard) for one or all GUI ghosts",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in serveIn) (*mcp.CallToolResult, serveOut, error) {
		switch strings.ToLower(strings.TrimSpace(in.Action)) {
		case "status":
			return nil, mgr.status(), nil
		case "stop":
			return nil, mgr.stop(), nil
		case "start":
			if strings.TrimSpace(in.LAN) == "" {
				return nil, serveOut{}, fmt.Errorf("lan is required for action=start")
			}
			out, err := mgr.start(in.LAN, in.Ghost, in.Port, in.FPS)
			return nil, out, err
		default:
			return nil, serveOut{}, fmt.Errorf("invalid action %q (expected start, stop, or status)", in.Action)
		}
	})
}

type serveOut struct {
	Running bool   `json:"running"`
	LAN     string `json:"lan,omitempty"`
	Ghost   string `json:"ghost,omitempty"`
	URL     string `json:"url,omitempty"`
	FPS     int    `json:"fps,omitempty"`
	Message string `json:"message,omitempty"`
}

type serveManager struct {
	mu     sync.Mutex
	lan    string
	ghost  string
	url    string
	fps    int
	cancel context.CancelFunc
	done   chan struct{}
}

func (m *serveManager) status() serveOut {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel == nil {
		return serveOut{Running: false, Message: "viewer is not running"}
	}
	return serveOut{
		Running: true,
		LAN:     m.lan,
		Ghost:   m.ghost,
		URL:     m.url,
		FPS:     m.fps,
	}
}

func (m *serveManager) stopLocked() {
	if m.cancel != nil {
		m.cancel()
		done := m.done
		m.cancel = nil
		m.done = nil
		m.lan = ""
		m.ghost = ""
		m.url = ""
		m.fps = 0
		if done != nil {
			<-done
		}
	}
}

func (m *serveManager) stop() serveOut {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	return serveOut{Running: false, Message: "viewer stopped"}
}

func (m *serveManager) stopIfLan(lan string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil && m.lan == lan {
		m.stopLocked()
	}
}

func (m *serveManager) start(lan, ghost string, port, fps int) (serveOut, error) {
	st, err := state.Load(lan)
	if err != nil {
		return serveOut{}, err
	}
	srv, err := serve.New(st, serve.Options{
		LanName:   lan,
		GhostName: ghost,
		Port:      port,
		FPS:       fps,
	})
	if err != nil {
		return serveOut{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()

	ln, err := net.Listen("tcp", srv.ListenAddr())
	if err != nil {
		return serveOut{}, fmt.Errorf("listen %s: %w", srv.ListenAddr(), err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, ln)
	}()

	effectiveFPS := fps
	if effectiveFPS <= 0 {
		effectiveFPS = serve.DefaultFPS
	}
	if effectiveFPS > 60 {
		effectiveFPS = 60
	}

	m.lan = lan
	m.ghost = ghost
	m.url = "http://" + srv.ListenAddr()
	m.fps = effectiveFPS
	m.cancel = cancel
	m.done = done

	return serveOut{
		Running: true,
		LAN:     m.lan,
		Ghost:   m.ghost,
		URL:     m.url,
		FPS:     m.fps,
		Message: "viewer started",
	}, nil
}
