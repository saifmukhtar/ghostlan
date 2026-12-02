package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/saifmukhtar/ghostlan"
	"github.com/saifmukhtar/ghostlan/internal/doctor"
	"github.com/saifmukhtar/ghostlan/internal/gui"
	mcpserver "github.com/saifmukhtar/ghostlan/internal/mcp"
	"github.com/saifmukhtar/ghostlan/internal/media"
	glnet "github.com/saifmukhtar/ghostlan/internal/net"
	"github.com/saifmukhtar/ghostlan/internal/proc"
	"github.com/saifmukhtar/ghostlan/internal/serve"
	"github.com/saifmukhtar/ghostlan/internal/state"
	"github.com/spf13/cobra"
)

var lanName string

func main() {
	rootCmd := &cobra.Command{
		Use:   "ghostlan",
		Short: "Spin up 1..N isolated virtual PCs on a named Linux virtual LAN",
	}
	rootCmd.PersistentFlags().StringVar(&lanName, "lan", "", "optional LAN name override (alternative to positional <lan>)")

	rootCmd.AddCommand(
		upCmd(),
		downCmd(),
		cleanCmd(),
		lsCmd(),
		statusCmd(),
		execCmd(),
		startCmd(),
		stopCmd(),
		logsCmd(),
		waitLogCmd(),
		netemCmd(),
		linkCmd(),
		captureCmd(),
		guiCmd(),
		audioCmd(),
		serveCmd(),
		mcpCmd(),
		doctorCmd(),
		docsCmd(),
		setupCmd(),
		enterCmd(),
	)

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func hasEffectiveCaps(caps ...uint) bool {
	if os.Geteuid() == 0 {
		return true
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			hexStr := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
			mask, err := strconv.ParseUint(hexStr, 16, 64)
			if err != nil {
				return false
			}
			for _, c := range caps {
				if mask&(1<<c) == 0 {
					return false
				}
			}
			return true
		}
	}
	return false
}

func requirePrivileges() error {
	// CAP_NET_ADMIN = 12, CAP_SYS_ADMIN = 21
	if !hasEffectiveCaps(12, 21) {
		return fmt.Errorf("insufficient privileges: run `sudo setcap cap_net_admin,cap_sys_admin,cap_dac_override+ep %s` once (or use sudo)", os.Args[0])
	}
	return nil
}

func enterCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "_enter <netns> <resolvPath> -- <cmd...>",
		Hidden: true,
		Args:   cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			return proc.EnterAndExec(args[0], args[1], args[2:])
		},
	}
}

func detectOwner() (int, int) {
	uid := os.Getuid()
	gid := os.Getgid()
	if s := os.Getenv("SUDO_UID"); s != "" {
		if v, err := strconv.Atoi(s); err == nil {
			uid = v
		}
	}
	if s := os.Getenv("SUDO_GID"); s != "" {
		if v, err := strconv.Atoi(s); err == nil {
			gid = v
		}
	}
	return uid, gid
}

// resolveLan resolves <lan> from --lan flag or first positional arg.
func resolveLan(cmd *cobra.Command, args []string) (string, error) {
	if cmd.Flags().Changed("lan") && lanName != "" {
		return lanName, nil
	}
	if len(args) >= 1 {
		return args[0], nil
	}
	return "", fmt.Errorf("LAN name is required (e.g. `ghostlan status net-test`)")
}

// resolveTarget parses either `<lan>/<ghost> [rest...]` or `<lan> <ghost> [rest...]`
// (or `<ghost> [rest...]` if --lan was explicitly passed).
func resolveTarget(cmd *cobra.Command, args []string) (lan, ghost string, rest []string, err error) {
	if len(args) == 0 {
		return "", "", nil, fmt.Errorf("target required: specify `<lan> <ghost>` or `<lan>/<ghost>`")
	}
	if cmd.Flags().Changed("lan") && lanName != "" {
		return lanName, args[0], args[1:], nil
	}
	if l, g, ok := strings.Cut(args[0], "/"); ok {
		if l == "" || g == "" {
			return "", "", nil, fmt.Errorf("invalid target %q: expected `<lan>/<ghost>`", args[0])
		}
		return l, g, args[1:], nil
	}
	if len(args) < 2 {
		return "", "", nil, fmt.Errorf("target required: specify `<lan> <ghost>` or `<lan>/<ghost>`")
	}
	return args[0], args[1], args[2:], nil
}

