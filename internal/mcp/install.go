package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ClientTarget describes a known MCP client configuration file.
type ClientTarget struct {
	Name       string
	ConfigPath string
	RequireFile bool // true if the file itself must already exist (e.g. ~/.claude.json)
}

// InstallResult reports the outcome for a single MCP client config.
type InstallResult struct {
	Client string
	Path   string
	Status string // "updated", "created", "skipped", "error"
	Detail string
}

// DefaultClients returns known Linux MCP client config targets for homeDir.
func DefaultClients(homeDir string) []ClientTarget {
	return []ClientTarget{
		{Name: "Antigravity", ConfigPath: filepath.Join(homeDir, ".gemini", "config", "mcp_config.json"), RequireFile: true},
		{Name: "Antigravity (legacy)", ConfigPath: filepath.Join(homeDir, ".gemini", "antigravity", "mcp_config.json")},
		{Name: "Claude Code", ConfigPath: filepath.Join(homeDir, ".claude.json"), RequireFile: true},
		{Name: "Claude Desktop", ConfigPath: filepath.Join(homeDir, ".config", "Claude", "claude_desktop_config.json")},
		{Name: "Cursor", ConfigPath: filepath.Join(homeDir, ".cursor", "mcp.json")},
		{Name: "Windsurf", ConfigPath: filepath.Join(homeDir, ".codeium", "windsurf", "mcp_config.json")},
	}
}

// InstallClients registers ghostlan in all detected MCP client configs.
func InstallClients(clients []ClientTarget, binPath string) []InstallResult {
	results := make([]InstallResult, 0, len(clients))
	for _, c := range clients {
		results = append(results, installOne(c, binPath))
	}
	return results
}

func installOne(c ClientTarget, binPath string) InstallResult {
	info, err := os.Stat(c.ConfigPath)
	fileExists := err == nil
	if c.RequireFile && !fileExists {
		return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: "skipped", Detail: "config file not found"}
	}
	if !fileExists {
		if _, dirErr := os.Stat(filepath.Dir(c.ConfigPath)); dirErr != nil {
			return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: "skipped", Detail: "client directory not found"}
		}
	}

	root := make(map[string]any)
	perm := os.FileMode(0o644)
	if fileExists {
		perm = info.Mode().Perm()
		raw, err := os.ReadFile(c.ConfigPath)
		if err != nil {
			return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: "error", Detail: err.Error()}
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &root); err != nil {
				return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: "error", Detail: fmt.Sprintf("invalid JSON: %v", err)}
			}
		}
		_ = os.WriteFile(c.ConfigPath+".bak", raw, perm)
	}

	servers, ok := root["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		servers = make(map[string]any)
	}
	servers["ghostlan"] = map[string]any{
		"command": binPath,
		"args":    []string{"mcp"},
	}
	root["mcpServers"] = servers

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: "error", Detail: err.Error()}
	}
	encoded = append(encoded, '\n')

	tmp := c.ConfigPath + ".tmp"
	if err := os.WriteFile(tmp, encoded, perm); err != nil {
		return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: "error", Detail: err.Error()}
	}
	if err := os.Rename(tmp, c.ConfigPath); err != nil {
		_ = os.Remove(tmp)
		return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: "error", Detail: err.Error()}
	}

	status := "created"
	if fileExists {
		status = "updated"
	}
	return InstallResult{Client: c.Name, Path: c.ConfigPath, Status: status}
}
