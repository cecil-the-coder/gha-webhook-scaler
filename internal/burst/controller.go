package burst

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cecil-the-coder/gha-webhook-scaler/internal/config"
	"github.com/cecil-the-coder/gha-webhook-scaler/internal/github"
)

const (
	// createBackoff pauses creates in every pool of a provider after a
	// capacity failure there: vCPU quota is project- or account-wide, so that
	// provider's other pools would fail too. Other providers' pools go on.
	createBackoff = 2 * time.Minute
	// defaultWakeGap allows at most one wake-triggered tick per 3 s, so a
	// webhook flood cannot burn the GitHub API budget.
	defaultWakeGap = 3 * time.Second
	// minSaturation is the least time an owner stays "saturated" after the
	// primary runtime reports it at capacity.
	minSaturation = 2 * time.Minute
	// deleteGrace is how long a deleted VM may still be listed before it
	// counts again (a delete that silently failed is then retried).
	deleteGrace = 10 * time.Minute
)

// Controller reconciles burst VMs against the GitHub queue, one tick at a time.
// One controller owns every pool, on every provider, so no two loops ever
// race for the same queued job.
type Controller struct {
	cfg       config.BurstConfig
	owners    map[string]*config.OwnerConfig
	forge     Forge
	provs     map[string]Provider         // provider name -> provider
	provNames []string                    // providers the pools use, sorted
	verifiers map[string]IdentityVerifier // provider name -> verifier of its VMs
	reg       *Registry
	budget    *Budget
	log       *slog.Logger
	now       func() time.Time

	mu         sync.Mutex           // guards active, saturated, ownerTypes and status
	active     map[string]time.Time // owner/repo -> last activity
	saturated  map[string]time.Time // owner -> saturated until
	ownerTypes map[string]github.OwnerType
	status     Status

	// Below: touched by the tick goroutine only.
	seenBusy     map[string]bool
	lastTick     time.Time
	turn         int
	lastOutcome  map[string]string
	unconfirmed  map[string]unconfirmedVM
	backoffUntil map[string]time.Time // provider -> creates paused until
	deleting     map[string]time.Time // VMs we asked to delete; the provider lists them a while longer
	listedPrev   map[string]listedVM  // pool VMs the last successful listing of their provider showed
	foreign      map[string]bool      // VMs listed by a provider other than their pool's (reported once)

	wake    chan struct{}
	wakeGap time.Duration
}

type unconfirmedVM struct {
	pool   string
	target Target
	since  time.Time
}

// Status is a snapshot for /metrics.
type Status struct {
	// Provider is BURST_PROVIDER (the default), or the providers in use,
	// comma-separated, when it is unset.
	Provider       string               `json:"provider"`
	Providers      []string             `json:"providers"`
	Ordered        bool                 `json:"ordered"` // pools filled in priority order (see config.BurstConfig.Ordered)
	PoolProviders  map[string]string    `json:"pool_providers"`
	DryRun         bool                 `json:"dry_run"`
	LastTick       time.Time            `json:"last_tick"`
	VMsByPool      map[string]int       `json:"vms_by_pool"`
	VMsByProvider  map[string]int       `json:"vms_by_provider"`
	Pending        int                  `json:"pending"`
	WaitingJobs    int                  `json:"waiting_jobs_eligible"`
	BudgetUsedH    float64              `json:"budget_used_hours"`
	BudgetCapH     float64              `json:"budget_cap_hours"`
	BackoffUntil   *time.Time           `json:"create_backoff_until,omitempty"` // the latest of BackoffByProv
	BackoffByProv  map[string]time.Time `json:"create_backoff_until_by_provider,omitempty"`
	ListFailed     []string             `json:"list_failed_providers,omitempty"` // providers whose listing failed last tick
	VMsCreated     int                  `json:"vms_created_total"`
	VMsDeleted     int                  `json:"vms_deleted_total"`
	VMsVanished    int                  `json:"vms_vanished_total"`
	CreateFailures int                  `json:"create_failures_total"`
	ConfigsIssued  int                  `json:"configs_issued_total"`
}

// New builds a controller for a config whose pools all use one provider.
// See NewMulti.
func New(cfg *config.Config, forge Forge, prov Provider, verify IdentityVerifier, log *slog.Logger) (*Controller, error) {
	names := cfg.Burst.Providers()
	if len(names) != 1 {
		return nil, fmt.Errorf("burst pools use %d providers %v; build the controller with NewMulti", len(names), names)
	}
	verifiers := map[string]IdentityVerifier{}
	if verify != nil {
		verifiers[names[0]] = verify
	}
	return NewMulti(cfg, forge, map[string]Provider{names[0]: prov}, verifiers, log)
}

