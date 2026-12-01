package net

import (
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/saifmukhtar/ghostlan/internal/gui"
	"github.com/saifmukhtar/ghostlan/internal/media"
	"github.com/saifmukhtar/ghostlan/internal/state"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

const (
	DefaultSubnet    = "10.99.0.0/24"
	DefaultGatewayIP = "10.99.0.1"
)

// UpOptions configures creation of a ghostlan virtual LAN.
type UpOptions struct {
	LanName      string
	GhostNames   []string
	NAT          bool
	GUI          bool
	AudioNull    bool
	Private      bool
	Dir          string
	Screen       string
	DefaultNetem *state.NetemConfig
	UplinkIface  string
	OwnerUID     int
	OwnerGID     int
}

// withNetNS runs fn on an OS-locked thread inside the named network namespace,
// always restoring the original host namespace before returning.
func withNetNS(nsName string, fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origNS, err := netns.Get()
	if err != nil {
		return fmt.Errorf("get host netns: %w", err)
	}
	defer func() {
		_ = netns.Set(origNS)
		_ = origNS.Close()
	}()

	targetNS, err := netns.GetFromName(nsName)
	if err != nil {
		return fmt.Errorf("open netns %s: %w", nsName, err)
	}
	defer targetNS.Close()

	if err := netns.Set(targetNS); err != nil {
		return fmt.Errorf("enter netns %s: %w", nsName, err)
	}
	return fn()
}

func lanTag(lanName string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(lanName))
	return fmt.Sprintf("%04x", h.Sum32()&0xffff)
}

func bridgeName(lanName string) string {
	if lanName == "" || lanName == state.DefaultLanName {
		return "ghostlan-br0"
	}
	return "glbr-" + lanTag(lanName)
}

func pickSubnet(lanName string) (subnet string, gatewayIP string, thirdOctet int) {
	if lanName == "" || lanName == state.DefaultLanName {
		return DefaultSubnet, DefaultGatewayIP, 0
	}
	used := map[string]bool{DefaultSubnet: true}
	if lans, err := state.List(); err == nil {
		for _, l := range lans {
			used[l.Subnet] = true
		}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(lanName))
	start := int(h.Sum32()%250) + 1
	for offset := 0; offset < 250; offset++ {
		oct := ((start - 1 + offset) % 250) + 1
		sub := fmt.Sprintf("10.99.%d.0/24", oct)
		if !used[sub] {
			return sub, fmt.Sprintf("10.99.%d.1", oct), oct
		}
	}
	return fmt.Sprintf("10.99.%d.0/24", start), fmt.Sprintf("10.99.%d.1", start), start
}

func nsNameFor(lanName, ghostName string) string {
	if lanName == "" || lanName == state.DefaultLanName {
		return "ghostlan-" + ghostName
	}
	return fmt.Sprintf("ghostlan-%s-%s", lanName, ghostName)
}

