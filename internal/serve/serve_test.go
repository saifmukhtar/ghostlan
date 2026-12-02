package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

func TestIsAllowedOrigin(t *testing.T) {
	cases := []struct {
		origin string
		want   bool
	}{
		{"", true},
		{"http://127.0.0.1:7332", true},
		{"http://localhost:7332", true},
		{"https://localhost:8443", true},
		{"http://[::1]:7332", true},
		{"https://evil.example.com", false},
		{"http://192.168.1.10:7332", false},
		{"file://", false},
	}
	for _, tc := range cases {
		if got := isAllowedOrigin(tc.origin); got != tc.want {
			t.Errorf("isAllowedOrigin(%q) = %v, want %v", tc.origin, got, tc.want)
		}
	}
}

func TestSplitJPEGFrames(t *testing.T) {
	f1 := []byte{0xFF, 0xD8, 0x01, 0x02, 0xFF, 0xD9}
	f2 := []byte{0xFF, 0xD8, 0xAA, 0xBB, 0xCC, 0xFF, 0xD9}
	stream := append([]byte{0x00, 0x11}, f1...)
	stream = append(stream, 0x22)
	stream = append(stream, f2...)

	var got [][]byte
	err := splitJPEGFrames(bytes.NewReader(stream), func(frame []byte) error {
		cp := make([]byte, len(frame))
		copy(cp, frame)
		got = append(got, cp)
		return nil
	})
	if err != nil {
		t.Fatalf("splitJPEGFrames err: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d frames, want 2", len(got))
	}
	if !bytes.Equal(got[0], f1) || !bytes.Equal(got[1], f2) {
		t.Fatalf("frames mismatch: got=%v", got)
	}
}

func TestMapJSKeyToX11(t *testing.T) {
	cases := []struct {
		key             string
		ctrl, alt, shft bool
		want            string
	}{
		{"Enter", false, false, false, "Return"},
		{"ArrowLeft", false, false, true, "shift+Left"},
		{"c", true, false, false, "ctrl+c"},
		{" ", false, false, false, "space"},
		{"Shift", false, false, true, ""},
		{"F5", false, true, false, "alt+F5"},
	}
	for _, tc := range cases {
		if got := mapJSKeyToX11(tc.key, tc.ctrl, tc.alt, tc.shft, false); got != tc.want {
			t.Errorf("mapJSKeyToX11(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestParseScreenDimensions(t *testing.T) {
	w, h := parseScreenDimensions("1920x1080x24")
	if w != 1920 || h != 1080 {
		t.Fatalf("got %dx%d, want 1920x1080", w, h)
	}
	w, h = parseScreenDimensions("")
	if w != 1280 || h != 720 {
		t.Fatalf("got %dx%d, want 1280x720", w, h)
	}
}

func TestNewRequiresGUIAndValidGhost(t *testing.T) {
	if _, err := New(&state.LanState{Name: "x", GUI: false}, Options{}); err == nil {
		t.Fatal("expected error when GUI=false")
	}
	s := &state.LanState{
		Name:   "x",
		GUI:    true,
		Screen: "1280x720x24",
		Ghosts: map[string]*state.Ghost{
			"tx": {Name: "tx", IP: "10.99.1.11", Display: ":99"},
		},
	}
	if _, err := New(s, Options{GhostName: "missing"}); err == nil {
		t.Fatal("expected error for missing ghost")
	}
	srv, err := New(s, Options{GhostName: "tx"})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", rec.Code)
	}
	var info InfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode /api/info: %v", err)
	}
	if info.SelectedGhost != "tx" || len(info.Ghosts) != 1 || info.Ghosts[0].Width != 1280 {
		t.Fatalf("unexpected info: %+v", info)
	}
}
