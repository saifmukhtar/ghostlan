package net

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

func TestBridgeNameAndNSName(t *testing.T) {
	if got := bridgeName(""); got != "ghostlan-br0" {
		t.Errorf("bridgeName(\"\") = %q", got)
	}
	if got := bridgeName("openavx-obs-test"); len(got) > 15 || !strings.HasPrefix(got, "glbr-") {
		t.Errorf("bridgeName too long or bad prefix: %q", got)
	}
	if got := nsNameFor("default", "tx"); got != "ghostlan-tx" {
		t.Errorf("nsNameFor default = %q", got)
	}
	if got := nsNameFor("my-lan", "tx"); got != "ghostlan-my-lan-tx" {
		t.Errorf("nsNameFor named = %q", got)
	}
}

func TestPickSubnetAndNATTable(t *testing.T) {
	sub, gw, oct := pickSubnet("default")
	if sub != DefaultSubnet || gw != DefaultGatewayIP || oct != 0 {
		t.Errorf("unexpected default subnet: %s %s %d", sub, gw, oct)
	}
	sub2, gw2, oct2 := pickSubnet("openavx-obs-test")
	if sub2 == DefaultSubnet || oct2 < 1 || oct2 > 250 || !strings.HasPrefix(gw2, "10.99.") {
		t.Errorf("unexpected named subnet: %s %s %d", sub2, gw2, oct2)
	}
	if got := natTableName("my-lan"); got != "ghostlan_my_lan" {
		t.Errorf("natTableName = %q", got)
	}
}

func hasNetCaps() bool {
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
			if err == nil && mask&(1<<12) != 0 && mask&(1<<21) != 0 {
				return true
			}
		}
	}
	return false
}

func TestNetworkLifecycleAndNetem(t *testing.T) {
	if !hasNetCaps() {
		t.Skip("requires root or CAP_NET_ADMIN+CAP_SYS_ADMIN (run with sudo or setcap)")
	}

	lanName := "unit-net-test"
	s, err := Up(UpOptions{
		LanName:    lanName,
		GhostNames: []string{"tx", "rx"},
		OwnerUID:   os.Getuid(),
		OwnerGID:   os.Getgid(),
	})
	if err != nil {
		t.Fatalf("Up failed: %v", err)
	}
	t.Cleanup(func() { _ = Down(s) })

	if err := SetNetem(s, "tx", state.NetemConfig{LossPct: 10, DelayMs: 25}); err != nil {
		t.Fatalf("SetNetem failed: %v", err)
	}
	if s.Ghosts["tx"].Netem == nil || s.Ghosts["tx"].Netem.DelayMs != 25 {
		t.Fatalf("expected netem persisted on tx")
	}
	if err := ClearNetem(s, "tx"); err != nil {
		t.Fatalf("ClearNetem failed: %v", err)
	}
	if s.Ghosts["tx"].Netem != nil {
		t.Fatalf("expected netem cleared on tx")
	}

	if err := SetLink(s, "rx", false); err != nil {
		t.Fatalf("SetLink down failed: %v", err)
	}
	if s.Ghosts["rx"].LinkUp {
		t.Fatalf("expected rx link_up=false")
	}
	if err := SetLink(s, "rx", true); err != nil {
		t.Fatalf("SetLink up failed: %v", err)
	}

	if _, err := GhostStats(s.Ghosts["tx"]); err != nil {
		t.Fatalf("GhostStats failed: %v", err)
	}
}