// Up creates the bridge, namespaces, veth pairs, IPs, isolated directories, and optional NAT.
func Up(opts UpOptions) (*state.LanState, error) {
	if opts.LanName == "" {
		opts.LanName = state.DefaultLanName
	}
	if err := state.ValidateGhostName(opts.LanName); err != nil {
		return nil, fmt.Errorf("invalid lan name %q: %w", opts.LanName, err)
	}
	if len(opts.GhostNames) == 0 {
		return nil, fmt.Errorf("at least one ghost is required")
	}
	if len(opts.GhostNames) > 240 {
		return nil, fmt.Errorf("maximum 240 ghosts supported per /24 subnet")
	}
	if _, err := state.Load(opts.LanName); err == nil {
		return nil, fmt.Errorf("ghostlan %q is already active (run `ghostlan down` first)", opts.LanName)
	}

	seen := make(map[string]bool, len(opts.GhostNames))
	for _, name := range opts.GhostNames {
		if err := state.ValidateGhostName(name); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate ghost name %q", name)
		}
		seen[name] = true
	}

	var normScreen string
	if opts.GUI {
		var err error
		normScreen, err = gui.NormalizeScreen(opts.Screen)
		if err != nil {
			return nil, err
		}
	}

	if opts.Private && opts.Dir != "" {
		return nil, fmt.Errorf("cannot combine --private and --dir")
	}

	baseDir := state.LanDir(opts.LanName)
	dataDir := baseDir
	if opts.Dir != "" {
		absDir, err := filepath.Abs(opts.Dir)
		if err != nil {
			return nil, fmt.Errorf("resolve --dir %q: %w", opts.Dir, err)
		}
		dataDir = filepath.Join(absDir, opts.LanName)
	} else if opts.Private {
		rt := os.Getenv("XDG_RUNTIME_DIR")
		if rt == "" {
			rt = fmt.Sprintf("/tmp/ghostlan-%d", os.Getuid())
		}
		dataDir = filepath.Join(rt, "ghostlan", opts.LanName)
	}
	if dataDir != baseDir {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("create data dir %s: %w", dataDir, err)
		}
		_ = os.Chmod(dataDir, 0o700)
	}

	brName := bridgeName(opts.LanName)
	subnet, gwIP, thirdOctet := pickSubnet(opts.LanName)
	lanState := &state.LanState{
		Name:         opts.LanName,
		Bridge:       brName,
		Subnet:       subnet,
		GatewayIP:    gwIP,
		NAT:          opts.NAT,
		GUI:          opts.GUI,
		AudioNull:    opts.AudioNull,
		Screen:       normScreen,
		DefaultNetem: opts.DefaultNetem,
		BaseDir:      baseDir,
		DataDir:      dataDir,
		OwnerUID:  opts.OwnerUID,
		OwnerGID:  opts.OwnerGID,
		CreatedAt: time.Now().UTC(),
		Ghosts:    make(map[string]*state.Ghost, len(opts.GhostNames)),
	}

	// Roll back any partially created resources if Up fails midway.
	rollback := true
	defer func() {
		if rollback {
			_ = Down(lanState)
		}
	}()

	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: brName}}
	if err := netlink.LinkAdd(br); err != nil {
		return nil, fmt.Errorf("create bridge %s: %w", brName, err)
	}
	gwAddr, err := netlink.ParseAddr(gwIP + "/24")
	if err != nil {
		return nil, err
	}
	if err := netlink.AddrAdd(br, gwAddr); err != nil {
		return nil, fmt.Errorf("assign gateway IP to %s: %w", brName, err)
	}
	if err := netlink.LinkSetUp(br); err != nil {
		return nil, fmt.Errorf("bring up bridge %s: %w", brName, err)
	}

	for idx, name := range opts.GhostNames {
		g, err := createGhost(lanState, br, idx, thirdOctet, name)
		if err != nil {
			return nil, err
		}
		lanState.Ghosts[name] = g
		if opts.DefaultNetem != nil {
			if err := SetNetem(lanState, name, *opts.DefaultNetem); err != nil {
				return nil, err
			}
		}
	}

	if opts.NAT {
		lanState.UplinkIface = opts.UplinkIface
		uplink, err := enableNAT(lanState)
		if err != nil {
			return nil, err
		}
		lanState.UplinkIface = uplink
	}

	if err := state.Save(lanState); err != nil {
		return nil, err
	}
	rollback = false
	return lanState, nil
}

