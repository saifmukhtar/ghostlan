package net

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func buildDummyUDPPacket() []byte {
	pkt := make([]byte, 14+20+8)
	binary.BigEndian.PutUint16(pkt[12:14], ethTypeIPv4)
	pkt[14] = 0x45 // IPv4, IHL=5
	binary.BigEndian.PutUint16(pkt[16:18], 28)
	pkt[23] = ipProtoUDP
	copy(pkt[26:30], []byte{10, 99, 0, 11})
	copy(pkt[30:34], []byte{10, 99, 0, 12})
	binary.BigEndian.PutUint16(pkt[34:36], 5000)
	binary.BigEndian.PutUint16(pkt[36:38], 7960)
	binary.BigEndian.PutUint16(pkt[38:40], 8)
	return pkt
}

func TestWriteAndInspectPcap(t *testing.T) {
	pcapPath := filepath.Join(t.TempDir(), "test.pcap")
	f, err := os.Create(pcapPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePcapGlobalHeader(f); err != nil {
		t.Fatal(err)
	}
	pkt := buildDummyUDPPacket()
	if err := writePcapPacket(f, time.Now(), pkt); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	res, err := InspectPcap(pcapPath, "udp port 7960", 10)
	if err != nil {
		t.Fatalf("InspectPcap failed: %v", err)
	}
	if res.Packets != 1 || res.UDP != 1 || res.TCP != 0 {
		t.Fatalf("unexpected inspect counts: %+v", res)
	}
}
