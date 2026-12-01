package doctor

import "testing"

func TestRunDoctor(t *testing.T) {
	rep := Run()
	if len(rep.Checks) == 0 {
		t.Fatalf("expected non-empty doctor checks")
	}
	seen := make(map[string]bool)
	for _, c := range rep.Checks {
		seen[c.Name] = true
		if c.Status != "ok" && c.Status != "warn" && c.Status != "missing" {
			t.Errorf("unexpected status %q for %s", c.Status, c.Name)
		}
	}
	for _, req := range []string{"capabilities", "Xvfb", "xauth", "xdotool", "import", "pipewire", "pactl"} {
		if !seen[req] {
			t.Errorf("expected check %q in report", req)
		}
	}
}
