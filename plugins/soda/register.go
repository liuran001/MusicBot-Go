package soda

import (
	"context"
	"fmt"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/config"
	logpkg "github.com/liuran001/MusicBot-Go/bot/logger"
	platformplugins "github.com/liuran001/MusicBot-Go/bot/platform/plugins"
)

func init() {
	if err := platformplugins.Register("soda", buildContribution); err != nil {
		panic(err)
	}
}

func buildContribution(cfg *config.Config, logger *logpkg.Logger) (*platformplugins.Contribution, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config required")
	}
	timeoutSec := cfg.GetPluginInt("soda", "timeout")
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	client := NewClient("", time.Duration(timeoutSec)*time.Second, logger)
	client.loadLogin(func(key string) string { return cfg.GetPluginString("soda", key) })
	// The page is served by the same Worker as the Kugou one, so its settings do.
	relayURL, relaySecret := cfg.GetPluginString("soda", "verification_relay_url"), cfg.GetPluginString("soda", "verification_relay_secret")
	if relayURL == "" && relaySecret == "" {
		relayURL, relaySecret = cfg.GetPluginString("kugou", "verification_relay_url"), cfg.GetPluginString("kugou", "verification_relay_secret")
	}
	relay, err := newSodaVerifyRelay(relayURL, relaySecret)
	if err != nil {
		return nil, err
	}
	client.verifyRelay = relay
	client.persistFunc = func(pairs map[string]string) error {
		return cfg.PersistPluginConfig("soda", pairs)
	}
	if err := client.SetAPIProxy(cfg.ResolveAPIProxyConfig("soda")); err != nil {
		return nil, err
	}
	go client.restoreLogin(context.Background())
	return &platformplugins.Contribution{Platform: NewPlatform(client)}, nil
}
