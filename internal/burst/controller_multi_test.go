package burst

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cecil-the-coder/gha-webhook-scaler/internal/config"
	"github.com/cecil-the-coder/gha-webhook-scaler/internal/github"
)

// flakyProvider wraps a fakeProvider with a List error switch.
type flakyProvider struct {
	*fakeProvider
	listErr error
}

func (p *flakyProvider) List(ctx context.Context) ([]Instance, error) {
	if p.listErr != nil {
		return nil, p.listErr
	}
	return p.fakeProvider.List(ctx)
}

type multiHarness struct {
	c     *Controller
	forge *fakeForge
	gce   *flakyProvider
	aws   *flakyProvider
	clk   *clock
}

// multiConfig: GCE pools gx (x64) and ga (arm64) at priority 0, AWS pool ax
// (x64) at priority 1. A plain x64 job fits gx and ax.
func multiConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := testConfig(t)
	pool := func(name, provider, arch string, prio int) config.BurstPool {
		return config.BurstPool{Name: name, Provider: provider, Priority: prio, HasPriority: true,
			MachineType: "m", Image: "i", Arch: arch, MaxVMs: 3, DiskGB: 20, Prefix: "gha-burst-" + name + "-"}
	}
	cfg.Burst.MaxVMsTotal = 4
	cfg.Burst.Pools = []config.BurstPool{pool("ax", "aws", "x64", 1), pool("gx", "gce", "x64", 0), pool("ga", "gce", "arm64", 0)}
	return cfg
}

func newMultiHarness(t *testing.T, cfg *config.Config) *multiHarness {
	t.Helper()
	clk := &clock{t: time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)}
	forge := newFakeForge()
	forge.types["acme"] = github.OwnerOrganization
	forge.types["bob"] = github.OwnerUser
	g := &flakyProvider{fakeProvider: newFakeProvider(clk.now)}
	a := &flakyProvider{fakeProvider: newFakeProvider(clk.now)}
	c, err := NewMulti(cfg, forge, map[string]Provider{"gce": g, "aws": a}, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.now = clk.now
	return &multiHarness{c: c, forge: forge, gce: g, aws: a, clk: clk}
}

