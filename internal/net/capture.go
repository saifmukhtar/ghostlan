package net

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/saifmukhtar/ghostlan/internal/state"
	"golang.org/x/sys/unix"
)

const (
	pcapMagic       = 0xa1b2c3d4
	pcapSnaplen     = 65535
	pcapLinkEth     = 1
	ethHeaderLen    = 14
	ethTypeIPv4     = 0x0800
	ipProtoICMP     = 1
	ipProtoTCP      = 6
	ipProtoUDP      = 17
)

// CaptureResult summarizes a completed packet capture on a ghost's host veth.
type CaptureResult struct {
	PcapPath    string `json:"pcap_path"`
	Packets     int    `json:"packets"`
	Bytes       uint64 `json:"bytes"`
	TCP         int    `json:"tcp"`
	UDP         int    `json:"udp"`
	ICMP        int    `json:"icmp"`
	DurationSec int    `json:"duration_sec"`
}

// InspectResult holds summary counts and decoded packet lines from a .pcap file.
type InspectResult struct {
	PcapPath string   `json:"pcap_path"`
	Packets  int      `json:"packets"`
	Bytes    uint64   `json:"bytes"`
	TCP      int      `json:"tcp"`
	UDP      int      `json:"udp"`
	ICMP     int      `json:"icmp"`
	Lines    []string `json:"lines,omitempty"`
}

func htons(v uint16) uint16 {
	return (v<<8)&0xff00 | (v>>8)&0x00ff
}

func writePcapGlobalHeader(w io.Writer) error {
	var hdr [24]byte
	binary.LittleEndian.PutUint32(hdr[0:4], pcapMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], 2)  // version major
	binary.LittleEndian.PutUint16(hdr[6:8], 4)  // version minor
	binary.LittleEndian.PutUint32(hdr[16:20], pcapSnaplen)
	binary.LittleEndian.PutUint32(hdr[20:24], pcapLinkEth)
	_, err := w.Write(hdr[:])
	return err
}

func writePcapPacket(w io.Writer, ts time.Time, pkt []byte) error {
	var rec [16]byte
	binary.LittleEndian.PutUint32(rec[0:4], uint32(ts.Unix()))
	binary.LittleEndian.PutUint32(rec[4:8], uint32(ts.Nanosecond()/1000))
	incl := uint32(len(pkt))
	if incl > pcapSnaplen {
		incl = pcapSnaplen
	}
	binary.LittleEndian.PutUint32(rec[8:12], incl)
	binary.LittleEndian.PutUint32(rec[12:16], uint32(len(pkt)))
	if _, err := w.Write(rec[:]); err != nil {
		return err
	}
	_, err := w.Write(pkt[:incl])
	return err
}

func classifyEthernetIPv4(pkt []byte, res *CaptureResult) {
	if len(pkt) < ethHeaderLen+20 {
		return
	}
	if binary.BigEndian.Uint16(pkt[12:14]) != ethTypeIPv4 {
		return
	}
	switch pkt[ethHeaderLen+9] {
	case ipProtoTCP:
		res.TCP++
	case ipProtoUDP:
		res.UDP++
	case ipProtoICMP:
		res.ICMP++
	}
}