func createGhost(s *state.LanState, br *netlink.Bridge, idx, thirdOctet int, name string) (*state.Ghost, error) {
	nsName := nsNameFor(s.Name, name)
	tag := lanTag(s.Name)
	hostVeth := fmt.Sprintf("glv-%s-%d", tag, idx)
	tmpPeer := fmt.Sprintf("glp-%s-%d", tag, idx)
	ipCIDR := fmt.Sprintf("10.99.%d.%d/24", thirdOctet, 11+idx)
	dataRoot := s.DataDir
	if dataRoot == "" {
		dataRoot = s.BaseDir
	}
	homeDir := filepath.Join(dataRoot, name)

	// Create isolated user directories (HOME, TMPDIR, XDG_*).
	for _, sub := range []string{"", "tmp", "config", "data", "state", "cache", "logs"} {
		p := filepath.Join(homeDir, sub)
		if err := os.MkdirAll(p, 0o755); err != nil {
			return nil, fmt.Errorf("create ghost dir %s: %w", p, err)
		}
		if os.Geteuid() == 0 && s.OwnerUID > 0 {
			_ = os.Chown(p, s.OwnerUID, s.OwnerGID)
		}
	}

	// Create named network namespace on an OS-locked thread and restore host NS.
	if err := createNamedNS(nsName); err != nil {
		return nil, err
	}

	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: hostVeth},
		PeerName:  tmpPeer,
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return nil, fmt.Errorf("create veth pair for %s: %w", name, err)
	}
	if err := netlink.LinkSetMaster(veth, br); err != nil {
		return nil, fmt.Errorf("attach %s to bridge %s: %w", hostVeth, br.Name, err)
	}
	if err := netlink.LinkSetUp(veth); err != nil {
		return nil, fmt.Errorf("bring up host veth %s: %w", hostVeth, err)
	}

	peerLink, err := netlink.LinkByName(tmpPeer)
	if err != nil {
		return nil, fmt.Errorf("find peer veth %s: %w", tmpPeer, err)
	}
	targetNS, err := netns.GetFromName(nsName)
	if err != nil {
		return nil, fmt.Errorf("open netns %s: %w", nsName, err)
	}
	defer targetNS.Close()

	if err := netlink.LinkSetNsFd(peerLink, int(targetNS)); err != nil {
		return nil, fmt.Errorf("move %s into netns %s: %w", tmpPeer, nsName, err)
	}

	err = withNetNS(nsName, func() error {
		lo, err := netlink.LinkByName("lo")
		if err != nil {
			return fmt.Errorf("find lo in %s: %w", nsName, err)
		}
		if err := netlink.LinkSetUp(lo); err != nil {
			return fmt.Errorf("bring up lo in %s: %w", nsName, err)
		}

		pLink, err := netlink.LinkByName(tmpPeer)
		if err != nil {
			return fmt.Errorf("find %s in %s: %w", tmpPeer, nsName, err)
		}
		if err := netlink.LinkSetName(pLink, "eth0"); err != nil {
			return fmt.Errorf("rename %s to eth0: %w", tmpPeer, err)
		}
		eth0, err := netlink.LinkByName("eth0")
		if err != nil {
			return fmt.Errorf("find eth0 in %s: %w", nsName, err)
		}
		addr, err := netlink.ParseAddr(ipCIDR)
		if err != nil {
			return err
		}
		if err := netlink.AddrAdd(eth0, addr); err != nil {
			return fmt.Errorf("assign %s to eth0 in %s: %w", ipCIDR, nsName, err)
		}
		if err := netlink.LinkSetUp(eth0); err != nil {
			return fmt.Errorf("bring up eth0 in %s: %w", nsName, err)
		}

		// Allow unprivileged ICMP ping inside this ghost's network namespace.
		_ = os.WriteFile("/proc/sys/net/ipv4/ping_group_range", []byte("0 2147483647\n"), 0o644)

		if s.NAT {
			_, defaultDst, _ := net.ParseCIDR("0.0.0.0/0")
			route := &netlink.Route{
				LinkIndex: eth0.Attrs().Index,
				Dst:       defaultDst,
				Gw:        net.ParseIP(s.GatewayIP),
			}
			if err := netlink.RouteAdd(route); err != nil {
				return fmt.Errorf("add default route in %s: %w", nsName, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if s.NAT {
		nsEtcDir := filepath.Join("/etc/netns", nsName)
		if err := os.MkdirAll(nsEtcDir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", nsEtcDir, err)
		}
		resolv := "nameserver 1.1.1.1\nnameserver 8.8.8.8\n"
		if err := os.WriteFile(filepath.Join(nsEtcDir, "resolv.conf"), []byte(resolv), 0o644); err != nil {
			return nil, fmt.Errorf("write resolv.conf for %s: %w", nsName, err)
		}
	}

	var display, authPath string
	var xvfbPID int
	var wmPID int
	if s.GUI {
		var err error
		display, authPath, xvfbPID, err = gui.StartDisplay(homeDir, s.Screen)
		if err != nil {
			return nil, err
		}
		if pid, wmErr := gui.StartWM(homeDir, display, authPath); wmErr == nil {
			wmPID = pid
		}
	}

	var xdgRuntimeDir string
	var pwPID, wpPID, pulsePID int
	if s.AudioNull {
		var err error
		xdgRuntimeDir, pwPID, wpPID, pulsePID, err = media.StartAudio(homeDir)
		if err != nil {
			return nil, err
		}
	}

	return &state.Ghost{
		Name:           name,
		NetNS:          nsName,
		HostVeth:       hostVeth,
		PeerVeth:       "eth0",
		IP:             ipCIDR,
		LinkUp:         true,
		HomeDir:        homeDir,
		XDGConfigHome:  filepath.Join(homeDir, "config"),
		XDGDataHome:    filepath.Join(homeDir, "data"),
		XDGRuntimeDir:  xdgRuntimeDir,
		TmpDir:         filepath.Join(homeDir, "tmp"),
		Display:        display,
		XAuthority:     authPath,
		XvfbPID:        xvfbPID,
		WMPID:          wmPID,
		PipeWirePID:    pwPID,
		WirePlumberPID: wpPID,
		PulsePID:       pulsePID,
		Procs:          make(map[string]*state.Proc),
	}, nil
}

func createNamedNS(nsName string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origNS, err := netns.Get()
	if err != nil {
		return fmt.Errorf("get host netns: %w", err)
	}
	defer func() {
		_ = netns.Set(origNS)
		_ = origNS.Close()
	}()

	ns, err := netns.NewNamed(nsName)
	if err != nil {
		return fmt.Errorf("create netns %s: %w", nsName, err)
	}
	_ = ns.Close()
	return nil
}

func defaultUplinkIface() (string, error) {
	if routes, err := netlink.RouteGet(net.ParseIP("1.1.1.1")); err == nil {
		for _, r := range routes {
			if r.LinkIndex > 0 {
				if link, err := netlink.LinkByIndex(r.LinkIndex); err == nil {
					return link.Attrs().Name, nil
				}
			}
		}
	}
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return "", fmt.Errorf("list IPv4 routes: %w", err)
	}
	for _, r := range routes {
		isDefault := r.Dst == nil
		if !isDefault && r.Dst != nil {
			ones, _ := r.Dst.Mask.Size()
			isDefault = ones == 0
		}
		if isDefault && r.LinkIndex > 0 {
			if link, err := netlink.LinkByIndex(r.LinkIndex); err == nil {
				return link.Attrs().Name, nil
			}
		}
	}
	return "", fmt.Errorf("could not determine default IPv4 uplink interface (pass --uplink <iface>)")
}

// SetLink brings a ghost's eth0 interface up or down (simulating a cable pull).
func SetLink(s *state.LanState, ghostName string, up bool) error {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return err
	}
	err = withNetNS(g.NetNS, func() error {
		eth0, err := netlink.LinkByName(g.PeerVeth)
		if err != nil {
			return fmt.Errorf("find %s in %s: %w", g.PeerVeth, g.NetNS, err)
		}
		if up {
			return netlink.LinkSetUp(eth0)
		}
		return netlink.LinkSetDown(eth0)
	})
	if err != nil {
		return err
	}
	g.LinkUp = up
	return state.Save(s)
}

// Down tears down all network namespaces, veths, bridge, NAT rules, displays, audio, and temp dirs.
func Down(s *state.LanState) error {
	media.StopAllAudio(s)
	gui.StopAllDisplays(s)
	disableNAT(s)

	for _, g := range s.Ghosts {
		if g.NetNS != "" {
			_ = os.RemoveAll(filepath.Join("/etc/netns", g.NetNS))
			_ = netns.DeleteNamed(g.NetNS)
		}
		if g.HostVeth != "" {
			if l, err := netlink.LinkByName(g.HostVeth); err == nil {
				_ = netlink.LinkDel(l)
			}
		}
	}

	if s.Bridge != "" {
		if br, err := netlink.LinkByName(s.Bridge); err == nil {
			_ = netlink.LinkDel(br)
		}
	}

	if s.DataDir != "" && s.DataDir != s.BaseDir {
		_ = os.RemoveAll(s.DataDir)
	}
	if s.BaseDir != "" {
		_ = os.RemoveAll(s.BaseDir)
	}
	if s.Name != "" {
		_ = os.Remove(filepath.Join(state.RootBaseDir, s.Name+".lock"))
	}
	return nil
}

// CleanReport summarizes orphaned resources swept by Clean.
type CleanReport struct {
	NetNSRemoved  int `json:"netns_removed"`
	LinksRemoved  int `json:"links_removed"`
	TablesRemoved int `json:"tables_removed"`
	DirsRemoved   int `json:"dirs_removed"`
}

// Clean sweeps any orphaned ghostlan netns, veths, bridges, nftables NAT tables, and temp dirs.
func Clean() (CleanReport, error) {
	var rep CleanReport

	if entries, err := os.ReadDir("/var/run/netns"); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "ghostlan-") {
				_ = os.RemoveAll(filepath.Join("/etc/netns", e.Name()))
				if err := netns.DeleteNamed(e.Name()); err == nil {
					rep.NetNSRemoved++
				}
			}
		}
	}

	if links, err := netlink.LinkList(); err == nil {
		for _, l := range links {
			name := l.Attrs().Name
			if name == "ghostlan-br0" || strings.HasPrefix(name, "glv-") ||
				strings.HasPrefix(name, "glp-") || strings.HasPrefix(name, "glbr-") {
				if err := netlink.LinkDel(l); err == nil {
					rep.LinksRemoved++
				}
			}
		}
	}

	if conn, err := nftables.New(); err == nil {
		if tables, err := conn.ListTables(); err == nil {
			for _, t := range tables {
				if strings.HasPrefix(t.Name, "ghostlan_") {
					conn.DelTable(t)
					rep.TablesRemoved++
				}
			}
			if rep.TablesRemoved > 0 {
				_ = conn.Flush()
			}
		}
	}

	if entries, err := os.ReadDir(state.RootBaseDir); err == nil {
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(state.RootBaseDir, e.Name())); err == nil {
				rep.DirsRemoved++
			}
		}
	}

	return rep, nil
}