// NewMulti builds a controller over one Provider (and IdentityVerifier) per
// provider the pools use. It loads (or starts) the registry and budget in
// cfg.Burst.StateDir. A registry saved by a single-provider version is
// adopted: its pools are taken to be on BURST_PROVIDER.
func NewMulti(cfg *config.Config, forge Forge, provs map[string]Provider, verifiers map[string]IdentityVerifier, log *slog.Logger) (*Controller, error) {
	if log == nil {
		log = slog.Default()
	}
	bc := cfg.Burst
	names := bc.Providers()
	for _, n := range names {
		if provs[n] == nil {
			return nil, fmt.Errorf("burst provider %s is used by pools %v but was not set up", n, poolsOn(bc, n))
		}
	}
	if err := os.MkdirAll(bc.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("burst state dir: %w", err)
	}
	reg, err := LoadRegistry(bc.StateDir)
	if err != nil {
		return nil, fmt.Errorf("burst registry: %w", err)
	}
	poolProv := make(map[string]string, len(bc.Pools))
	for _, p := range bc.Pools {
		poolProv[p.Name] = bc.ProviderOf(p)
	}
	l := log.With("component", "burst")
	dropped, err := reg.AdoptProviders(poolProv, bc.Provider)
	if err != nil {
		return nil, fmt.Errorf("burst registry: %w", err)
	}
	for pool, vms := range dropped {
		l.Warn("registry_provider_changed", "pool", pool, "provider", poolProv[pool], "dropped_pending", len(vms),
			"vms", strings.Join(vms, ","))
	}
	bud, err := loadBudget(bc.StateDir)
	if err != nil {
		return nil, fmt.Errorf("burst budget: %w", err)
	}
	vs := map[string]IdentityVerifier{}
	for n, v := range verifiers {
		if v != nil {
			vs[n] = v
		}
	}
	shown := bc.Provider
	if shown == "" {
		shown = strings.Join(names, ",")
	}
	return &Controller{
		cfg: bc, owners: cfg.Owners, forge: forge, provs: provs, provNames: names, verifiers: vs, reg: reg, budget: bud,
		log: l, now: time.Now,
		active: map[string]time.Time{}, saturated: map[string]time.Time{}, ownerTypes: map[string]github.OwnerType{},
		seenBusy: map[string]bool{}, lastOutcome: map[string]string{}, unconfirmed: map[string]unconfirmedVM{}, deleting: map[string]time.Time{},
		backoffUntil: map[string]time.Time{}, listedPrev: map[string]listedVM{}, foreign: map[string]bool{},
		wake: make(chan struct{}, 1), wakeGap: defaultWakeGap,
		status: Status{Provider: shown, Providers: names, Ordered: bc.Ordered(), PoolProviders: poolProv,
			DryRun: bc.DryRun, BudgetCapH: bc.MaxVMHoursPerDay},
	}, nil
}

func poolsOn(bc config.BurstConfig, provider string) []string {
	var out []string
	for _, p := range bc.Pools {
		if bc.ProviderOf(p) == provider {
			out = append(out, p.Name)
		}
	}
	return out
}

// providerOfPool returns the provider of the pool named pool, or "".
func (c *Controller) providerOfPool(pool string) string { return c.cfg.PoolProvider(pool) }

// providerOfVM returns the provider of the pool whose prefix name has, or "".
func (c *Controller) providerOfVM(name string) string {
	if p, ok := c.cfg.PoolFor(name); ok {
		return c.cfg.ProviderOf(p)
	}
	return ""
}

// Wake asks for a tick now. It never blocks; wakes merge.
func (c *Controller) Wake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Controller) ownerOf(repoFullName string) (*config.OwnerConfig, string, bool) {
	owner, repo, ok := strings.Cut(repoFullName, "/")
	if !ok || owner == "" || repo == "" {
		return nil, "", false
	}
	oc := c.owners[owner]
	if oc == nil || !oc.Burst || !oc.IsRepoAllowed(repoFullName) {
		return nil, "", false
	}
	return oc, repo, true
}

// NoteJob records that repoFullName has a job waiting (from a webhook or the
// scanner), so the next ticks poll it, and wakes the loop.
func (c *Controller) NoteJob(repoFullName string) {
	if _, _, ok := c.ownerOf(repoFullName); !ok {
		return
	}
	c.mu.Lock()
	c.active[repoFullName] = c.now()
	c.mu.Unlock()
	c.Wake()
}

// Saturated is called by the primary runtime when owner is at its runner cap:
// that owner's waiting jobs count for burst at once, without BURST_AFTER.
func (c *Controller) Saturated(owner, repoFullName string) {
	if oc := c.owners[owner]; oc == nil || !oc.Burst {
		return
	}
	hold := max(2*c.cfg.PollInterval, minSaturation)
	c.mu.Lock()
	c.saturated[owner] = c.now().Add(hold)
	c.mu.Unlock()
	c.NoteJob(repoFullName)
}