func (h *multiHarness) tick(t *testing.T) {
	t.Helper()
	if err := h.c.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (h *multiHarness) job(repo string, labels ...string) {
	h.forge.jobs[repo] = append(h.forge.jobs[repo], github.WaitingJob{
		ID: int64(len(h.forge.jobs[repo]) + 1), Repo: repo, Labels: labels, CreatedAt: h.clk.t.Add(-time.Hour)})
}

func count(p *flakyProvider, pool string) int {
	n := 0
	for name := range p.vms {
		if p.pools[name] == pool {
			n++
		}
	}
	return n
}

func TestMulti_OneVMPerJobAcrossClouds(t *testing.T) {
	h := newMultiHarness(t, multiConfig(t))
	if !h.c.cfg.Ordered() {
		t.Fatal("two providers must use the ordered mode")
	}
	h.c.NoteJob("acme/app")
	h.job("acme/app", "self-hosted", "x64")
	h.tick(t)
	h.tick(t)
	h.tick(t)
	if count(h.gce, "gx") != 1 || len(h.aws.vms) != 0 {
		t.Fatalf("one job must start exactly one VM, in the first-priority pool: gx=%d aws=%d", count(h.gce, "gx"), len(h.aws.vms))
	}
	// A label set with no arch fits all three pools: still one VM.
	h.forge.jobs["acme/app"] = nil
	h.job("bob/proj", "self-hosted")
	h.tick(t)
	if total := len(h.gce.vms) + len(h.aws.vms); total != 2 {
		t.Fatalf("an arch-agnostic job must start one VM across all pools, total VMs = %d", total)
	}
}

func TestMulti_FailoverOnCapacityBackoff(t *testing.T) {
	h := newMultiHarness(t, multiConfig(t))
	h.c.NoteJob("acme/app")
	h.job("acme/app", "self-hosted", "x64")
	h.gce.createErr = capErr{"QUOTA_EXCEEDED"}
	h.tick(t)
	if len(h.gce.vms) != 0 || count(h.aws, "ax") != 1 {
		t.Fatalf("a GCE quota error must fail over to AWS in the same tick: gce=%d ax=%d", len(h.gce.vms), count(h.aws, "ax"))
	}
	st := h.c.Status()
	if _, ok := st.BackoffByProv["gce"]; !ok || st.BackoffUntil == nil {
		t.Errorf("gce must be in backoff: %+v", st.BackoffByProv)
	}
	if _, ok := st.BackoffByProv["aws"]; ok {
		t.Error("a GCE quota error must not back off AWS")
	}

	// While GCE backs off, new x64 jobs keep going to AWS, and an arm64 job
	// (GCE only) waits.
	h.gce.createErr = nil
	h.job("acme/app", "self-hosted", "x64")
	h.job("acme/app", "self-hosted", "arm64")
	h.tick(t)
	if len(h.gce.vms) != 0 || count(h.aws, "ax") != 2 {
		t.Fatalf("during gce backoff: gce=%d ax=%d", len(h.gce.vms), count(h.aws, "ax"))
	}
	if len(h.gce.created) != 0 {
		t.Errorf("no GCE create may be tried during its backoff, tried %v", h.gce.created)
	}

	// After the backoff GCE is first again.
	h.clk.advance(createBackoff + time.Second)
	h.job("acme/app", "self-hosted", "x64")
	h.tick(t)
	if count(h.gce, "ga") != 1 || count(h.gce, "gx") != 1 || count(h.aws, "ax") != 2 {
		t.Fatalf("after backoff: ga=%d gx=%d ax=%d", count(h.gce, "ga"), count(h.gce, "gx"), count(h.aws, "ax"))
	}
}

func TestMulti_PlainCreateFailureFailsOver(t *testing.T) {
	h := newMultiHarness(t, multiConfig(t))
	h.c.NoteJob("acme/app")
	h.job("acme/app", "self-hosted", "x64")
	h.job("acme/app", "self-hosted", "x64")
	h.gce.createErr = errors.New("bad image")
	h.tick(t)
	if len(h.gce.vms) != 0 || count(h.aws, "ax") != 2 || h.c.Status().CreateFailures != 1 {
		t.Fatalf("a refused create closes that pool for the tick and fails over: gce=%d ax=%d failures=%d",
			len(h.gce.vms), count(h.aws, "ax"), h.c.Status().CreateFailures)
	}
	if len(h.c.Status().BackoffByProv) != 0 {
		t.Error("a non-capacity failure must not back off")
	}
}

func TestMulti_CapsOverflowInPriorityOrder(t *testing.T) {
	t.Run("pool cap", func(t *testing.T) {
		cfg := multiConfig(t)
		cfg.Burst.Pools[1].MaxVMs = 1 // gx
		h := newMultiHarness(t, cfg)
		h.c.NoteJob("acme/app")
		for range 3 {
			h.job("acme/app", "self-hosted", "x64")
		}
		h.tick(t)
		if count(h.gce, "gx") != 1 || count(h.aws, "ax") != 2 {
			t.Fatalf("gx=%d ax=%d, want 1 and 2", count(h.gce, "gx"), count(h.aws, "ax"))
		}
	})
	t.Run("provider cap", func(t *testing.T) {
		cfg := multiConfig(t)
		cfg.Burst.GCE.MaxVMs = 1
		h := newMultiHarness(t, cfg)
		h.c.NoteJob("acme/app")
		h.job("acme/app", "self-hosted", "arm64")
		h.job("acme/app", "self-hosted", "x64")
		h.job("acme/app", "self-hosted", "arm64")
		h.tick(t)
		h.tick(t)
		if len(h.gce.vms) != 1 || count(h.aws, "ax") != 1 {
			t.Fatalf("BURST_GCE_MAX_VMS=1: gce=%d ax=%d", len(h.gce.vms), count(h.aws, "ax"))
		}
	})
	t.Run("total cap", func(t *testing.T) {
		cfg := multiConfig(t)
		cfg.Burst.MaxVMsTotal = 2
		h := newMultiHarness(t, cfg)
		h.c.NoteJob("acme/app")
		for range 5 {
			h.job("acme/app", "self-hosted", "x64")
		}
		h.tick(t)
		h.tick(t)
		if got := len(h.gce.vms) + len(h.aws.vms); got != 2 {
			t.Fatalf("BURST_MAX_VMS_TOTAL=2 across providers, got %d", got)
		}
	})
}

func TestMulti_ListFailureIsolatesProvider(t *testing.T) {
	cfg := multiConfig(t)
	cfg.Burst.MaxVMsTotal = 2
	h := newMultiHarness(t, cfg)
	h.c.NoteJob("acme/app")
	h.gce.createErr = capErr{"QUOTA_EXCEEDED"}
	h.job("acme/app", "self-hosted", "x64")
	h.tick(t) // -> one AWS VM
	awsVM := ""
	for n := range h.aws.vms {
		awsVM = n
	}
	h.gce.createErr = nil
	h.clk.advance(createBackoff + time.Second)

	h.aws.listErr = errors.New("aws api down")
	h.job("acme/app", "self-hosted", "x64")
	h.job("acme/app", "self-hosted", "x64")
	h.tick(t)
	st := h.c.Status()
	if !slices.Equal(st.ListFailed, []string{"aws"}) {
		t.Errorf("list_failed = %v", st.ListFailed)
	}
	// The unlisted AWS VM still counts toward the total cap of 2.
	if len(h.gce.vms) != 1 {
		t.Fatalf("GCE must keep working with the AWS VM held at its last count: gce=%d", len(h.gce.vms))
	}
	if st.VMsVanished != 0 || st.VMsByPool["ax"] != 1 {
		t.Errorf("an unlisted VM is neither vanished nor dropped: vanished=%d ax=%d", st.VMsVanished, st.VMsByPool["ax"])
	}
	if _, ok := h.c.reg.TargetOf("ax", awsVM); !ok {
		t.Error("an unlisted VM keeps its registry entry")
	}
	h.aws.listErr = nil
	h.tick(t)
	if h.c.Status().VMsVanished != 0 || h.c.Status().ListFailed != nil {
		t.Errorf("after recovery: vanished=%d listFailed=%v", h.c.Status().VMsVanished, h.c.Status().ListFailed)
	}

	// Every listing failing is a failed tick.
	h.aws.listErr, h.gce.listErr = errors.New("down"), errors.New("down")
	if err := h.c.Tick(context.Background()); err == nil {
		t.Error("want an error when no provider can be listed")
	}
}

func TestMulti_DeleteGoesToTheVMsProvider(t *testing.T) {
	h := newMultiHarness(t, multiConfig(t))
	h.c.NoteJob("acme/app")
	h.gce.createErr = capErr{"QUOTA_EXCEEDED"}
	h.job("acme/app", "self-hosted", "x64")
	h.tick(t)
	var name string
	for n := range h.aws.vms {
		name = n
	}
	scope := github.RunnerScope{Owner: "acme"}
	h.forge.runners[scope] = []github.Runner{{Name: name, Busy: true}}
	h.forge.jobs["acme/app"] = nil
	h.tick(t)
	h.forge.runners[scope] = nil
	h.tick(t)
	if !slices.Equal(h.aws.deleted, []string{name}) || len(h.gce.deleted) != 0 {
		t.Fatalf("aws deleted %v, gce deleted %v", h.aws.deleted, h.gce.deleted)
	}
	if got := h.c.Status().VMsByProvider; got["aws"] != 0 || got["gce"] != 0 {
		t.Errorf("vms_by_provider = %v", got)
	}
}

func TestMulti_ForeignProviderVMIgnored(t *testing.T) {
	h := newMultiHarness(t, multiConfig(t))
	// GCE lists a VM named like the AWS pool's VMs: not ours to count or delete.
	h.gce.vms["gha-burst-ax-0badc0de"] = Instance{Name: "gha-burst-ax-0badc0de", Running: false, Created: h.clk.t.Add(-5 * time.Hour)}
	h.tick(t)
	h.tick(t)
	if len(h.gce.deleted)+len(h.aws.deleted) != 0 {
		t.Errorf("a VM listed by the wrong provider must not be deleted, deleted gce=%v aws=%v", h.gce.deleted, h.aws.deleted)
	}
	if st := h.c.Status(); st.VMsByPool["ax"] != 0 || st.VMsByProvider["gce"] != 0 {
		t.Errorf("a foreign VM must not count: %+v", st.VMsByPool)
	}
}

// Priorities alone (one provider) also switch to the ordered mode.
func TestOrdered_SingleProviderWithPriority(t *testing.T) {
	cfg := testConfig(t)
	cfg.Burst.Pools[1].Priority, cfg.Burst.Pools[1].HasPriority = -1, true // arm first
	h := newHarness(t, cfg)
	h.job("bob/proj", time.Hour, "self-hosted", "linux")
	h.tick(t)
	if len(h.prov.vms) != 1 || h.vmsInPool("arm") != 1 {
		t.Fatalf("ordered: one VM in the first-priority pool, got arm=%d x64=%d", h.vmsInPool("arm"), h.vmsInPool("x64"))
	}
}

// Single-provider configs keep the old unordered mode exactly: a job that fits
// every pool starts one VM per pool, and one capacity error pauses all pools.
func TestSingleProvider_BehaviourPinned(t *testing.T) {
	cfg := testConfig(t)
	h := newHarness(t, cfg)
	if h.c.cfg.Ordered() {
		t.Fatal("a single-provider config without priorities must stay unordered")
	}
	st := h.c.Status()
	if st.Provider != "gce" || !slices.Equal(st.Providers, []string{"gce"}) || st.Ordered || st.PoolProviders["arm"] != "gce" {
		t.Errorf("status = %+v", st)
	}
	h.job("bob/proj", time.Hour, "self-hosted", "linux")
	h.tick(t)
	if h.vmsInPool("x64") != 1 || h.vmsInPool("arm") != 1 {
		t.Fatalf("unordered: one VM per matching pool, got x64=%d arm=%d", h.vmsInPool("x64"), h.vmsInPool("arm"))
	}
	if h.c.Status().VMsByProvider["gce"] != 2 {
		t.Errorf("vms_by_provider = %v", h.c.Status().VMsByProvider)
	}

	// One provider: a failed listing fails the tick, as before.
	flaky := &flakyProvider{fakeProvider: h.prov, listErr: errors.New("down")}
	h.c.provs["gce"] = flaky
	if err := h.c.Tick(context.Background()); err == nil || !strings.Contains(err.Error(), "list VMs") {
		t.Errorf("single provider: a failed listing must fail the tick, got %v", err)
	}

	if _, err := New(multiConfig(t), newFakeForge(), newFakeProvider(time.Now), nil, nil); err == nil {
		t.Error("New must refuse a config whose pools use two providers")
	}
}

func TestNewMulti_MissingProvider(t *testing.T) {
	_, err := NewMulti(multiConfig(t), newFakeForge(), map[string]Provider{"gce": newFakeProvider(time.Now)}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "aws") {
		t.Errorf("want an error naming the missing provider, got %v", err)
	}
}

// --- verifier routing ---

// shapeVerifier recognises tokens starting with its prefix and vouches for name.
type shapeVerifier struct {
	prefix, name string
}

func (v shapeVerifier) Recognizes(tok string) bool { return strings.HasPrefix(tok, v.prefix) }
func (v shapeVerifier) Verify(_ context.Context, tok string) (Identity, error) {
	if !strings.HasPrefix(tok, v.prefix) {
		return Identity{}, errors.New("not mine")
	}
	return Identity{InstanceName: v.name}, nil
}

func TestPull_RoutesToTheVMsProvider(t *testing.T) {
	h := newMultiHarness(t, multiConfig(t))
	h.c.NoteJob("acme/app")
	h.job("acme/app", "self-hosted", "x64")
	h.job("acme/app", "self-hosted", "arm64")
	h.gce.createErr = nil
	h.c.cfg.Pools[1].MaxVMs = 0 // gx full: the x64 job goes to AWS
	h.tick(t)
	var gceVM, awsVM string
	for n := range h.gce.vms {
		gceVM = n
	}
	for n := range h.aws.vms {
		awsVM = n
	}
	if gceVM == "" || awsVM == "" {
		t.Fatalf("setup: gce=%v aws=%v", h.gce.vms, h.aws.vms)
	}

	post := func(gceSays, awsSays, tok string) int {
		h.c.verifiers = map[string]IdentityVerifier{
			"gce": shapeVerifier{prefix: "jwt.", name: gceSays},
			"aws": shapeVerifier{prefix: "b64:", name: awsSays},
		}
		req, _ := http.NewRequest(http.MethodPost, "/v1/runner-config", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := &recorder{header: http.Header{}}
		h.c.ServeRunnerConfig(rec, req)
		return rec.code
	}
	// A GCE identity naming the AWS VM (or the reverse) is refused.
	if code := post(awsVM, "", "jwt.x"); code != http.StatusForbidden {
		t.Errorf("GCE identity for an AWS pool VM = %d, want 403", code)
	}
	if code := post("", gceVM, "b64:x"); code != http.StatusForbidden {
		t.Errorf("AWS identity for a GCE pool VM = %d, want 403", code)
	}
	if code := post("", "", "opaque"); code != http.StatusUnauthorized {
		t.Errorf("unrecognised token = %d, want 401", code)
	}
	if code := post(gceVM, "", "jwt.x"); code != http.StatusOK {
		t.Errorf("GCE VM via the GCE verifier = %d", code)
	}
	if code := post("", awsVM, "b64:x"); code != http.StatusOK {
		t.Errorf("AWS VM via the AWS verifier = %d", code)
	}
	// Ambiguous: both recognise it.
	h.c.verifiers = map[string]IdentityVerifier{"gce": shapeVerifier{prefix: "", name: gceVM}, "aws": shapeVerifier{prefix: "", name: awsVM}}
	if _, v := h.c.verifierFor("anything"); v != nil {
		t.Error("a token two verifiers claim must be refused")
	}
}

type recorder struct {
	header http.Header
	code   int
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(c int)           { r.code = c }

// --- state compatibility ---

// legacyRegistryFile is issued.json as single-provider versions wrote and read it.
type legacyRegistryFile struct {
	Pools map[string]struct {
		Pending map[string]Target `json:"pending"`
		Issued  []string          `json:"issued"`
	} `json:"pools"`
}

func TestRegistry_LegacyStateAdopted(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"pools":{` +
		`"gx":{"pending":{"gha-burst-gx-00000001":{"owner":"acme"}},"issued":["gha-burst-gx-00000000"]},` +
		`"ax":{"pending":{"gha-burst-ax-00000002":{"owner":"acme"}},"issued":["gha-burst-ax-00000003"]}}}`
	if err := os.WriteFile(filepath.Join(dir, "issued.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	// The old version ran with BURST_PROVIDER=gce. Pool ax now runs on AWS.
	cfg := multiConfig(t)
	cfg.Burst.StateDir = dir
	h := newMultiHarness(t, cfg)

	if _, ok := h.c.reg.TargetOf("gx", "gha-burst-gx-00000001"); !ok {
		t.Error("a pool still on its old provider keeps its pending VMs")
	}
	if _, ok := h.c.reg.TargetOf("ax", "gha-burst-ax-00000002"); ok {
		t.Error("a pool moved to another provider drops its old pending VMs")
	}
	if _, err := h.c.reg.Claim("ax", "gha-burst-ax-00000003"); !errors.Is(err, errIssued) {
		t.Errorf("issued names survive a provider move, got %v", err)
	}
	if h.c.reg.ProviderOf("gx") != "gce" || h.c.reg.ProviderOf("ax") != "aws" {
		t.Errorf("providers recorded: gx=%q ax=%q", h.c.reg.ProviderOf("gx"), h.c.reg.ProviderOf("ax"))
	}

	// The rewritten file still reads with the old format (rollback safe).
	raw, _ := os.ReadFile(filepath.Join(dir, "issued.json"))
	var old legacyRegistryFile
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if _, ok := old.Pools["gx"].Pending["gha-burst-gx-00000001"]; !ok || !slices.Contains(old.Pools["gx"].Issued, "gha-burst-gx-00000000") {
		t.Errorf("old reader sees %+v", old.Pools["gx"])
	}
	if !strings.Contains(string(raw), `"provider":"aws"`) {
		t.Errorf("file must record providers: %s", raw)
	}
}

func TestRegistry_LegacySingleProviderStateUnchanged(t *testing.T) {
	cfg := testConfig(t)
	legacy := `{"pools":{"x64":{"pending":{"gha-burst-x64-0000000a":{"owner":"acme"}},"issued":[]}}}`
	os.WriteFile(filepath.Join(cfg.Burst.StateDir, "issued.json"), []byte(legacy), 0o600)
	h := newHarness(t, cfg)
	if tgt, ok := h.c.reg.TargetOf("x64", "gha-burst-x64-0000000a"); !ok || tgt.Owner != "acme" {
		t.Fatalf("single-provider state must load as before: %+v %v", tgt, ok)
	}
	if rec := pull(h, fakeVerifier{name: "gha-burst-x64-0000000a"}, http.MethodPost, "Bearer t"); rec.Code != http.StatusOK {
		t.Errorf("a VM pending before the upgrade gets its config, got %d", rec.Code)
	}
	// A pool first used after the upgrade is recorded with its provider.
	h.job("acme/app", time.Hour, "self-hosted", "arm64")
	h.c.NoteJob("acme/app")
	h.tick(t)
	if h.c.reg.ProviderOf("arm") != "gce" {
		t.Errorf("new pool provider = %q", h.c.reg.ProviderOf("arm"))
	}
}

func TestStatus_JSONHasProviderFields(t *testing.T) {
	h := newMultiHarness(t, multiConfig(t))
	h.tick(t)
	raw, _ := json.Marshal(h.c.Status())
	for _, k := range []string{`"providers":["aws","gce"]`, `"pool_providers":{`, `"vms_by_provider":{`, `"ordered":true`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("status JSON lacks %s: %s", k, raw)
		}
	}
}

// A booting VM of a provider whose listing fails this tick still covers its
// job: the job must not fail over and start a second VM in the other cloud.
func TestMulti_ListFailureHeldVMsStillCoverJobs(t *testing.T) {
	cfg := multiConfig(t)
	cfg.Burst.MaxVMsTotal = 10 // roomy: only coverage, not the cap, may stop a duplicate
	h := newMultiHarness(t, cfg)
	h.c.NoteJob("acme/app")
	h.gce.createErr = capErr{"QUOTA_EXCEEDED"}
	h.job("acme/app", "self-hosted", "x64")
	h.tick(t) // -> one AWS VM, booting, not yet listed by AWS
	if len(h.gce.vms) != 0 || count(h.aws, "ax") != 1 {
		t.Fatalf("setup: gce=%d ax=%d", len(h.gce.vms), count(h.aws, "ax"))
	}
	h.gce.createErr = nil
	h.clk.advance(createBackoff + time.Second)

	// Next tick AWS cannot be listed: the job is still covered by its VM.
	h.aws.listErr = errors.New("aws api down")
	h.tick(t)
	if len(h.gce.vms) != 0 {
		t.Fatalf("held AWS VM must cover the job, GCE started %d duplicate VM(s)", len(h.gce.vms))
	}

	// Also when the AWS VM was listed (and seen not busy) before the outage.
	h.aws.listErr = nil
	h.tick(t)
	h.aws.listErr = errors.New("aws api down")
	h.tick(t)
	if len(h.gce.vms) != 0 {
		t.Fatalf("listed-then-held AWS VM must cover the job, GCE started %d VM(s)", len(h.gce.vms))
	}

	// A held VM already seen busy covers nothing: a second job gets a VM.
	h.aws.listErr = nil
	var awsVM string
	for n := range h.aws.vms {
		awsVM = n
	}
	h.forge.runners[github.RunnerScope{Owner: "acme"}] = []github.Runner{{Name: awsVM, Busy: true}}
	h.tick(t)
	h.aws.listErr = errors.New("aws api down")
	h.tick(t)
	if len(h.gce.vms) != 1 {
		t.Fatalf("a busy held VM must not cover the waiting job, gce=%d", len(h.gce.vms))
	}
}
