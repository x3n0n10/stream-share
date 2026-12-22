package config

import "testing"

func TestApplyPassThroughOff(t *testing.T) {
	c := &ProxyConfig{CatchupEnabled: true, FailoverKey: "k", ProviderMaxConnections: 2}
	c.ApplyPassThrough()
	if !c.CatchupEnabled || c.FailoverKey != "k" || c.ProviderMaxConnections != 2 {
		t.Fatal("config changed with switch off")
	}
}

func TestApplyPassThroughOn(t *testing.T) {
	c := &ProxyConfig{PassThrough: true, CatchupEnabled: true, ErrorSlateEnabled: true, RadioCardEnabled: true, RadioCardPreferRadioBrowser: true,
		VODCacheEnabled: true, FailoverInstances: "a", FailoverKey: "k",
		StreamTechProbeEnabled: true, DiscordBotToken: "t", ProviderMaxConnections: 2}
	c.ApplyPassThrough()
	if c.CatchupEnabled || c.ErrorSlateEnabled || c.RadioCardEnabled || c.RadioCardPreferRadioBrowser || c.VODCacheEnabled || c.FailoverInstances != "" ||
		c.FailoverKey != "" || c.StreamTechProbeEnabled || c.DiscordBotToken != "" || c.ProviderMaxConnections != -1 {
		t.Fatalf("not all features off: %+v", c)
	}
}