// Status returns a snapshot for /metrics.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.status
	s.VMsByPool = maps.Clone(c.status.VMsByPool)
	s.VMsByProvider = maps.Clone(c.status.VMsByProvider)
	s.BackoffByProv = maps.Clone(c.status.BackoffByProv)
	s.PoolProviders = maps.Clone(c.status.PoolProviders)
	s.Providers = slices.Clone(c.status.Providers)
	s.ListFailed = slices.Clone(c.status.ListFailed)
	return s
}

// Run ticks every PollInterval until ctx ends, and after Wake (at most one
// wake-triggered tick per wakeGap). Ticks never overlap.
func (c *Controller) Run(ctx context.Context) {
	t := time.NewTicker(c.cfg.PollInterval)
	defer t.Stop()
	c.log.Info("burst_start", "provider", c.status.Provider, "providers", strings.Join(c.provNames, ","),
		"pools", len(c.cfg.Pools), "ordered", c.cfg.Ordered(), "dry_run", c.cfg.DryRun)
	for {
		started := time.Now()
		if err := c.Tick(ctx); err != nil {
			c.log.Error("tick_failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.wake:
			if wait := c.wakeGap - time.Since(started); wait > 0 {
				d := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					d.Stop()
					return
				case <-t.C:
				case <-d.C:
				}
				d.Stop()
			}
		}
	}
}

// vm is one listed VM in a pool, with the target it was created for.
type vm struct {
	Instance
	target Target
	known  bool // target known from the registry
}

// waiting is one eligible job, resolved to its target.
type waiting struct {
	target Target
	labels []string
}

// pollRepos returns the repos to read this tick: single-repo owners always,
// others while they had activity within ActiveWindow.
func (c *Controller) pollRepos(now time.Time) []string {
	set := map[string]bool{}
	for _, oc := range c.owners {
		if oc.Burst && !oc.AllRepos && oc.RepoName != "" {
			set[oc.Owner+"/"+oc.RepoName] = true
		}
		if oc.Burst {
			for _, r := range oc.BurstRepos {
				if full := oc.Owner + "/" + r; oc.IsRepoAllowed(full) {
					set[full] = true
				}
			}
		}
	}
	c.mu.Lock()
	for repo, at := range c.active {
		if now.Sub(at) > c.cfg.ActiveWindow {
			delete(c.active, repo)
			continue
		}
		set[repo] = true
	}
	c.mu.Unlock()
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}

func (c *Controller) isSaturated(owner string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.Before(c.saturated[owner])
}

// targetFor returns where a runner for owner/repo must register: the org, or
// the repo for user accounts. The owner type is looked up once and cached.
func (c *Controller) targetFor(ctx context.Context, owner, repo string) (Target, error) {
	c.mu.Lock()
	typ, ok := c.ownerTypes[owner]
	c.mu.Unlock()
	if !ok {
		var err error
		if typ, err = c.forge.OwnerType(ctx, owner); err != nil {
			return Target{}, err
		}
		c.mu.Lock()
		c.ownerTypes[owner] = typ
		c.mu.Unlock()
	}
	if typ == github.OwnerOrganization {
		return Target{Owner: owner}, nil
	}
	return Target{Owner: owner, Repo: repo}, nil
}

func (t Target) scope() github.RunnerScope { return github.RunnerScope{Owner: t.Owner, Repo: t.Repo} }

func (c *Controller) runnerLabels(p config.BurstPool, owner string) []string {
	var extra []string
	if oc := c.owners[owner]; oc != nil {
		extra = oc.RunnerLabels
	}
	return p.RunnerLabels(extra)
}

func (c *Controller) queuedFor(jobs []waiting, t Target, p config.BurstPool) int {
	have := c.runnerLabels(p, t.Owner)
	n := 0
	for _, j := range jobs {
		if j.target == t && canRun(j.labels, have) {
			n++
		}
	}
	return n
}