func resolveGhostNames(args []string) ([]string, error) {
	if len(args) == 0 {
		return []string{"ghost1", "ghost2"}, nil
	}
	if len(args) == 1 {
		if n, err := strconv.Atoi(args[0]); err == nil {
			if n < 1 || n > 240 {
				return nil, fmt.Errorf("ghost count must be between 1 and 240")
			}
			names := make([]string, n)
			for i := 0; i < n; i++ {
				names[i] = fmt.Sprintf("ghost%d", i+1)
			}
			return names, nil
		}
	}
	return args, nil
}

func hasAnyNetem(cfg state.NetemConfig) bool {
	return cfg.LossPct > 0 || cfg.DelayMs > 0 || cfg.JitterMs > 0 ||
		cfg.CorruptPct > 0 || cfg.DuplicatePct > 0 || cfg.RateKbps > 0
}

func upCmd() *cobra.Command {
	var nat bool
	var guiEnabled bool
	var audioNull bool
	var private bool
	var dirPath string
	var screen string
	var uplink string
	var defNetem state.NetemConfig

	cmd := &cobra.Command{
		Use:   "up <lan> [count | ghost1 ghost2 ...]",
		Short: "Create a named virtual LAN and ghosts (defaults to 2: ghost1, ghost2)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}

			var targetLan string
			var ghostArgs []string
			if cmd.Flags().Changed("lan") && lanName != "" {
				targetLan = lanName
				ghostArgs = args
			} else {
				if len(args) == 0 {
					return fmt.Errorf("LAN name is required (e.g. `ghostlan up net-test 3`)")
				}
				if _, err := strconv.Atoi(args[0]); err == nil {
					return fmt.Errorf("specify a LAN name before count (e.g. `ghostlan up net-test %s`)", args[0])
				}
				targetLan = args[0]
				ghostArgs = args[1:]
			}

			names, err := resolveGhostNames(ghostArgs)
			if err != nil {
				return err
			}

			var defaultNetem *state.NetemConfig
			if hasAnyNetem(defNetem) {
				cfgCopy := defNetem
				defaultNetem = &cfgCopy
			}

			uid, gid := detectOwner()
			s, err := glnet.Up(glnet.UpOptions{
				LanName:      targetLan,
				GhostNames:   names,
				NAT:          nat,
				GUI:          guiEnabled,
				AudioNull:    audioNull,
				Private:      private,
				Dir:          dirPath,
				Screen:       screen,
				DefaultNetem: defaultNetem,
				UplinkIface:  uplink,
				OwnerUID:     uid,
				OwnerGID:     gid,
			})
			if err != nil {
				return err
			}
			fmt.Printf("ghostlan %q up (bridge=%s, subnet=%s, nat=%v, gui=%v, audio_null=%v)\n",
				s.Name, s.Bridge, s.Subnet, s.NAT, s.GUI, s.AudioNull)
			for _, name := range names {
				g := s.Ghosts[name]
				if g.Display != "" {
					fmt.Printf("  %s/%-10s ip=%-15s display=%-5s home=%s\n", s.Name, g.Name, g.IP, g.Display, g.HomeDir)
				} else {
					fmt.Printf("  %s/%-10s ip=%-15s home=%s\n", s.Name, g.Name, g.IP, g.HomeDir)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&nat, "nat", false, "enable NAT internet access and DNS for all ghosts in this LAN")
	cmd.Flags().BoolVar(&guiEnabled, "gui", false, "start an isolated Xvfb virtual display per ghost")
	cmd.Flags().BoolVar(&audioNull, "audio-null", false, "start an isolated PipeWire + null audio sink per ghost (no host mic/speaker bleed)")
	cmd.Flags().BoolVar(&private, "private", false, "store ghost dirs under $XDG_RUNTIME_DIR/ghostlan (0700) for per-user isolation")
	cmd.Flags().StringVar(&dirPath, "dir", "", "custom base directory for ghost dirs (e.g. disk path for multi-GB test files)")
	cmd.Flags().StringVar(&screen, "screen", gui.DefaultScreen, "virtual display resolution (e.g. 1280x720 or 1920x1080x24)")
	cmd.Flags().StringVar(&uplink, "uplink", "", "explicit uplink interface for --nat (auto-detected if omitted)")
	cmd.Flags().Float64Var(&defNetem.LossPct, "loss", 0, "default packet loss % applied to all ghosts")
	cmd.Flags().Uint32Var(&defNetem.DelayMs, "delay", 0, "default latency in ms applied to all ghosts")
	cmd.Flags().Uint32Var(&defNetem.JitterMs, "jitter", 0, "default jitter in ms applied to all ghosts")
	cmd.Flags().Float64Var(&defNetem.CorruptPct, "corrupt", 0, "default packet corruption % applied to all ghosts")
	cmd.Flags().Float64Var(&defNetem.DuplicatePct, "duplicate", 0, "default packet duplication % applied to all ghosts")
	cmd.Flags().Uint64Var(&defNetem.RateKbps, "rate", 0, "default bandwidth cap in kbps applied to all ghosts")
	return cmd
}

func downCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "down <lan>",
		Short: "Stop all processes and tear down a virtual LAN",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, err := resolveLan(cmd, args)
			if err != nil {
				return err
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			proc.StopAll(s)
			if err := glnet.Down(s); err != nil {
				return err
			}
			fmt.Printf("ghostlan %q torn down\n", s.Name)
			return nil
		},
	}
}

