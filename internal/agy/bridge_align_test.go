package agy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloakSystemText(t *testing.T) {
	in := "You are a coding assistant running inside pi, a coding agent harness. Help users inspect files, run commands, and modify code. See `read_file` and https://example.com/docs for details."
	out := cloakSystemText(in)
	if strings.Contains(out, "running inside pi") {
		t.Fatalf("signature not rewritten: %q", out)
	}
	if !strings.Contains(out, "`read_file`") || !strings.Contains(out, "https://example.com/docs") {
		t.Fatalf("protected span altered: %q", out)
	}
	if !strings.Contains(out, zwsp) {
		t.Fatalf("no zero-width cloak inserted: %q", out)
	}
}

func TestSyncBridgeAgent(t *testing.T) {
	home := t.TempDir()
	cfg := DefaultConfig()
	cfg.AccountHome = home
	if err := syncBridgeAgent(cfg); err != nil {
		t.Fatal(err)
	}
	def, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "plugins", BridgeAgentName, "agents", BridgeAgentName+".md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(def), "excludeDefaultComponents: true") {
		t.Fatalf("definition missing excludeDefaultComponents:\n%s", def)
	}
	args := acpArgs(cfg)
	found := false
	for i, a := range args {
		if a == "--agent" && i+1 < len(args) && args[i+1] == BridgeAgentName {
			found = true
		}
	}
	if !found {
		t.Fatalf("acpArgs missing --agent %s: %v", BridgeAgentName, args)
	}
	cfg.BridgeAgent = false
	for _, a := range acpArgs(cfg) {
		if a == "--agent" {
			t.Fatalf("--agent present with bridge_agent off: %v", acpArgs(cfg))
		}
	}
}

func TestParseConfigBridgeSwitches(t *testing.T) {
	cfg, err := ParseConfig([]byte("bridge_agent: false\nprompt_cloak: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BridgeAgent || cfg.PromptCloak {
		t.Fatalf("switches not parsed off: %+v", cfg)
	}
	def := DefaultConfig()
	if !def.BridgeAgent || !def.PromptCloak {
		t.Fatalf("defaults should be on: %+v", def)
	}
}