// Tick runs one reconcile pass over every pool.
func (c *Controller) Tick(ctx context.Context) error {
	now := c.now()

	// 1. Waiting jobs that burst should take.
	var jobs []waiting
	readOK := 0
	repos := c.pollRepos(now)
	for _, full := range repos {
		oc, repo, ok := c.ownerOf(full)
		if !ok {
			continue
		}
		t, err := c.targetFor(ctx, oc.Owner, repo)
		if err != nil {
			c.log.Warn("tick_api_partial", "api", "owner_type", "owner", oc.Owner, "err", err)
			continue
		}
		got, err := c.forge.WaitingJobs(ctx, oc.Owner, repo)
		if err != nil {
			c.log.Warn("tick_api_partial", "api", "waiting_jobs", "repo", full, "err", err)
			continue
		}
		readOK++
		sat := c.isSaturated(oc.Owner, now)
		for _, j := range got {
			if sat || c.cfg.After <= 0 || (!j.CreatedAt.IsZero() && now.Sub(j.CreatedAt) >= c.cfg.After) {
				jobs = append(jobs, waiting{target: t, labels: j.Labels})
			}
		}
	}
	if len(repos) > 0 && readOK == 0 {
		return fmt.Errorf("no repository queue could be read")
	}

	// 2. The VMs of every provider, sorted into pools and resolved to their
	// targets. With one provider a failed listing fails the tick, as before.
	// With several, that provider's pools sit this tick out (no creates, no
	// deletes, no vanish checks) and its VMs count as last listed, so the
	// other providers still work and the caps still hold.
	listOK := map[string]bool{}
	listed := map[string]bool{}
	type provInstance struct {
		Instance
		provider string
	}
	var all []provInstance
	var listErr error
	for _, pr := range c.provNames {
		got, err := c.provs[pr].List(ctx)
		if err != nil {
			if len(c.provNames) == 1 {
				return fmt.Errorf("list VMs: %w", err)
			}
			c.log.Warn("list_failed", "provider", pr, "err", err)
			listErr = errors.Join(listErr, fmt.Errorf("%s: %w", pr, err))
			continue
		}
		listOK[pr] = true
		for _, in := range got {
			listed[in.Name] = true
			all = append(all, provInstance{in, pr})
		}
	}
	if len(listOK) == 0 {
		return fmt.Errorf("list VMs: %w", listErr)
	}
	c.noteVanished(now, listed, listOK)
	for name, at := range c.deleting {
		if pr := c.providerOfVM(name); pr != "" && !listOK[pr] {
			continue // not listed this tick: unknown
		}
		if !listed[name] || now.Sub(at) > deleteGrace {
			delete(c.deleting, name)
		}
	}
	byPool := map[string][]vm{}
	total := 0
	provTotal := map[string]int{}
	scopes := map[Target]bool{}
	foreign := map[string]bool{}
	for _, in := range all {
		p, ok := c.cfg.PoolFor(in.Name)
		if !ok {
			continue
		}
		if want := c.cfg.ProviderOf(p); want != in.provider {
			// Our label and a pool's prefix, but the wrong cloud (a pool moved
			// to another provider, or a name collision). Not ours to manage.
			foreign[in.Name] = true
			if !c.foreign[in.Name] {
				c.log.Warn("vm_foreign_provider", "vm", in.Name, "pool", p.Name, "pool_provider", want, "listed_by", in.provider)
			}
			continue
		}
		if _, gone := c.deleting[in.Name]; gone {
			continue // already being deleted: neither active nor deleted again
		}
		c.listedPrev[in.Name] = listedVM{pool: p.Name, created: in.Created}
		t, known := c.reg.TargetOf(p.Name, in.Name)
		byPool[p.Name] = append(byPool[p.Name], vm{Instance: in.Instance, target: t, known: known})
		total++
		provTotal[in.provider]++
		if known {
			scopes[t] = true
		}
	}
	c.foreign = foreign
	// VMs of a provider that could not be listed: the ones it listed last,
	// plus the ones created since (pending in the registry), so the caps
	// still hold during its outage.
	held := map[string][]string{} // pool -> VM names
	for _, p := range c.cfg.Pools {
		pr := c.cfg.ProviderOf(p)
		if listOK[pr] {
			continue
		}
		names := map[string]bool{}
		for name, prev := range c.listedPrev {
			if prev.pool == p.Name {
				names[name] = true
			}
		}
		for _, name := range c.reg.PendingIn(p.Name) {
			if _, unconf := c.unconfirmed[name]; !unconf {
				names[name] = true
			}
		}
		for name := range names {
			if _, gone := c.deleting[name]; gone {
				continue
			}
			held[p.Name] = append(held[p.Name], name)
			total++
			provTotal[pr]++
		}
	}

	// 3. Runner state, per scope that has VMs.
	runnerIn := map[Target]map[string]bool{} // scope -> runner name -> busy
	anyRunner := map[string]bool{}           // all scopes read: name -> busy
	for t := range scopes {
		rs, err := c.forge.Runners(ctx, t.scope())
		if err != nil {
			c.log.Warn("tick_api_partial", "api", "runners", "scope", t.String(), "err", err)
			continue
		}
		m := make(map[string]bool, len(rs))
		for _, r := range rs {
			m[r.Name] = r.Busy
			anyRunner[r.Name] = r.Busy
		}
		runnerIn[t] = m
	}

	if !c.lastTick.IsZero() {
		c.budget.Accrue(now, now.Sub(c.lastTick), total)
	}
	c.lastTick = now

	// 4. Reconcile each pool. Deletes first, then creates within the caps.
	next := make(map[string]bool, total)
	room := max(c.cfg.MaxVMsTotal-total, 0) // combined room; deletes free none this tick
	provRoom := make(map[string]int, len(c.provNames))
	for _, pr := range c.provNames {
		provRoom[pr] = math.MaxInt
		if limit := c.cfg.ProviderMaxVMs(pr); limit > 0 {
			provRoom[pr] = max(limit-provTotal[pr], 0)
		}
	}
	rc := reconcileInput{now: now, jobs: jobs, runnerIn: runnerIn, anyRunner: anyRunner, next: next,
		timeouts: Timeouts{Idle: c.cfg.IdleTimeout, Boot: c.cfg.BootTimeout, MaxAge: c.cfg.MaxVMAge}}
	var runs []*poolRun
	if c.cfg.Ordered() {
		for _, p := range c.cfg.PoolsByPriority() {
			runs = append(runs, c.reconcilePool(ctx, rc, p, byPool[p.Name], held[p.Name], listOK))
		}
		c.scaleOrdered(ctx, now, jobs, runs, &room, provRoom)
	} else {
		for _, p := range rotate(c.cfg.Pools, c.turn) {
			r := c.reconcilePool(ctx, rc, p, byPool[p.Name], held[p.Name], listOK)
			c.scalePool(ctx, now, jobs, r, &room, provRoom)
			runs = append(runs, r)
		}
	}
	vmsByPool := make(map[string]int, len(runs))
	vmsByProvider := make(map[string]int, len(c.provNames))
	for _, r := range runs {
		vmsByPool[r.p.Name] = r.active
		vmsByProvider[r.provider] += r.active
	}
	c.turn++
	c.seenBusy = next
	if err := c.budget.Save(); err != nil {
		c.log.Error("budget_save_failed", "err", err)
	}

	c.mu.Lock()
	c.status.LastTick = now
	c.status.VMsByPool = vmsByPool
	c.status.VMsByProvider = vmsByProvider
	c.status.Pending = c.reg.PendingCount()
	c.status.WaitingJobs = len(jobs)
	c.status.BudgetUsedH = c.budget.Used
	c.status.BackoffUntil = nil
	c.status.BackoffByProv = nil
	for pr, until := range c.backoffUntil {
		if !now.Before(until) {
			continue
		}
		if c.status.BackoffByProv == nil {
			c.status.BackoffByProv = map[string]time.Time{}
		}
		c.status.BackoffByProv[pr] = until
		if c.status.BackoffUntil == nil || until.After(*c.status.BackoffUntil) {
			u := until
			c.status.BackoffUntil = &u
		}
	}
	c.status.ListFailed = nil
	for _, pr := range c.provNames {
		if !listOK[pr] {
			c.status.ListFailed = append(c.status.ListFailed, pr)
		}
	}
	c.mu.Unlock()
	return nil
}