type statusGhost struct {
	*state.Ghost
	Stats *glnet.IfaceStats `json:"stats,omitempty"`
}

type statusOutput struct {
	Name      string                  `json:"name"`
	Bridge    string                  `json:"bridge"`
	Subnet    string                  `json:"subnet"`
	GatewayIP string                  `json:"gateway_ip"`
	NAT       bool                    `json:"nat"`
	GUI       bool                    `json:"gui"`
	Ghosts    map[string]*statusGhost `json:"ghosts"`
}

func statusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status <lan>",
		Short: "Show virtual LAN, ghost interfaces, displays, netem rules, and processes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, err := resolveLan(cmd, args)
			if err != nil {
				return err
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}

			out := statusOutput{
				Name:      s.Name,
				Bridge:    s.Bridge,
				Subnet:    s.Subnet,
				GatewayIP: s.GatewayIP,
				NAT:       s.NAT,
				GUI:       s.GUI,
				Ghosts:    make(map[string]*statusGhost, len(s.Ghosts)),
			}

			names := make([]string, 0, len(s.Ghosts))
			for name := range s.Ghosts {
				names = append(names, name)
			}
			sort.Strings(names)

			for _, name := range names {
				g := s.Ghosts[name]
				for _, p := range g.Procs {
					if p.Status == "running" && !proc.IsAlive(p.PID) {
						p.Status = "exited"
					}
				}
				sg := &statusGhost{Ghost: g}
				if hasEffectiveCaps(12, 21) {
					if st, err := glnet.GhostStats(g); err == nil {
						sg.Stats = st
					}
				}
				out.Ghosts[name] = sg
			}

			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}

			fmt.Printf("LAN: %s  Bridge: %s  Subnet: %s  NAT: %v  GUI: %v\n\n", out.Name, out.Bridge, out.Subnet, out.NAT, out.GUI)
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "TARGET\tIP\tDISPLAY\tLINK\tNETEM\tPROCS")
			for _, name := range names {
				g := s.Ghosts[name]
				linkStr := "down"
				if g.LinkUp {
					linkStr = "up"
				}
				dispStr := "-"
				if g.Display != "" {
					dispStr = g.Display
				}
				netemStr := "clean"
				if g.Netem != nil {
					netemStr = fmt.Sprintf("loss=%.1f%% delay=%dms jitter=%dms rate=%dkbps",
						g.Netem.LossPct, g.Netem.DelayMs, g.Netem.JitterMs, g.Netem.RateKbps)
				}
				running := 0
				for _, p := range g.Procs {
					if p.Status == "running" {
						running++
					}
				}
				fmt.Fprintf(w, "%s/%s\t%s\t%s\t%s\t%s\t%d running (%d total)\n",
					s.Name, g.Name, g.IP, dispStr, linkStr, netemStr, running, len(g.Procs))
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output machine-readable JSON")
	return cmd
}

func execCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "exec <lan> <ghost> -- <cmd...>",
		Short: "Run a one-shot command inside a ghost (also accepts <lan>/<ghost>)",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, ghost, userCmd, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(userCmd) == 0 {
				return fmt.Errorf("command is required")
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			code, err := proc.Exec(s, ghost, userCmd)
			if err != nil {
				return err
			}
			if code != 0 {
				os.Exit(code)
			}
			return nil
		},
	}
}

func startCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "start <lan> <ghost> -- <cmd...>",
		Short: "Start a detached background process inside a ghost (also accepts <lan>/<ghost>)",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, ghost, userCmd, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(userCmd) == 0 {
				return fmt.Errorf("command is required")
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			p, err := proc.Start(s, ghost, userCmd)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(p)
			}
			fmt.Printf("started %s in %s/%s (pid=%d, log=%s)\n", p.ID, targetLan, ghost, p.PID, p.LogFile)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func stopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop <lan> <ghost> <proc-id>",
		Short: "Stop a background process inside a ghost (also accepts <lan>/<ghost>)",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) != 1 {
				return fmt.Errorf("proc-id is required (e.g. `ghostlan stop %s %s proc-1`)", targetLan, ghost)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			if err := proc.Stop(s, ghost, rest[0]); err != nil {
				return err
			}
			fmt.Printf("stopped %s in %s/%s\n", rest[0], targetLan, ghost)
			return nil
		},
	}
}

