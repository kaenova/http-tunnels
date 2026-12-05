package client

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
	"time"

	"github.com/kaenova/http-tunnels/internal/protocol"
)

// ReconnectConfig holds reconnect settings
type ReconnectConfig struct {
	Enabled        bool
	InitialDelayMs int
	MaxDelayMs     int
	Multiplier     float64
	MaxRetries     int
	Jitter         bool
}

// DefaultReconnectConfig returns default reconnect settings
func DefaultReconnectConfig() ReconnectConfig {
	return ReconnectConfig{
		Enabled:        true,
		InitialDelayMs: 1000,
		MaxDelayMs:     60000,
		Multiplier:     2.0,
		MaxRetries:     0, // unlimited
		Jitter:         true,
	}
}

func reconnectConfig(server *protocol.ReconnectConfig) ReconnectConfig {
	cfg := DefaultReconnectConfig()
	if server == nil {
		return cfg
	}
	cfg.Enabled = server.GetEnabled()
	cfg.MaxRetries = int(server.GetMaxRetries())
	cfg.Jitter = server.GetJitter()
	if delay := server.GetInitialDelayMs(); delay > 0 {
		cfg.InitialDelayMs = int(delay)
	}
	if delay := server.GetMaxDelayMs(); delay > 0 {
		cfg.MaxDelayMs = int(delay)
	}
	if multiplier := server.GetMultiplier(); multiplier >= 1 {
		cfg.Multiplier = multiplier
	}
	return cfg
}

func (c *tunnelClient) reconnect(ctx context.Context, registration *createTunnelResponse, cfg ReconnectConfig, disconnectErr error) (*protocol.Connection, ReconnectConfig, error) {
	fmt.Fprintln(os.Stderr, "[http-tunnels] websocket disconnected")
	log.Printf("Tunnel websocket disconnected: %v", disconnectErr)
	lastErr := disconnectErr
	for attempt := 0; cfg.ShouldRetry(attempt); attempt++ {
		delay := cfg.CalculateDelay(attempt)
		log.Printf("Reconnecting tunnel %s in %s (attempt %d)", registration.Domain, delay, attempt+1)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, cfg, ctx.Err()
		case <-timer.C:
		}
		ws, nextCfg, err := c.connectAndRegister(ctx, registration)
		if err == nil {
			return ws, nextCfg, nil
		}
		if errors.Is(err, errRegistrationRejected) {
			return nil, cfg, err
		}
		log.Printf("Tunnel reconnect failed: %v", err)
		lastErr = err
	}
	if !cfg.Enabled {
		return nil, cfg, disconnectErr
	}
	return nil, cfg, fmt.Errorf("reconnect attempts exhausted: %w", lastErr)
}

// CalculateDelay computes the reconnect delay for a given attempt
func (c ReconnectConfig) CalculateDelay(attempt int) time.Duration {
	if !c.Enabled {
		return 0
	}
	if c.MaxRetries > 0 && attempt >= c.MaxRetries {
		return 0
	}

	base := float64(c.InitialDelayMs) * math.Pow(c.Multiplier, float64(attempt))
	if base > float64(c.MaxDelayMs) {
		base = float64(c.MaxDelayMs)
	}

	if c.Jitter {
		jitter := 0.5 + rand.Float64()*0.5
		base = base * jitter
	}

	return time.Duration(base) * time.Millisecond
}

// ShouldRetry returns true if another reconnect attempt should be made
func (c ReconnectConfig) ShouldRetry(attempt int) bool {
	if !c.Enabled {
		return false
	}
	if c.MaxRetries > 0 && attempt >= c.MaxRetries {
		return false
	}
	return true
}
