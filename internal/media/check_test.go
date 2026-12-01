package media

import "testing"

func TestParseVolumeDetect(t *testing.T) {
	sample := `
[Parsed_volumedetect_0 @ 0x55] n_samples: 96000
[Parsed_volumedetect_0 @ 0x55] mean_volume: -18.4 dB
[Parsed_volumedetect_0 @ 0x55] max_volume: -3.2 dB
`
	meanDB, maxDB, err := parseVolumeDetect(sample)
	if err != nil {
		t.Fatalf("parseVolumeDetect failed: %v", err)
	}
	if meanDB != -18.4 || maxDB != -3.2 {
		t.Fatalf("unexpected values: mean=%.1f max=%.1f", meanDB, maxDB)
	}
}
