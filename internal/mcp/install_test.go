package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallClientsPreservesExisting(t *testing.T) {
	tmpDir := t.TempDir()
	cursorDir := filepath.Join(tmpDir, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cursorCfg := filepath.Join(cursorDir, "mcp.json")
	orig := `{"otherKey": true, "mcpServers": {"existing": {"command": "foo"}}}`
	if err := os.WriteFile(cursorCfg, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	clients := []ClientTarget{
		{Name: "Cursor", ConfigPath: cursorCfg},
		{Name: "Missing", ConfigPath: filepath.Join(tmpDir, "missing", "mcp.json")},
	}
	res := InstallClients(clients, "/usr/local/bin/ghostlan")
	if res[0].Status != "updated" {
		t.Fatalf("expected updated, got %+v", res[0])
	}
	if res[1].Status != "skipped" {
		t.Fatalf("expected skipped, got %+v", res[1])
	}

	data, err := os.ReadFile(cursorCfg)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["otherKey"] != true {
		t.Errorf("expected otherKey to be preserved")
	}
	servers := parsed["mcpServers"].(map[string]any)
	if _, ok := servers["existing"]; !ok {
		t.Errorf("expected existing server to be preserved")
	}
	if _, ok := servers["ghostlan"]; !ok {
		t.Errorf("expected ghostlan server to be added")
	}
}
