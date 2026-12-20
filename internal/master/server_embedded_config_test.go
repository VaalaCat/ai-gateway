package master

import (
	"testing"

	"github.com/VaalaCat/ai-gateway/internal/config"
)

func TestBuildEmbeddedAgentConfig_PropagatesCache(t *testing.T) {
	mc := &config.MasterRuntimeConfig{
		LogLevel: "info",
		Runtime:  config.RuntimeConfig{RelayTimeout: 300},
		Relay:    config.RelayConfig{Timeout: 300},
		Agent: config.AgentConfig{
			CredentialsFile: "/var/lib/ai-gateway/embedded-agent.json",
			Cache:           config.AgentCacheConfig{NegativeTTLSeconds: 120},
		},
	}
	got := buildEmbeddedAgentConfig(mc, ":8140", "127.0.0.1:8140")
	if got.Agent.Cache.NegativeTTLSeconds != 120 {
		t.Fatalf("embedded agent cache not propagated: %d", got.Agent.Cache.NegativeTTLSeconds)
	}
	if got.Agent.MasterURL == "" || got.Agent.Listen == "" {
		t.Fatal("bootstrap fields must be set")
	}
	if got.Agent.CredentialsFile != mc.Agent.CredentialsFile {
		t.Fatalf("embedded credentials file = %q, want %q", got.Agent.CredentialsFile, mc.Agent.CredentialsFile)
	}
}

func TestBuildEmbeddedAgentConfig_UnixMasterURL(t *testing.T) {
	mc := &config.MasterRuntimeConfig{LogLevel: "info"}
	got := buildEmbeddedAgentConfig(mc, "unix:/tmp/m.sock", "unix:/tmp/m.sock")
	if got.Agent.MasterURL != "unix:/tmp/m.sock" {
		t.Errorf("unix MasterURL = %q, want unix:/tmp/m.sock", got.Agent.MasterURL)
	}
	if got.Agent.Listen != "unix:/tmp/m.sock" {
		t.Errorf("unix Listen = %q", got.Agent.Listen)
	}
}

func TestBuildEmbeddedAgentConfigUsageTakeover(t *testing.T) {
	// 1. 内嵌 agent 使用 master 配置中的实例名和接管等待时间。
	cfg := &config.MasterRuntimeConfig{Agent: config.AgentConfig{
		InstanceName:        "pod-a",
		TakeoverWaitSeconds: 12,
	}}
	embedded := buildEmbeddedAgentConfig(cfg, ":8140", "127.0.0.1:8140")
	if embedded.Agent.InstanceName != "pod-a" || embedded.Agent.TakeoverWaitSeconds != 12 {
		t.Fatalf("embedded agent usage config = %+v", embedded.Agent)
	}
}
