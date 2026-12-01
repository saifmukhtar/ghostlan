package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	DefaultLanName = "default"
	RootBaseDir    = "/tmp/ghostlan"
)

var validGhostName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,23}$`)

// LanState holds the persisted topology, impairment config, and tracked processes
// for a single active ghostlan virtual LAN.
type LanState struct {
	Name        string            `json:"name"`
	Bridge      string            `json:"bridge"`
	Subnet      string            `json:"subnet"`
	GatewayIP   string            `json:"gateway_ip"`
	NAT          bool              `json:"nat"`
	GUI          bool              `json:"gui"`
	AudioNull    bool              `json:"audio_null,omitempty"`
	Screen       string            `json:"screen,omitempty"`
	DefaultNetem *NetemConfig      `json:"default_netem,omitempty"`
	UplinkIface  string            `json:"uplink_iface,omitempty"`
	BaseDir     string            `json:"base_dir"`
	DataDir     string            `json:"data_dir,omitempty"`
	OwnerUID    int               `json:"owner_uid"`
	OwnerGID    int               `json:"owner_gid"`
	CreatedAt   time.Time         `json:"created_at"`
	Ghosts      map[string]*Ghost `json:"ghosts"`
}

// Ghost represents one isolated virtual PC (network namespace + veth + isolated dirs).
type Ghost struct {
	Name     string           `json:"name"`
	NetNS    string           `json:"netns"`
	HostVeth string           `json:"host_veth"`
	PeerVeth string           `json:"peer_veth"`
	IP       string           `json:"ip"`
	LinkUp   bool             `json:"link_up"`
	HomeDir       string           `json:"home_dir"`
	XDGConfigHome string           `json:"xdg_config_home,omitempty"`
	XDGDataHome   string           `json:"xdg_data_home,omitempty"`
	XDGRuntimeDir string           `json:"xdg_runtime_dir,omitempty"`
	TmpDir        string           `json:"tmp_dir,omitempty"`
	Display       string           `json:"display,omitempty"`
	XAuthority    string           `json:"xauthority,omitempty"`
	XvfbPID       int              `json:"xvfb_pid,omitempty"`
	WMPID         int              `json:"wm_pid,omitempty"`
	PipeWirePID    int              `json:"pipewire_pid,omitempty"`
	WirePlumberPID int              `json:"wireplumber_pid,omitempty"`
	PulsePID       int              `json:"pulse_pid,omitempty"`
	Netem    *NetemConfig     `json:"netem,omitempty"`
	Procs    map[string]*Proc `json:"procs,omitempty"`
}

// NetemConfig stores active tc netem/tbf impairment parameters for a ghost.
type NetemConfig struct {
	LossPct      float64 `json:"loss_pct,omitempty"`
	DelayMs      uint32  `json:"delay_ms,omitempty"`
	JitterMs     uint32  `json:"jitter_ms,omitempty"`
	CorruptPct   float64 `json:"corrupt_pct,omitempty"`
	DuplicatePct float64 `json:"duplicate_pct,omitempty"`
	RateKbps     uint64  `json:"rate_kbps,omitempty"`
}

// Proc tracks a detached background process launched inside a ghost.
type Proc struct {
	ID        string    `json:"id"`
	PID       int       `json:"pid"`
	Command   []string  `json:"command"`
	LogFile   string    `json:"log_file"`
	StartedAt time.Time `json:"started_at"`
	Status    string    `json:"status"`
}

// LanDir returns the base runtime directory for a named LAN.
func LanDir(lanName string) string {
	if lanName == "" {
		lanName = DefaultLanName
	}
	return filepath.Join(RootBaseDir, lanName)
}

// StatePath returns the path to the persisted JSON state file for a LAN.
func StatePath(lanName string) string {
	return filepath.Join(LanDir(lanName), "state.json")
}

// ValidateGhostName checks that a ghost name is safe for netns and filesystem paths.
func ValidateGhostName(name string) error {
	if !validGhostName.MatchString(name) {
		return fmt.Errorf("invalid ghost name %q: must match ^[a-zA-Z0-9][a-zA-Z0-9_-]{0,23}$", name)
	}
	return nil
}

// Load reads and parses the LAN state from disk.
func Load(lanName string) (*LanState, error) {
	path := StatePath(lanName)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no active ghostlan %q found (run `ghostlan up` first)", lanName)
		}
		return nil, fmt.Errorf("read state %s: %w", path, err)
	}
	var s LanState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", path, err)
	}
	if s.Ghosts == nil {
		s.Ghosts = make(map[string]*Ghost)
	}
	for _, g := range s.Ghosts {
		if g.Procs == nil {
			g.Procs = make(map[string]*Proc)
		}
	}
	return &s, nil
}

// Save atomically writes the LAN state to disk.
func Save(s *LanState) error {
	dir := LanDir(s.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create state dir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	path := StatePath(s.Name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write temp state %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename state %s: %w", path, err)
	}
	if os.Geteuid() == 0 && s.OwnerUID > 0 {
		_ = os.Chown(dir, s.OwnerUID, s.OwnerGID)
		_ = os.Chown(path, s.OwnerUID, s.OwnerGID)
	}
	return nil
}

// Ghost returns the named Ghost from the LAN or a clear error if missing.
func (s *LanState) Ghost(name string) (*Ghost, error) {
	g, ok := s.Ghosts[name]
	if !ok {
		return nil, fmt.Errorf("ghost %q does not exist in lan %q", name, s.Name)
	}
	return g, nil
}

// List returns all active LAN states stored under RootBaseDir.
func List() ([]*LanState, error) {
	entries, err := os.ReadDir(RootBaseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", RootBaseDir, err)
	}
	var lans []*LanState
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if s, err := Load(entry.Name()); err == nil {
			lans = append(lans, s)
		}
	}
	return lans, nil
}

var (
	memLocksMu sync.Mutex
	memLocks   = make(map[string]*sync.Mutex)
)

func lanMutex(lanName string) *sync.Mutex {
	memLocksMu.Lock()
	defer memLocksMu.Unlock()
	m, ok := memLocks[lanName]
	if !ok {
		m = &sync.Mutex{}
		memLocks[lanName] = m
	}
	return m
}

// WithLock acquires an in-process mutex and an advisory flock for lanName
// to serialize concurrent read-modify-write operations on state.json.
func WithLock(lanName string, fn func() error) error {
	if lanName == "" {
		lanName = DefaultLanName
	}
	mu := lanMutex(lanName)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(RootBaseDir, 0o755); err != nil {
		return fmt.Errorf("create root dir %s: %w", RootBaseDir, err)
	}
	lockPath := filepath.Join(RootBaseDir, lanName+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("open lock %s: %w", lockPath, err)
	}
	defer f.Close()

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("flock %s: %w", lockPath, err)
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()

	return fn()
}