func logsCmd() *cobra.Command {
	var procID string
	var tail int
	var sinceLine int
	var filter string
	cmd := &cobra.Command{
		Use:   "logs <lan> <ghost>",
		Short: "Read stdout/stderr logs of a background process (also accepts <lan>/<ghost>)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			res, err := proc.ReadLogsFiltered(s, ghost, procID, tail, sinceLine, filter)
			if err != nil {
				return err
			}
			if res.Content != "" {
				fmt.Println(res.Content)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&procID, "proc", "", "process ID (optional if ghost has only one process)")
	cmd.Flags().IntVar(&tail, "tail", 100, "number of trailing lines to show (0 for all)")
	cmd.Flags().IntVar(&sinceLine, "since", 0, "skip the first N lines (1-based offset)")
	cmd.Flags().StringVar(&filter, "filter", "", "case-insensitive regex or substring filter")
	return cmd
}

func waitLogCmd() *cobra.Command {
	var procID string
	var sinceLine int
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wait-log <lan> <ghost> <pattern>",
		Short: "Poll a background process log until a line matches pattern",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) != 1 {
				return fmt.Errorf("expected <pattern> argument")
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			res, err := proc.WaitLog(context.Background(), s, ghost, procID, rest[0], sinceLine, timeout)
			if err != nil {
				return err
			}
			fmt.Printf("line %d: %s\n", res.LineNumber, res.MatchedLine)
			return nil
		},
	}
	cmd.Flags().StringVar(&procID, "proc", "", "process ID (optional if ghost has one process)")
	cmd.Flags().IntVar(&sinceLine, "since", 0, "only match lines after this 1-based line number")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Second, "max time to wait")
	return cmd
}

func netemCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "netem",
		Short: "Inject or clear live network impairments on a ghost",
	}

	var cfg state.NetemConfig
	setCmd := &cobra.Command{
		Use:   "set <lan> <ghost>",
		Short: "Apply packet loss, delay, jitter, corruption, duplication, or rate limit",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			if err := glnet.SetNetem(s, ghost, cfg); err != nil {
				return err
			}
			fmt.Printf("netem applied to %s/%s: loss=%.1f%% delay=%dms jitter=%dms corrupt=%.1f%% dup=%.1f%% rate=%dkbps\n",
				targetLan, ghost, cfg.LossPct, cfg.DelayMs, cfg.JitterMs, cfg.CorruptPct, cfg.DuplicatePct, cfg.RateKbps)
			return nil
		},
	}
	setCmd.Flags().Float64Var(&cfg.LossPct, "loss", 0, "packet loss percentage (0-100)")
	setCmd.Flags().Uint32Var(&cfg.DelayMs, "delay", 0, "added latency in ms")
	setCmd.Flags().Uint32Var(&cfg.JitterMs, "jitter", 0, "latency jitter in ms")
	setCmd.Flags().Float64Var(&cfg.CorruptPct, "corrupt", 0, "packet corruption percentage (0-100)")
	setCmd.Flags().Float64Var(&cfg.DuplicatePct, "duplicate", 0, "packet duplication percentage (0-100)")
	setCmd.Flags().Uint64Var(&cfg.RateKbps, "rate", 0, "bandwidth cap in kbps (0 = unlimited)")

	clearCmd := &cobra.Command{
		Use:   "clear <lan> <ghost>",
		Short: "Remove active netem impairments from a ghost",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			if err := glnet.ClearNetem(s, ghost); err != nil {
				return err
			}
			fmt.Printf("netem cleared on %s/%s\n", targetLan, ghost)
			return nil
		},
	}

	cmd.AddCommand(setCmd, clearCmd)
	return cmd
}

func linkCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "link",
		Short: "Simulate cable up/down on a ghost's eth0 interface",
	}

	up := &cobra.Command{
		Use:   "up <lan> <ghost>",
		Short: "Bring a ghost's eth0 link up",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			if err := glnet.SetLink(s, ghost, true); err != nil {
				return err
			}
			fmt.Printf("link up on %s/%s\n", targetLan, ghost)
			return nil
		},
	}

	down := &cobra.Command{
		Use:   "down <lan> <ghost>",
		Short: "Bring a ghost's eth0 link down",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			if err := glnet.SetLink(s, ghost, false); err != nil {
				return err
			}
			fmt.Printf("link down on %s/%s\n", targetLan, ghost)
			return nil
		},
	}

	cmd.AddCommand(up, down)
	return cmd
}

func lsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List all active virtual LANs",
		RunE: func(cmd *cobra.Command, args []string) error {
			lans, err := state.List()
			if err != nil {
				return err
			}
			sort.Slice(lans, func(i, j int) bool {
				return lans[i].Name < lans[j].Name
			})
			if asJSON {
				if lans == nil {
					lans = []*state.LanState{}
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(lans)
			}
			if len(lans) == 0 {
				fmt.Println("no active ghostlan environments")
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "LAN\tBRIDGE\tSUBNET\tNAT\tGUI\tGHOSTS\tCREATED")
			for _, l := range lans {
				ghostNames := make([]string, 0, len(l.Ghosts))
				for name := range l.Ghosts {
					ghostNames = append(ghostNames, name)
				}
				sort.Strings(ghostNames)
				fmt.Fprintf(w, "%s\t%s\t%s\t%v\t%v\t%s\t%s\n",
					l.Name, l.Bridge, l.Subnet, l.NAT, l.GUI, strings.Join(ghostNames, ","), l.CreatedAt.Format("15:04:05"))
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output machine-readable JSON")
	return cmd
}

func guiCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gui",
		Short: "Inspect and control virtual X11 displays inside ghosts",
	}

	var winJSON bool
	windowsCmd := &cobra.Command{
		Use:   "windows <lan> <ghost>",
		Short: "List visible X11 windows inside a ghost (also accepts <lan>/<ghost>)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			wins, err := gui.Windows(s, ghost)
			if err != nil {
				return err
			}
			if winJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(wins)
			}
			if len(wins) == 0 {
				fmt.Printf("no visible windows in %s/%s\n", targetLan, ghost)
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "TARGET\tID\tPID\tGEOMETRY\tTITLE")
			for _, win := range wins {
				fmt.Fprintf(w, "%s/%s\t%s\t%d\t%dx%d+%d+%d\t%s\n",
					targetLan, ghost, win.ID, win.PID, win.Width, win.Height, win.X, win.Y, win.Title)
			}
			return w.Flush()
		},
	}
	windowsCmd.Flags().BoolVar(&winJSON, "json", false, "output machine-readable JSON")

	var ssWin string
	screenshotCmd := &cobra.Command{
		Use:   "screenshot <lan> <ghost> [output.png]",
		Short: "Capture a screenshot of a ghost's virtual display or window",
		Args:  cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 1 {
				return fmt.Errorf("expected at most one output path, got %v", rest)
			}
			outPath := ""
			if len(rest) == 1 {
				outPath = rest[0]
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			saved, err := gui.Screenshot(s, ghost, outPath, ssWin)
			if err != nil {
				return err
			}
			fmt.Println(saved)
			return nil
		},
	}
	screenshotCmd.Flags().StringVar(&ssWin, "window", "", "window ID or title substring to capture")

	var clickBtn int
	var clickDouble bool
	var clickWin string
	clickCmd := &cobra.Command{
		Use:   "click <lan> <ghost> <x> <y>",
		Short: "Click at coordinates inside a ghost's virtual display",
		Args:  cobra.RangeArgs(3, 4),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) != 2 {
				return fmt.Errorf("expected <x> <y> coordinates")
			}
			x, err := strconv.Atoi(rest[0])
			if err != nil {
				return fmt.Errorf("invalid x coordinate %q: %w", rest[0], err)
			}
			y, err := strconv.Atoi(rest[1])
			if err != nil {
				return fmt.Errorf("invalid y coordinate %q: %w", rest[1], err)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			return gui.Click(s, ghost, x, y, clickBtn, clickDouble, clickWin)
		},
	}
	clickCmd.Flags().IntVar(&clickBtn, "button", 1, "mouse button (1=left, 2=middle, 3=right)")
	clickCmd.Flags().BoolVar(&clickDouble, "double", false, "double-click")
	clickCmd.Flags().StringVar(&clickWin, "window", "", "window ID or title substring (coordinates become window-relative)")

	var typeWin string
	typeCmd := &cobra.Command{
		Use:   "type <lan> <ghost> <text>",
		Short: "Type text into a ghost's virtual display",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) != 1 {
				return fmt.Errorf("expected <text> argument")
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			return gui.Type(s, ghost, rest[0], typeWin)
		},
	}
	typeCmd.Flags().StringVar(&typeWin, "window", "", "window ID or title substring to focus before typing")

	var keyWin string
	keyCmd := &cobra.Command{
		Use:   "key <lan> <ghost> <key>",
		Short: "Send a key or key combo (e.g. Return, ctrl+s, Escape)",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) != 1 {
				return fmt.Errorf("expected <key> argument")
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			return gui.Key(s, ghost, rest[0], keyWin)
		},
	}
	keyCmd.Flags().StringVar(&keyWin, "window", "", "window ID or title substring to focus before sending key")

	var waitTimeout time.Duration
	var waitJSON bool
	waitWindowCmd := &cobra.Command{
		Use:   "wait-window <lan> <ghost> <title>",
		Short: "Wait until a visible window matching title appears",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) != 1 {
				return fmt.Errorf("expected <title> argument")
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			win, err := gui.WaitWindow(s, ghost, rest[0], waitTimeout)
			if err != nil {
				return err
			}
			if waitJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(win)
			}
			fmt.Printf("%s/%s %s %dx%d+%d+%d %s\n", targetLan, ghost, win.ID, win.Width, win.Height, win.X, win.Y, win.Title)
			return nil
		},
	}
	waitWindowCmd.Flags().DurationVar(&waitTimeout, "timeout", 10*time.Second, "max time to wait")
	waitWindowCmd.Flags().BoolVar(&waitJSON, "json", false, "output machine-readable JSON")

	var recDuration int
	recordCmd := &cobra.Command{
		Use:   "record <lan> <ghost> [out.mp4]",
		Short: "Record a short MP4 video (and audio if --audio-null) of a ghost's virtual screen",
		Args:  cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 1 {
				return fmt.Errorf("expected at most one output path, got %v", rest)
			}
			outPath := ""
			if len(rest) == 1 {
				outPath = rest[0]
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			res, err := gui.RecordScreen(s, ghost, outPath, recDuration)
			if err != nil {
				return err
			}
			fmt.Printf("%s (duration=%ds, audio=%v)\n", res.VideoPath, res.DurationSec, res.AudioIncluded)
			return nil
		},
	}
	recordCmd.Flags().IntVar(&recDuration, "duration", 3, "recording duration in seconds")

	var motionInterval int
	var motionJSON bool
	motionCmd := &cobra.Command{
		Use:   "motion <lan> <ghost>",
		Short: "Check whether pixels on a ghost's virtual display are changing (video playback check)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			res, err := gui.CheckMotion(s, ghost, motionInterval)
			if err != nil {
				return err
			}
			if motionJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}
			fmt.Printf("%s/%s moving=%v changed=%.2f%% (interval=%dms)\n",
				targetLan, ghost, res.Moving, res.ChangedPct, res.IntervalMs)
			return nil
		},
	}
	motionCmd.Flags().IntVar(&motionInterval, "interval", 500, "interval between frames in ms")
	motionCmd.Flags().BoolVar(&motionJSON, "json", false, "output machine-readable JSON")

	cmd.AddCommand(windowsCmd, screenshotCmd, clickCmd, typeCmd, keyCmd, waitWindowCmd, recordCmd, motionCmd)
	return cmd
}

func audioCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audio",
		Short: "Inspect isolated PipeWire virtual audio inside ghosts (--audio-null)",
	}

	var durSec int
	var asJSON bool
	checkCmd := &cobra.Command{
		Use:   "check <lan> <ghost>",
		Short: "Sample ghostlan_sink.monitor via ffmpeg volumedetect to check audio levels/silence",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 0 {
				return fmt.Errorf("unexpected extra arguments: %v", rest)
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			res, err := media.CheckAudio(s, ghost, durSec)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}
			fmt.Printf("%s/%s silent=%v mean=%.1fdB max=%.1fdB (%ds)\n",
				targetLan, ghost, res.Silent, res.MeanDB, res.MaxDB, res.DurationSec)
			return nil
		},
	}
	checkCmd.Flags().IntVar(&durSec, "duration", 2, "sample duration in seconds")
	checkCmd.Flags().BoolVar(&asJSON, "json", false, "output machine-readable JSON")

	cmd.AddCommand(checkCmd)
	return cmd
}

func serveCmd() *cobra.Command {
	var port int
	var fps int
	cmd := &cobra.Command{
		Use:   "serve <lan> [ghost]",
		Short: "Serve a live localhost web viewer (video, audio, mouse/keyboard) for one or all GUI ghosts",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var targetLan, targetGhost string
			if lanName != "" {
				targetLan = lanName
				if len(args) == 1 {
					targetGhost = args[0]
				} else if len(args) > 1 {
					return fmt.Errorf("unexpected extra arguments: %v", args[1:])
				}
			} else {
				targetLan = args[0]
				if len(args) == 2 {
					targetGhost = args[1]
				}
			}

			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			srv, err := serve.New(s, serve.Options{
				LanName:   targetLan,
				GhostName: targetGhost,
				Port:      port,
				FPS:       fps,
			})
			if err != nil {
				return err
			}

			scope := "all ghosts"
			if targetGhost != "" {
				scope = targetGhost
			}
			fmt.Printf("serving ghostlan %q (%s) at http://%s\n", targetLan, scope, srv.ListenAddr())

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return srv.ListenAndServe(ctx)
		},
	}
	cmd.Flags().IntVar(&port, "port", serve.DefaultPort, "localhost TCP port to bind")
	cmd.Flags().IntVar(&fps, "fps", serve.DefaultFPS, "target capture framerate (1..30)")
	return cmd
}

