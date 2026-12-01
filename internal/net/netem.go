package net

import (
	"fmt"

	"github.com/saifmukhtar/ghostlan/internal/state"
	"github.com/vishvananda/netlink"
)

// IfaceStats holds live rx/tx/drop counters for a ghost's eth0 interface.
type IfaceStats struct {
	RxBytes   uint64 `json:"rx_bytes"`
	TxBytes   uint64 `json:"tx_bytes"`
	RxPackets uint64 `json:"rx_packets"`
	TxPackets uint64 `json:"tx_packets"`
	RxDropped uint64 `json:"rx_dropped"`
	TxDropped uint64 `json:"tx_dropped"`
}

// SetNetem applies or updates tc netem impairments on a ghost's eth0 egress.
func SetNetem(s *state.LanState, ghostName string, cfg state.NetemConfig) error {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return err
	}

	err = withNetNS(g.NetNS, func() error {
		eth0, err := netlink.LinkByName(g.PeerVeth)
		if err != nil {
			return fmt.Errorf("find %s in %s: %w", g.PeerVeth, g.NetNS, err)
		}

		qAttrs := netlink.QdiscAttrs{
			LinkIndex: eth0.Attrs().Index,
			Handle:    netlink.MakeHandle(1, 0),
			Parent:    netlink.HANDLE_ROOT,
		}
		nAttrs := netlink.NetemQdiscAttrs{
			Limit:       1000,
			Latency:     cfg.DelayMs * 1000,  // ms -> us
			Jitter:      cfg.JitterMs * 1000, // ms -> us
			Loss:        float32(cfg.LossPct),
			CorruptProb: float32(cfg.CorruptPct),
			Duplicate:   float32(cfg.DuplicatePct),
			Rate64:      cfg.RateKbps * 1000 / 8, // kbps -> bytes/sec
		}

		qdisc := netlink.NewNetem(qAttrs, nAttrs)
		if err := netlink.QdiscReplace(qdisc); err != nil {
			return fmt.Errorf("apply netem on %s: %w", ghostName, err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	cfgCopy := cfg
	g.Netem = &cfgCopy
	return state.Save(s)
}

// ClearNetem removes any active netem qdisc from a ghost's eth0 interface.
func ClearNetem(s *state.LanState, ghostName string) error {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return err
	}

	err = withNetNS(g.NetNS, func() error {
		eth0, err := netlink.LinkByName(g.PeerVeth)
		if err != nil {
			return fmt.Errorf("find %s in %s: %w", g.PeerVeth, g.NetNS, err)
		}
		qdiscs, err := netlink.QdiscList(eth0)
		if err != nil {
			return fmt.Errorf("list qdiscs on %s: %w", ghostName, err)
		}
		for _, q := range qdiscs {
			if q.Type() == "netem" {
				if err := netlink.QdiscDel(q); err != nil {
					return fmt.Errorf("delete netem on %s: %w", ghostName, err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	g.Netem = nil
	return state.Save(s)
}

// GhostStats reads live interface counters for a ghost's eth0.
func GhostStats(g *state.Ghost) (*IfaceStats, error) {
	var stats IfaceStats
	err := withNetNS(g.NetNS, func() error {
		eth0, err := netlink.LinkByName(g.PeerVeth)
		if err != nil {
			return err
		}
		if st := eth0.Attrs().Statistics; st != nil {
			stats = IfaceStats{
				RxBytes:   st.RxBytes,
				TxBytes:   st.TxBytes,
				RxPackets: st.RxPackets,
				TxPackets: st.TxPackets,
				RxDropped: st.RxDropped,
				TxDropped: st.TxDropped,
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &stats, nil
}
