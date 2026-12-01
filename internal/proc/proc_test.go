package proc

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/saifmukhtar/ghostlan/internal/state"
)

func TestReadLogsFilteredAndWaitLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "proc-1.log")
	content := "info: booting\ndebug: frame 1\nopenavx: connected to Gaming PC\ndebug: frame 2\n"
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &state.LanState{
		Name: "test",
		Ghosts: map[string]*state.Ghost{
			"rx": {
				Name: "rx",
				Procs: map[string]*state.Proc{
					"proc-1": {ID: "proc-1", LogFile: logPath},
				},
			},
		},
	}

	res, err := ReadLogsFiltered(s, "rx", "proc-1", 0, 1, "openavx")
	if err != nil {
		t.Fatalf("ReadLogsFiltered failed: %v", err)
	}
	if res.TotalLines != 4 || res.MatchedLines != 1 {
		t.Fatalf("unexpected counts: %+v", res)
	}
	if res.Content != "openavx: connected to Gaming PC" {
		t.Fatalf("unexpected content: %q", res.Content)
	}

	wres, err := WaitLog(context.Background(), s, "rx", "proc-1", "connected to '?(Gaming PC)'?", 0, time.Second)
	if err != nil {
		t.Fatalf("WaitLog failed: %v", err)
	}
	if wres.LineNumber != 3 {
		t.Fatalf("expected line 3, got %d", wres.LineNumber)
	}
}