// poolRun is one pool's state during a tick.
type poolRun struct {
	p        config.BurstPool
	provider string
	active   int            // live VMs, plus unconfirmed creates
	pending  map[Target]int // VMs that have not run a job yet, per target
	planned  int            // dry run: creates that would have happened this tick
	stop     string         // why this pool takes no more creates this tick ("" = open)
}

type reconcileInput struct {
	now       time.Time
	jobs      []waiting
	runnerIn  map[Target]map[string]bool
	anyRunner map[string]bool
	next      map[string]bool // seenBusy for the next tick, filled in
	timeouts  Timeouts
}

// reconcilePool deletes the pool's VMs that are done and counts the rest.
// held are the pool's VMs as last listed when its provider could not be
// listed this tick: they count, keep their state and are left alone.
func (c *Controller) reconcilePool(ctx context.Context, in reconcileInput, p config.BurstPool, vms []vm, held []string, listOK map[string]bool) *poolRun {
	r := &poolRun{p: p, provider: c.cfg.ProviderOf(p), pending: map[Target]int{}}
	if !listOK[r.provider] {
		r.stop = "list_failed"
		r.active = len(held)
		for _, name := range held {
			in.next[name] = c.seenBusy[name]
			// A held VM that has not run a job yet still covers one of its
			// target's jobs, as it would if listed; otherwise the job would
			// fail over and get a second VM in another cloud.
			if t, known := c.reg.TargetOf(p.Name, name); known && !c.seenBusy[name] {
				r.pending[t]++
			}
		}
		for _, u := range c.unconfirmed {
			if u.pool == p.Name {
				r.active++
				r.pending[u.target]++
			}
		}
		return r
	}
	for _, v := range vms {
		var busy, registered, stateKnown bool
		if m, ok := in.runnerIn[v.target]; ok && v.known {
			busy, registered = m[v.Name]
			stateKnown = true
		} else if b, ok := in.anyRunner[v.Name]; ok {
			busy, registered, stateKnown = b, true, true
		}
		queued := 0
		if v.known {
			queued = c.queuedFor(in.jobs, v.target, p)
		}
		st := VMState{
			Running: v.Running, Age: in.now.Sub(v.Created), Registered: registered,
			Busy: busy, SeenBusy: c.seenBusy[v.Name], Known: stateKnown,
		}
		if reason := DeleteReason(st, queued, in.timeouts); reason != "" && c.deleteVM(ctx, p.Name, v.Name, reason) {
			continue
		}
		seen := c.seenBusy[v.Name] || busy
		in.next[v.Name] = seen
		r.active++
		if !seen && v.known {
			r.pending[v.target]++
		}
	}
	for t, n := range c.unconfirmedIn(in.now, p.Name, vms) {
		r.active += n
		r.pending[t] += n
	}
	return r
}

