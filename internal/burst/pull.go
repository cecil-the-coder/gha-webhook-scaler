package burst

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/cecil-the-coder/gha-webhook-scaler/internal/github"
)

// ServeRunnerConfig is POST /v1/runner-config. Each VM the controller created
// gets its one JIT config here, once.
//
// Order of checks (the first failure decides the reply):
//  1. Bearer instance identity token, verified by the verifier of the cloud
//     that issued it (401). With several providers the token's shape picks
//     the verifier (TokenRecognizer); exactly one must claim it.
//  2. Instance name matches a pool prefix (403), and that pool runs on the
//     provider whose verifier vouched for the VM (403): a VM of one cloud
//     can never claim a pool or VM name of another.
//  3. The VM is pending in that pool (403), and not yet issued (409). The claim
//     is saved before minting.
//  4. Mint the JIT config for the VM's target. On failure the claim is released
//     and the reply is 502, so the VM may ask again.
//
// The reply is {"encoded_jit_config": "..."} and nothing else. The token and
// the config are never logged.
func (c *Controller) ServeRunnerConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		c.reply(w, "", "", "", "method_not_allowed", http.StatusMethodNotAllowed)
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		c.reply(w, "", "", "", "unauthenticated", http.StatusUnauthorized)
		return
	}
	prov, verify := c.verifierFor(tok)
	if verify == nil {
		c.reply(w, "", "", "", "unauthenticated", http.StatusUnauthorized)
		return
	}
	id, err := verify.Verify(r.Context(), tok)
	if err != nil {
		// The error names the failed check only, never the token.
		c.log.Info("identity_rejected_reason", "provider", prov, "reason", err.Error())
		c.reply(w, prov, "", "", "identity_rejected", http.StatusUnauthorized)
		return
	}
	name := id.InstanceName
	pool, ok := c.cfg.PoolFor(name)
	if !ok {
		c.reply(w, prov, "", "", "unknown_pool", http.StatusForbidden)
		return
	}
	if want := c.cfg.ProviderOf(pool); want != prov {
		c.log.Info("identity_rejected_reason", "provider", prov, "reason", "pool "+pool.Name+" runs on "+want)
		c.reply(w, prov, pool.Name, name, "provider_mismatch", http.StatusForbidden)
		return
	}
	if c.cfg.DryRun {
		c.reply(w, prov, pool.Name, name, "dry_run", http.StatusServiceUnavailable)
		return
	}
	t, err := c.reg.Claim(pool.Name, name)
	switch {
	case errors.Is(err, errIssued):
		c.reply(w, prov, pool.Name, name, "already_issued", http.StatusConflict)
		return
	case errors.Is(err, errNotPending):
		c.reply(w, prov, pool.Name, name, "not_pending", http.StatusForbidden)
		return
	case err != nil:
		c.reply(w, prov, pool.Name, name, "state_error", http.StatusInternalServerError)
		return
	}
	var group int64 = 1
	if oc := c.owners[t.Owner]; oc != nil && t.Repo == "" && oc.RunnerGroupID > 0 {
		group = oc.RunnerGroupID
	}
	scope := github.RunnerScope{Owner: t.Owner, Repo: t.Repo}
	enc, err := c.forge.MintJIT(r.Context(), scope, name, c.runnerLabels(pool, t.Owner), group)
	if err != nil {
		_ = c.reg.Release(pool.Name, name)
		c.log.Error("mint_failed", "provider", prov, "pool", pool.Name, "instance", name, "target", t.String(), "err", err)
		c.reply(w, prov, pool.Name, name, "mint_failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"encoded_jit_config": enc})
	c.bump(func(s *Status) { s.ConfigsIssued++ })
	c.log.Info("runner_config", "outcome", "issued", "provider", prov, "pool", pool.Name, "instance", name,
		"target", t.String(), "status", http.StatusOK)
}

// TokenRecognizer is implemented by identity verifiers that can tell their
// own cloud's token format from others' without verifying it (a GCE identity
// token is a JWT; an AWS one is base64 JSON). It only routes a token; the
// verifier still checks it, and the pool's provider must match afterwards.
type TokenRecognizer interface {
	Recognizes(token string) bool
}

// verifierFor returns the verifier for tok and its provider. With one
// verifier it is always that one. With several, exactly one must recognise
// the token; otherwise there is none.
func (c *Controller) verifierFor(tok string) (string, IdentityVerifier) {
	if len(c.verifiers) == 1 {
		for prov, v := range c.verifiers {
			return prov, v
		}
	}
	found, foundProv := IdentityVerifier(nil), ""
	for prov, v := range c.verifiers {
		if tr, ok := v.(TokenRecognizer); ok && tr.Recognizes(tok) {
			if found != nil {
				return "", nil // ambiguous
			}
			found, foundProv = v, prov
		}
	}
	return foundProv, found
}

// reply logs the request's one line and sends the status text only.
func (c *Controller) reply(w http.ResponseWriter, provider, pool, instance, outcome string, code int) {
	c.log.Info("runner_config", "outcome", outcome, "provider", provider, "pool", pool, "instance", instance, "status", code)
	http.Error(w, http.StatusText(code), code)
}