func mcpCmd() *cobra.Command {
	var httpAddr string
	var httpToken string
	var allowRemote bool
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the ghostlan MCP server (stdio by default, or --http 127.0.0.1:8999)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if httpAddr != "" {
				return mcpserver.ServeHTTP(ctx, mcpserver.HTTPOptions{
					Addr:        httpAddr,
					Token:       httpToken,
					AllowRemote: allowRemote,
				})
			}
			return mcpserver.ServeStdio(ctx)
		},
	}
	cmd.Flags().StringVar(&httpAddr, "http", "", "serve Streamable HTTP on address (e.g. 127.0.0.1:8999) instead of stdio")
	cmd.Flags().StringVar(&httpToken, "token", "", "bearer token for --http (auto-generated if omitted, or set GHOSTLAN_MCP_TOKEN)")
	cmd.Flags().BoolVar(&allowRemote, "allow-remote", false, "allow binding --http to non-loopback addresses")

	var binOverride string
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Register ghostlan in detected local MCP client configs (Antigravity, Claude Code, Claude Desktop, Cursor, Windsurf)",
		RunE: func(cmd *cobra.Command, args []string) error {
			binPath := binOverride
			if binPath == "" {
				if _, err := os.Stat("/usr/local/bin/ghostlan"); err == nil {
					binPath = "/usr/local/bin/ghostlan"
				} else if exe, err := os.Executable(); err == nil {
					binPath = exe
				}
			}
			return runMCPInstall(binPath)
		},
	}
	installCmd.Flags().StringVar(&binOverride, "bin", "", "path to ghostlan binary to register (defaults to /usr/local/bin/ghostlan if present)")
	cmd.AddCommand(installCmd)
	return cmd
}

func runMCPInstall(binPath string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	results := mcpserver.InstallClients(mcpserver.DefaultClients(home), binPath)
	for _, r := range results {
		if r.Detail != "" {
			fmt.Printf("%-16s %-8s %s (%s)\n", r.Client, r.Status, r.Path, r.Detail)
		} else {
			fmt.Printf("%-16s %-8s %s\n", r.Client, r.Status, r.Path)
		}
	}
	return nil
}

func docsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "docs",
		Short: "Print the embedded README documentation and FAQs",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Print(ghostlan.Readme)
		},
	}
}

func doctorCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check capabilities, kernel settings, and optional GUI/audio tools",
		RunE: func(cmd *cobra.Command, args []string) error {
			rep := doctor.Run()
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}
			fmt.Printf("core_ready=%v  gui_ready=%v  wm_ready=%v  audio_ready=%v\n\n",
				rep.CoreReady, rep.GUIReady, rep.WMReady, rep.AudioReady)
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "CHECK\tCATEGORY\tSTATUS\tDETAIL")
			for _, c := range rep.Checks {
				detail := c.Detail
				if detail == "" {
					detail = c.Path
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", c.Name, c.Category, c.Status, detail)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output machine-readable JSON")
	return cmd
}

func cleanCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "clean",
		Short: "Tear down active LANs and sweep any orphaned ghostlan netns, bridges, veths, and temp dirs",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePrivileges(); err != nil {
				return err
			}
			if lans, err := state.List(); err == nil {
				for _, s := range lans {
					proc.StopAll(s)
					_ = glnet.Down(s)
				}
			}
			rep, err := glnet.Clean()
			if err != nil {
				return err
			}
			fmt.Printf("cleaned: netns=%d links=%d nft_tables=%d dirs=%d\n",
				rep.NetNSRemoved, rep.LinksRemoved, rep.TablesRemoved, rep.DirsRemoved)
			return nil
		},
	}
}

func captureCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "capture",
		Short: "Capture live ghost traffic to .pcap and inspect saved .pcap files",
	}

	var durSec int
	var maxPkts int
	var startJSON bool
	startCap := &cobra.Command{
		Use:   "start <lan> <ghost> [out.pcap]",
		Short: "Capture packets on a ghost's host veth into a .pcap file",
		Args:  cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !hasEffectiveCaps(13) {
				return fmt.Errorf("packet capture requires CAP_NET_RAW: run `ghostlan setup` once (or use sudo)")
			}
			targetLan, ghost, rest, err := resolveTarget(cmd, args)
			if err != nil {
				return err
			}
			if len(rest) > 1 {
				return fmt.Errorf("expected at most one output path, got %v", rest)
			}
			outPath := ""
			if len(rest) == 1 {
				outPath = rest[0]
			}
			s, err := state.Load(targetLan)
			if err != nil {
				return err
			}
			res, err := glnet.CaptureGhost(s, ghost, outPath, durSec, maxPkts)
			if err != nil {
				return err
			}
			if startJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}
			fmt.Printf("%s (packets=%d, bytes=%d, tcp=%d, udp=%d, icmp=%d, duration=%ds)\n",
				res.PcapPath, res.Packets, res.Bytes, res.TCP, res.UDP, res.ICMP, res.DurationSec)
			return nil
		},
	}
	startCap.Flags().IntVar(&durSec, "duration", 5, "capture duration in seconds")
	startCap.Flags().IntVar(&maxPkts, "max-packets", 2000, "maximum packets to capture")
	startCap.Flags().BoolVar(&startJSON, "json", false, "output machine-readable JSON")

	var filter string
	var limit int
	var inspectJSON bool
	inspectCap := &cobra.Command{
		Use:   "inspect <pcap-file>",
		Short: "Summarize and decode a saved .pcap file (uses tcpdump -r if installed)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := glnet.InspectPcap(args[0], filter, limit)
			if err != nil {
				return err
			}
			if inspectJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}
			fmt.Printf("%s: packets=%d bytes=%d tcp=%d udp=%d icmp=%d\n",
				res.PcapPath, res.Packets, res.Bytes, res.TCP, res.UDP, res.ICMP)
			for _, line := range res.Lines {
				fmt.Println(line)
			}
			return nil
		},
	}
	inspectCap.Flags().StringVar(&filter, "filter", "", "optional tcpdump BPF filter (e.g. 'udp port 7960')")
	inspectCap.Flags().IntVar(&limit, "limit", 50, "max decoded lines to show")
	inspectCap.Flags().BoolVar(&inspectJSON, "json", false, "output machine-readable JSON")

	cmd.AddCommand(startCap, inspectCap)
	return cmd
}

func setupCmd() *cobra.Command {
	var targetPath string
	var withMCP bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Install ghostlan to /usr/local/bin/ghostlan (overwriting if present) and grant required capabilities",
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("locate current executable: %w", err)
			}
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				exe = resolved
			}

			const caps = "cap_net_admin,cap_sys_admin,cap_dac_override,cap_net_raw+ep"
			_, gid := detectOwner()
			gidStr := strconv.Itoa(gid)

			var c *exec.Cmd
			if exe == targetPath {
				script := fmt.Sprintf(`chown root:"$1" "$2" && chmod 0750 "$2" && setcap %s "$2"`, caps)
				if os.Geteuid() == 0 {
					c = exec.Command("sh", "-c", script, "_", gidStr, targetPath)
				} else {
					c = exec.Command("sudo", "sh", "-c", script, "_", gidStr, targetPath)
				}
			} else {
				script := fmt.Sprintf(`install -o root -g "$1" -m 0750 "$2" "$3" && setcap %s "$3"`, caps)
				if os.Geteuid() == 0 {
					c = exec.Command("sh", "-c", script, "_", gidStr, exe, targetPath)
				} else {
					c = exec.Command("sudo", "sh", "-c", script, "_", gidStr, exe, targetPath)
				}
			}

			c.Stdin = os.Stdin
			c.Stdout = os.Stdout
			c.Stderr = os.Stderr
			if err := c.Run(); err != nil {
				return fmt.Errorf("setup failed: %w", err)
			}
			fmt.Printf("installed %s with capabilities (%s)\n", targetPath, caps)
			if withMCP {
				return runMCPInstall(targetPath)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&targetPath, "path", "/usr/local/bin/ghostlan", "install destination path")
	cmd.Flags().BoolVar(&withMCP, "mcp", false, "also register ghostlan in detected local MCP client configs")
	return cmd
}