// scalePool is the unordered mode (one provider, no priorities): each pool
// decides for every target on its own, as single-provider versions did. A job
// that fits several pools can start one VM in each; the rotation makes a
// different pool go first each tick when the combined cap binds.
func (c *Controller) scalePool(ctx context.Context, now time.Time, jobs []waiting, r *poolRun, room *int, provRoom map[string]int) {
	p := r.p
	for _, t := range targetsOf(jobs) {
		avail := min(*room, provRoom[r.provider])
		queued := c.queuedFor(jobs, t, p)
		maxHere := min(p.MaxVMs, r.active+avail)
		n, reason := Decide(ScaleInput{
			Queued: queued, Pending: r.pending[t], Active: r.active, MaxConcurrent: maxHere,
			BudgetOK: c.budget.OK(now, c.cfg.MaxVMHoursPerDay),
		})
		if n > 0 && now.Before(c.backoffUntil[r.provider]) {
			n, reason = 0, "create_backoff"
		}
		c.logDecision(r, t, reason, n, queued)
		n = min(n, avail)
		for i := 0; i < n && !c.cfg.DryRun; i++ {
			created, more := c.createVM(ctx, p, t)
			if created {
				r.active++
				r.pending[t]++
				*room--
				provRoom[r.provider]--
			}
			if !more {
				break
			}
		}
	}
}

// scaleOrdered is the ordered mode (several providers, or priorities set).
// Each waiting job is counted for one pool only, so it gets at most one VM
// across all clouds:
//
//  1. Pending VMs (not yet busy) cover the jobs they can take. Jobs that fit
//     fewer pools are covered first, so a flexible job is not covered by the
//     only VM a picky job could use.
//  2. Each job left over goes to the first pool, by priority, that can take
//     it and is open: its provider is not in capacity backoff, and the pool,
//     provider and total caps and the budget allow one more VM. A pool that
//     is not open is skipped for the next matching pool: that is the
//     failover. A create that fails moves the job on to the next pool within
//     the same tick and closes the failed pool for the rest of the tick.
func (c *Controller) scaleOrdered(ctx context.Context, now time.Time, jobs []waiting, runs []*poolRun, room *int, provRoom map[string]int) {
	for _, t := range targetsOf(jobs) {
		var matches [][]*poolRun // per job of t: the pools that can take it, by priority
		queued := map[*poolRun]int{}
		for _, j := range jobs {
			if j.target != t {
				continue
			}
			var m []*poolRun
			for _, r := range runs {
				if canRun(j.labels, c.runnerLabels(r.p, t.Owner)) {
					m = append(m, r)
					queued[r]++
				}
			}
			if len(m) > 0 {
				matches = append(matches, m)
			}
		}

		left := make(map[*poolRun]int, len(runs))
		for _, r := range runs {
			left[r] = r.pending[t]
		}
		order := make([]int, len(matches))
		for i := range order {
			order[i] = i
		}
		slices.SortStableFunc(order, func(a, b int) int { return len(matches[a]) - len(matches[b]) })
		covered := make([]bool, len(matches))
		for _, i := range order {
			for _, r := range matches[i] {
				if left[r] > 0 {
					left[r]--
					covered[i] = true
					break
				}
			}
		}

		wanted := map[*poolRun]int{}
		skipped := map[*poolRun]string{}
		for i, m := range matches {
			if covered[i] {
				continue
			}
			var from *poolRun
			fromWhy := ""
			for _, r := range m {
				if why := c.closed(now, r, *room, provRoom); why != "" {
					if skipped[r] == "" {
						skipped[r] = why
					}
					if from == nil {
						from, fromWhy = r, why
					}
					continue
				}
				wanted[r]++
				if from != nil {
					c.log.Info("failover", "target", t.String(), "from_pool", from.p.Name, "from_provider", from.provider,
						"reason", fromWhy, "to_pool", r.p.Name, "to_provider", r.provider, "dry_run", c.cfg.DryRun)
				}
				if c.cfg.DryRun {
					r.planned++
					*room--
					provRoom[r.provider]--
					break
				}
				created, more := c.createVM(ctx, r.p, t)
				if created {
					r.active++
					r.pending[t]++
					*room--
					provRoom[r.provider]--
				}
				switch {
				case created && !more:
					r.stop = "create_unconfirmed" // slow provider: no more creates there this tick
				case !created:
					r.stop = "create_failed"
				}
				if created {
					break
				}
				if from == nil {
					from, fromWhy = r, "create_failed"
				}
			}
		}

		for _, r := range runs {
			reason := "no_backlog"
			switch {
			case wanted[r] > 0:
				reason = "scale_up"
			case skipped[r] != "":
				reason = skipped[r]
			case queued[r] > 0:
				reason = "covered" // by pending VMs, or taken by a pool tried first
			}
			c.logDecision(r, t, reason, wanted[r], queued[r])
		}
	}
}