// CaptureGhost captures live packets on the ghost's host-side veth into a standard .pcap file.
func CaptureGhost(s *state.LanState, ghostName, outPath string, durationSec, maxPackets int) (CaptureResult, error) {
	g, err := s.Ghost(ghostName)
	if err != nil {
		return CaptureResult{}, err
	}
	if durationSec <= 0 {
		durationSec = 5
	}
	if maxPackets <= 0 {
		maxPackets = 2000
	}
	if outPath == "" {
		outPath = filepath.Join(g.HomeDir, "logs", fmt.Sprintf("capture-%d.pcap", time.Now().UnixMilli()))
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return CaptureResult{}, fmt.Errorf("create capture dir: %w", err)
	}

	iface, err := net.InterfaceByName(g.HostVeth)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("lookup host veth %s: %w", g.HostVeth, err)
	}

	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, int(htons(unix.ETH_P_ALL)))
	if err != nil {
		return CaptureResult{}, fmt.Errorf("open AF_PACKET socket (requires cap_net_raw): %w", err)
	}
	defer unix.Close(fd)

	sa := &unix.SockaddrLinklayer{
		Protocol: htons(unix.ETH_P_ALL),
		Ifindex:  iface.Index,
	}
	if err := unix.Bind(fd, sa); err != nil {
		return CaptureResult{}, fmt.Errorf("bind AF_PACKET to %s: %w", g.HostVeth, err)
	}

	tv := unix.Timeval{Sec: 0, Usec: 200000} // 200ms read timeout so deadline is responsive
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)

	f, err := os.Create(outPath)
	if err != nil {
		return CaptureResult{}, fmt.Errorf("create pcap %s: %w", outPath, err)
	}
	defer f.Close()

	if err := writePcapGlobalHeader(f); err != nil {
		return CaptureResult{}, fmt.Errorf("write pcap header: %w", err)
	}

	res := CaptureResult{
		PcapPath:    outPath,
		DurationSec: durationSec,
	}
	buf := make([]byte, pcapSnaplen)
	deadline := time.Now().Add(time.Duration(durationSec) * time.Second)

	for time.Now().Before(deadline) && res.Packets < maxPackets {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			if err == unix.EAGAIN || err == unix.EWOULDBLOCK || err == unix.EINTR {
				continue
			}
			return res, fmt.Errorf("recvfrom: %w", err)
		}
		if n <= 0 {
			continue
		}
		pkt := buf[:n]
		if err := writePcapPacket(f, time.Now(), pkt); err != nil {
			return res, fmt.Errorf("write packet: %w", err)
		}
		res.Packets++
		res.Bytes += uint64(n)
		classifyEthernetIPv4(pkt, &res)
	}

	return res, nil
}

// InspectPcap summarizes a .pcap file in pure Go and optionally decodes packets via tcpdump -r.
func InspectPcap(pcapPath, filter string, limit int) (InspectResult, error) {
	if limit <= 0 {
		limit = 50
	}
	f, err := os.Open(pcapPath)
	if err != nil {
		return InspectResult{}, fmt.Errorf("open pcap %s: %w", pcapPath, err)
	}
	defer f.Close()

	var ghdr [24]byte
	if _, err := io.ReadFull(f, ghdr[:]); err != nil {
		return InspectResult{}, fmt.Errorf("read pcap header: %w", err)
	}
	magic := binary.LittleEndian.Uint32(ghdr[0:4])
	if magic != pcapMagic {
		return InspectResult{}, fmt.Errorf("unsupported pcap magic 0x%x (expected little-endian 0x%x)", magic, pcapMagic)
	}

	var capRes CaptureResult
	var phdr [16]byte
	pktBuf := make([]byte, pcapSnaplen)
	for {
		_, err := io.ReadFull(f, phdr[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			return InspectResult{}, fmt.Errorf("read packet header: %w", err)
		}
		incl := binary.LittleEndian.Uint32(phdr[8:12])
		orig := binary.LittleEndian.Uint32(phdr[12:16])
		if incl > pcapSnaplen {
			return InspectResult{}, fmt.Errorf("packet length %d exceeds snaplen %d", incl, pcapSnaplen)
		}
		if _, err := io.ReadFull(f, pktBuf[:incl]); err != nil {
			return InspectResult{}, fmt.Errorf("read packet data: %w", err)
		}
		capRes.Packets++
		capRes.Bytes += uint64(orig)
		classifyEthernetIPv4(pktBuf[:incl], &capRes)
	}

	out := InspectResult{
		PcapPath: pcapPath,
		Packets:  capRes.Packets,
		Bytes:    capRes.Bytes,
		TCP:      capRes.TCP,
		UDP:      capRes.UDP,
		ICMP:     capRes.ICMP,
	}

	if _, err := exec.LookPath("tcpdump"); err == nil {
		args := []string{"-nn", "-r", pcapPath, "-c", strconv.Itoa(limit)}
		if strings.TrimSpace(filter) != "" {
			args = append(args, strings.Fields(filter)...)
		}
		raw, tdErr := exec.Command("tcpdump", args...).CombinedOutput()
		text := strings.TrimSpace(string(raw))
		if tdErr != nil && text != "" {
			return out, fmt.Errorf("tcpdump -r: %w (%s)", tdErr, text)
		}
		if text != "" {
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "reading from file ") {
					continue
				}
				out.Lines = append(out.Lines, line)
			}
		}
	}

	return out, nil
}
