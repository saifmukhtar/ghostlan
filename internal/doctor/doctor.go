package doctor

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// CheckItem describes the status of a single capability, kernel setting, or binary.
type CheckItem struct {
	Name     string `json:"name"`
	Category string `json:"category"` // "core", "gui", "audio", "setup"
	Status   string `json:"status"`   // "ok", "warn", "missing"
	Path     string `json:"path,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// Report summarizes host readiness for ghostlan's core, GUI, and audio modes.
type Report struct {
	CoreReady  bool        `json:"core_ready"`
	GUIReady   bool        `json:"gui_ready"`
	WMReady    bool        `json:"wm_ready"`
	AudioReady bool        `json:"audio_ready"`
	Checks     []CheckItem `json:"checks"`
}

func hasCaps(caps ...uint) bool {
	if os.Geteuid() == 0 {
		return true
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			mask, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "CapEff:")), 16, 64)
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

func checkBin(name, category, missingStatus, missingDetail string) (CheckItem, bool) {
	p, err := exec.LookPath(name)
	if err != nil {
		return CheckItem{
			Name:     name,
			Category: category,
			Status:   missingStatus,
			Detail:   missingDetail,
		}, false
	}
	return CheckItem{
		Name:     name,
		Category: category,
		Status:   "ok",
		Path:     p,
	}, true
}

// Run inspects capabilities, kernel forwarding, and optional GUI/audio binaries.
func Run() Report {
	var rep Report

	// Core capabilities (12=NET_ADMIN, 21=SYS_ADMIN, 1=DAC_OVERRIDE, 13=NET_RAW)
	if hasCaps(12, 21, 1) {
		rep.CoreReady = true
		detail := "CAP_NET_ADMIN, CAP_SYS_ADMIN, CAP_DAC_OVERRIDE active"
		if hasCaps(13) {
			detail += ", CAP_NET_RAW active"
		} else {
			detail += " (re-run `ghostlan setup` to add CAP_NET_RAW for capture)"
		}
		rep.Checks = append(rep.Checks, CheckItem{
			Name:     "capabilities",
			Category: "core",
			Status:   "ok",
			Detail:   detail,
		})
	} else {
		rep.Checks = append(rep.Checks, CheckItem{
			Name:     "capabilities",
			Category: "core",
			Status:   "missing",
			Detail:   "run `ghostlan setup` (or use sudo) to grant cap_net_admin,cap_sys_admin,cap_dac_override,cap_net_raw+ep",
		})
	}

	// IPv4 forwarding (--nat)
	if data, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); err == nil {
		val := strings.TrimSpace(string(data))
		if val == "1" {
			rep.Checks = append(rep.Checks, CheckItem{
				Name:     "ip_forward",
				Category: "core",
				Status:   "ok",
				Detail:   "net.ipv4.ip_forward=1 (--nat ready)",
			})
		} else {
			rep.Checks = append(rep.Checks, CheckItem{
				Name:     "ip_forward",
				Category: "core",
				Status:   "warn",
				Detail:   "net.ipv4.ip_forward=0 (--nat will try to enable it or need sysctl)",
			})
		}
	}

	// GUI binaries
	guiAll := true
	for _, spec := range []struct {
		bin, detail string
	}{
		{"Xvfb", "required for --gui virtual X11 displays"},
		{"xauth", "required for --gui Xauthority cookies"},
		{"xdotool", "required for ghostlan gui windows/click/type/key"},
		{"import", "required for ghostlan gui screenshot (ImageMagick)"},
	} {
		item, ok := checkBin(spec.bin, "gui", "missing", spec.detail)
		rep.Checks = append(rep.Checks, item)
		if !ok {
			guiAll = false
		}
	}
	rep.GUIReady = guiAll

	// Optional WM
	if item, ok := checkBin("openbox", "gui", "warn", "optional WM for full dialog/focus support (falls back to windowfocus)"); ok {
		rep.WMReady = true
		rep.Checks = append(rep.Checks, item)
	} else if item2, ok2 := checkBin("fluxbox", "gui", "warn", "optional WM for full dialog/focus support"); ok2 {
		rep.WMReady = true
		rep.Checks = append(rep.Checks, item2)
	} else {
		rep.Checks = append(rep.Checks, item)
	}

	// Audio binaries (--audio-null)
	audioAll := true
	for _, spec := range []struct {
		bin, detail string
	}{
		{"pipewire", "required for --audio-null isolated PipeWire"},
		{"wireplumber", "required for --audio-null PipeWire stream linking"},
		{"pipewire-pulse", "required for --audio-null PulseAudio compatibility"},
		{"pactl", "required for --audio-null virtual null sinks"},
	} {
		item, ok := checkBin(spec.bin, "audio", "missing", spec.detail)
		rep.Checks = append(rep.Checks, item)
		if !ok {
			audioAll = false
		}
	}
	rep.AudioReady = audioAll

	// Setup helpers
	for _, bin := range []string{"setcap", "sudo"} {
		item, _ := checkBin(bin, "setup", "warn", "needed only when running `ghostlan setup`")
		rep.Checks = append(rep.Checks, item)
	}

	// Optional media inspection (ffmpeg) & packet decoding (tcpdump)
	ffItem, _ := checkBin("ffmpeg", "media", "warn", "optional: enables `gui record` and `audio check`")
	rep.Checks = append(rep.Checks, ffItem)
	tdItem, _ := checkBin("tcpdump", "net", "warn", "optional: enables decoded packet lines in `capture inspect`")
	rep.Checks = append(rep.Checks, tdItem)

	return rep
}