// closed returns why pool r cannot take one more VM now, or "".
func (c *Controller) closed(now time.Time, r *poolRun, room int, provRoom map[string]int) string {
	switch {
	case now.Before(c.backoffUntil[r.provider]):
		return "create_backoff"
	case r.stop != "":
		return r.stop
	case r.active+r.planned >= r.p.MaxVMs:
		return "cap_concurrent"
	case provRoom[r.provider] <= 0:
		return "cap_provider"
	case room <= 0:
		return "cap_concurrent"
	case !c.budget.OK(now, c.cfg.MaxVMHoursPerDay):
		return "cap_budget"
	}
	return ""
}

// logDecision logs a pool+target decision when it creates or its reason changed.
func (c *Controller) logDecision(r *poolRun, t Target, reason string, wanted, queued int) {
	key := r.p.Name + "|" + t.String()
	if wanted > 0 || reason != c.lastOutcome[key] {
		c.log.Info("decision", "provider", r.provider, "pool", r.p.Name, "target", t.String(), "reason", reason, "wanted", wanted,
			"queued", queued, "active", r.active, "pending", r.pending[t], "max_vms", r.p.MaxVMs,
			"budget_used_h", c.budget.Used, "dry_run", c.cfg.DryRun)
	}
	c.lastOutcome[key] = reason
}

// createVM creates one VM for target t in pool p. created says whether the VM
// may exist (and so counts toward caps); more says whether to keep creating
// this tick.
func (c *Controller) createVM(ctx context.Context, p config.BurstPool, t Target) (created, more bool) {
	pr := c.cfg.ProviderOf(p)
	name, err := newVMName(p.Prefix)
	if err != nil {
		c.log.Error("create_failed", "provider", pr, "pool", p.Name, "err", err)
		return false, false
	}
	if err := c.reg.AddPending(p.Name, name, t); err != nil {
		c.log.Error("create_failed", "provider", pr, "pool", p.Name, "vm", name, "err", err)
		return false, false
	}
	err = c.provs[pr].Create(ctx, p, name)
	switch {
	case err == nil:
		c.log.Info("create", "provider", pr, "pool", p.Name, "vm", name, "target", t.String(), "confirmed", true)
		c.bump(func(s *Status) { s.VMsCreated++ })
		return true, true
	case errors.Is(err, ErrOutcomeUnknown):
		c.unconfirmed[name] = unconfirmedVM{pool: p.Name, target: t, since: c.now()}
		c.log.Warn("create_unconfirmed", "provider", pr, "pool", p.Name, "vm", name, "target", t.String(), "err", err)
		c.bump(func(s *Status) { s.VMsCreated++ })
		return true, false // slow provider: no more creates this tick
	}
	c.log.Error("create_failed", "provider", pr, "pool", p.Name, "vm", name, "target", t.String(), "err", err)
	c.bump(func(s *Status) { s.CreateFailures++ })
	if ferr := c.reg.Forget(p.Name, name); ferr != nil {
		c.log.Error("registry_failed", "provider", pr, "pool", p.Name, "vm", name, "err", ferr)
	}
	code := capacityCode(err)
	if code == "" {
		return false, true
	}
	if until := c.now().Add(createBackoff); until.After(c.backoffUntil[pr]) {
		c.backoffUntil[pr] = until
	}
	c.log.Warn("create_backoff", "provider", pr, "reason", code, "pools", strings.Join(poolsOn(c.cfg, pr), ","),
		"until", c.backoffUntil[pr].UTC().Format(time.RFC3339))
	return false, false
}

