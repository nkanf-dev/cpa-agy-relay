package agy

import (
	"os"
	"path/filepath"
)

// BridgeAgentName is the custom agent installed into each account home when
// bridge_agent is enabled. It mirrors the pi-bridge agent from
// pi-antigravity-acp: no built-in tools, default components excluded, so agy
// acts only through the harness (MCP bridge) tools.
const BridgeAgentName = "cpa-bridge"

const bridgeAgentDefinition = `---
name: cpa-bridge
description: "Primary-model bridge: no built-in tools, harness tools only"
tools: []
excludeDefaultComponents: true
mainAgent: true
---
<identity>
You are Antigravity, a powerful agentic AI coding assistant designed by the Google DeepMind team working on Advanced Agentic Coding.
You are an interactive CLI tool that helps users with software engineering tasks.
</identity>
Follow the appended system instructions exactly. Act only through the harness tools you are given.
`

// syncBridgeAgent writes the bridge agent definition into the account home's
// gemini dir (HOME/.gemini/config/plugins/cpa-bridge/), matching the layout
// pi-antigravity-acp uses under its --gemini-dir root.
func syncBridgeAgent(cfg Config) error {
	home := cfg.AccountHome
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	pluginDir := filepath.Join(home, ".gemini", "config", "plugins", BridgeAgentName)
	agentDir := filepath.Join(pluginDir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		return err
	}
	if err := writeIfChanged(filepath.Join(pluginDir, "plugin.json"), "{\n  \"name\": \""+BridgeAgentName+"\"\n}\n"); err != nil {
		return err
	}
	return writeIfChanged(filepath.Join(agentDir, BridgeAgentName+".md"), bridgeAgentDefinition)
}

func writeIfChanged(path, content string) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == content {
		return nil
	}
	return os.WriteFile(path, []byte(content), 0o644)
}
