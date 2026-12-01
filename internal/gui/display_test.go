package gui

import (
	"os/exec"
	"testing"
)

func TestNormalizeScreen(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", DefaultScreen, false},
		{"1280x720", "1280x720x24", false},
		{"1920x1080x24", "1920x1080x24", false},
		{"bad", "", true},
		{"100x100x", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeScreen(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("NormalizeScreen(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeScreen(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestStartDisplayWithXAuth(t *testing.T) {
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Skip("Xvfb not installed")
	}
	if _, err := exec.LookPath("xauth"); err != nil {
		t.Skip("xauth not installed")
	}
	if _, err := exec.LookPath("xdotool"); err != nil {
		t.Skip("xdotool not installed")
	}

	dir := t.TempDir()
	display, authPath, pid, err := StartDisplay(dir, "640x480")
	if err != nil {
		t.Fatalf("StartDisplay failed: %v", err)
	}
	defer StopDisplay(pid, display)

	// With XAUTHORITY: should succeed
	cmd := exec.Command("xdotool", "getdisplaygeometry")
	cmd.Env = []string{"DISPLAY=" + display, "XAUTHORITY=" + authPath}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("xdotool with XAUTHORITY failed: %v (%s)", err, string(out))
	}

	// Without XAUTHORITY: must be rejected by Xvfb -auth
	unauth := exec.Command("xdotool", "getdisplaygeometry")
	unauth.Env = []string{"DISPLAY=" + display}
	if err := unauth.Run(); err == nil {
		t.Fatalf("expected xdotool without XAUTHORITY to be rejected")
	}
}