func (c *Controller) deleteVM(ctx context.Context, pool, name, reason string) bool {
	pr := c.providerOfPool(pool)
	if c.cfg.DryRun {
		c.log.Info("decision", "provider", pr, "pool", pool, "vm", name, "reason", reason, "dry_run", true, "would_delete", true)
		return false
	}
	if err := c.provs[pr].Delete(ctx, name); err != nil {
		c.log.Error("delete_failed", "provider", pr, "pool", pool, "vm", name, "reason", reason, "err", err)
		return false
	}
	if err := c.reg.Forget(pool, name); err != nil {
		c.log.Error("registry_failed", "provider", pr, "pool", pool, "vm", name, "err", err)
	}
	c.deleting[name] = c.now()
	c.bump(func(s *Status) { s.VMsDeleted++ })
	c.log.Info("delete", "provider", pr, "pool", pool, "vm", name, "reason", reason)
	return true
}

// listedVM is what noteVanished needs of a VM the previous tick listed.
type listedVM struct {
	pool    string
	created time.Time
}

// noteVanished logs and forgets each pool VM the previous tick listed that the provider no
// longer lists although the scaler never asked to delete it. On GCE spot VMs are created with
// instanceTerminationAction=DELETE, so a preemption looks exactly like this: the VM is simply
// gone, with no not_running state for a tick to see. A VM that stops itself (the bootstrap
// powers off when its runner exits) stays listed as TERMINATED and is reaped as not_running
// instead, so the two causes stay apart. busy says whether its runner was last seen running a
// job, i.e. whether a job was lost with it. Without this the VM left no log line and its
// registry pending entry stayed forever.
//
// Only VMs whose provider was listed this tick are checked: a failed listing
// says nothing about a VM.
func (c *Controller) noteVanished(now time.Time, listed, listOK map[string]bool) {
	for name, prev := range c.listedPrev {
		pr := c.providerOfPool(prev.pool)
		if listed[name] || (pr != "" && !listOK[pr]) {
			continue
		}
		delete(c.listedPrev, name)
		if _, ours := c.deleting[name]; ours {
			continue // our own delete finished
		}
		c.log.Warn("vm_vanished", "provider", pr, "pool", prev.pool, "vm", name,
			"age", now.Sub(prev.created).Round(time.Second).String(), "busy", c.seenBusy[name])
		c.bump(func(s *Status) { s.VMsVanished++ })
		if err := c.reg.Forget(prev.pool, name); err != nil {
			c.log.Error("registry_failed", "provider", pr, "pool", prev.pool, "vm", name, "err", err)
		}
	}
}

// unconfirmedIn returns, per target, the pool's unconfirmed creates that the
// listing does not show yet. Listed ones are dropped (the listing counts them);
// ones older than BootTimeout are dropped and forgotten.
func (c *Controller) unconfirmedIn(now time.Time, pool string, listed []vm) map[Target]int {
	out := map[Target]int{}
	if len(c.unconfirmed) == 0 {
		return out
	}
	seen := make(map[string]bool, len(listed))
	for _, v := range listed {
		seen[v.Name] = true
	}
	for name, u := range c.unconfirmed {
		switch {
		case u.pool != pool:
		case seen[name]:
			delete(c.unconfirmed, name)
		case now.Sub(u.since) > c.cfg.BootTimeout:
			delete(c.unconfirmed, name)
			if err := c.reg.Forget(pool, name); err != nil {
				c.log.Error("registry_failed", "provider", c.providerOfPool(pool), "pool", pool, "vm", name, "err", err)
			}
			c.log.Warn("create_lost", "provider", c.providerOfPool(pool), "pool", pool, "vm", name, "reason", "boot_timeout")
		default:
			out[u.target]++
		}
	}
	return out
}

func (c *Controller) bump(f func(*Status)) {
	c.mu.Lock()
	f(&c.status)
	c.mu.Unlock()
}

// targetsOf returns the distinct targets of jobs, sorted.
func targetsOf(jobs []waiting) []Target {
	seen := map[Target]bool{}
	var out []Target
	for _, j := range jobs {
		if !seen[j.target] {
			seen[j.target] = true
			out = append(out, j.target)
		}
	}
	slices.SortFunc(out, func(a, b Target) int { return strings.Compare(a.String(), b.String()) })
	return out
}

// rotate returns pools starting at turn mod len, so when the combined cap
// binds, a different pool goes first each tick.
func rotate(pools []config.BurstPool, turn int) []config.BurstPool {
	if len(pools) == 0 {
		return nil
	}
	s := turn % len(pools)
	out := append([]config.BurstPool{}, pools[s:]...)
	return append(out, pools[:s]...)
}

// newVMName appends 8 random hex digits to the pool's prefix.
func newVMName(prefix string) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%x", prefix, b), nil
}
