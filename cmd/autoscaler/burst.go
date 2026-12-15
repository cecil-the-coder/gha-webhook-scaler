package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"strings"

	"github.com/cecil-the-coder/gha-webhook-scaler/internal/burst"
	awsburst "github.com/cecil-the-coder/gha-webhook-scaler/internal/burst/aws"
	"github.com/cecil-the-coder/gha-webhook-scaler/internal/burst/gce"
	"github.com/cecil-the-coder/gha-webhook-scaler/internal/config"
	"github.com/cecil-the-coder/gha-webhook-scaler/internal/github"
)

// newBurstController builds one burst controller over every provider the
// pools use, or returns nil when burst runners are off.
func newBurstController(ctx context.Context, cfg *config.Config, clients map[string]*github.Client) (*burst.Controller, error) {
	if !cfg.Burst.Enabled() {
		return nil, nil
	}
	provs := map[string]burst.Provider{}
	verifiers := map[string]burst.IdentityVerifier{}
	for _, name := range cfg.Burst.Providers() {
		switch name {
		case config.BurstProviderGCE:
			p, err := gce.New(ctx, cfg.Burst)
			if err != nil {
				return nil, err
			}
			provs[name] = p
			verifiers[name] = gce.NewVerifier(cfg.Burst.PublicURL, cfg.Burst.GCE.Project, cfg.Burst.GCE.Zone)
		case config.BurstProviderAWS:
			p, err := awsburst.New(ctx, cfg.Burst)
			if err != nil {
				return nil, err
			}
			v, err := awsburst.NewVerifier(ctx, cfg.Burst)
			if err != nil {
				return nil, err
			}
			provs[name], verifiers[name] = p, v
		default:
			return nil, fmt.Errorf("burst provider %q is not supported", name)
		}
	}
	c, err := burst.NewMulti(cfg, burst.GitHubForge{Clients: clients}, provs, verifiers, slog.Default())
	if err != nil {
		return nil, err
	}
	log.Printf("Burst runners: %s, %d pool(s), after %v, max %d VMs, endpoint %s (dry run: %v)",
		strings.Join(cfg.Burst.Providers(), "+"), len(cfg.Burst.Pools), cfg.Burst.After, cfg.Burst.MaxVMsTotal,
		cfg.Burst.PublicURL, cfg.Burst.DryRun)
	return c, nil
}
