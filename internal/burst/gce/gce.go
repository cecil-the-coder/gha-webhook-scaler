// Package gce is the Compute Engine provider for burst runners. It uses the
// official Google Cloud SDK and Application Default Credentials.
package gce

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"

	"github.com/cecil-the-coder/gha-webhook-scaler/internal/burst"
	"github.com/cecil-the-coder/gha-webhook-scaler/internal/config"
)

//go:embed bootstrap/runner-bootstrap.sh
var bootstrapScript string

// shutdownScript stops the runner gracefully when the VM stops, so a spot
// preemption fails its job at once instead of after GitHub's heartbeat timeout.
//
//go:embed bootstrap/runner-shutdown.sh
var shutdownScript string

// BootstrapScript returns the startup script every burst VM runs.
func BootstrapScript() string { return bootstrapScript }

const (
	// opWaitTimeout bounds the wait for an insert operation. Inserts usually
	// finish in 1-10 s; past this the outcome is unknown.
	opWaitTimeout = 30 * time.Second

	labelManagedBy = "managed-by"
	labelValue     = "gha-webhook-scaler"
	labelPool      = "gha-scaler-pool"
)

// capacityCodes mean no VM can be had right now in any pool.
var capacityCodes = []string{"QUOTA_EXCEEDED", "ZONE_RESOURCE_POOL_EXHAUSTED", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"}

// OpError is an insert that was accepted and whose operation then failed.
type OpError struct {
	Op    string
	Codes []string
	Msgs  []string
}

func (e *OpError) Error() string {
	parts := make([]string, len(e.Codes))
	for i := range e.Codes {
		parts[i] = e.Codes[i] + ": " + e.Msgs[i]
	}
	return fmt.Sprintf("operation %s failed: %s", e.Op, strings.Join(parts, "; "))
}

// CapacityCode implements burst.CapacityError.
func (e *OpError) CapacityCode() string {
	for _, c := range e.Codes {
		if slices.Contains(capacityCodes, c) {
			return c
		}
	}
	return ""
}

// insertError is an insert refused outright. Quota can show up here too.
type insertError struct{ err error }

func (e *insertError) Error() string { return "insert refused: " + e.err.Error() }
func (e *insertError) Unwrap() error { return e.err }
func (e *insertError) CapacityCode() string {
	msg := e.err.Error()
	if c := capacityCodeIn(msg); c != "" {
		return c
	}
	if strings.Contains(msg, "quotaExceeded") {
		return "QUOTA_EXCEEDED"
	}
	return ""
}

// operation is the part of an SDK operation the provider uses.
type operation interface {
	Wait(ctx context.Context) error
	Proto() *computepb.Operation
}

// computeAPI is the slice of the Compute SDK the provider calls. Tests fake it.
type computeAPI interface {
	Insert(ctx context.Context, req *computepb.InsertInstanceRequest) (operation, error)
	Delete(ctx context.Context, req *computepb.DeleteInstanceRequest) error
	List(ctx context.Context, req *computepb.ListInstancesRequest) ([]*computepb.Instance, error)
	Close() error
}

// Provider implements burst.Provider on Compute Engine.
type Provider struct {
	cfg    config.BurstConfig
	api    computeAPI
	opWait time.Duration
}

// New connects to Compute Engine with Application Default Credentials.
func New(ctx context.Context, cfg config.BurstConfig) (*Provider, error) {
	c, err := compute.NewInstancesRESTClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("compute client (check Application Default Credentials): %w", err)
	}
	return &Provider{cfg: cfg, api: sdkAPI{c}, opWait: opWaitTimeout}, nil
}

// Close releases the SDK client.
func (p *Provider) Close() error { return p.api.Close() }

// Create asks for one VM of the pool's machine type and image. Its metadata
// holds only PUBLIC items: the bootstrap script, the URL it pulls its runner
// config from (also the identity-token audience), the runner version, the
// Docker switch and the pool's non-secret runner env. No token, key or JIT
// config is ever put in metadata.
func (p *Provider) Create(ctx context.Context, pool config.BurstPool, name string) error {
	op, err := p.api.Insert(ctx, &computepb.InsertInstanceRequest{
		Project:          p.cfg.GCE.Project,
		Zone:             p.cfg.GCE.Zone,
		InstanceResource: p.instance(pool, name),
	})
	if err != nil {
		return &insertError{err}
	}
	wctx, cancel := context.WithTimeout(ctx, p.opWait)
	defer cancel()
	if err := op.Wait(wctx); err != nil {
		return waitError(op.Proto(), err)
	}
	if oe := opFailure(op.Proto()); oe != nil {
		return oe
	}
	return nil
}

// waitError classifies an error from op.Wait.
//
// The SDK's Wait polls the operation; each poll first stores the fetched
// operation (so Proto() shows it) and then, when that operation finished with
// an HTTP error status, returns an *apierror.APIError whose message quotes the
// operation's error list. A finished insert that failed on quota or zone
// capacity therefore arrives here, not as a nil Wait with Proto().Error set.
// Such a failure is final: the VM does not exist, and a capacity code must
// reach the controller so it backs off.
//
// Only a Wait that stopped before the operation was DONE (our deadline, a
// cancelled context, a failed poll request) leaves the outcome unknown. A
// failed poll can carry its own "quota" wording (API rate quota on
// operations.get), so the error text is only read once the stored operation
// is DONE.
func waitError(pb *computepb.Operation, err error) error {
	if oe := opFailure(pb); oe != nil {
		return oe
	}
	if pb.GetStatus() == computepb.Operation_DONE {
		if code := capacityCodeIn(err.Error()); code != "" {
			return &OpError{Op: pb.GetName(), Codes: []string{code}, Msgs: []string{err.Error()}}
		}
		if c := pb.GetHttpErrorStatusCode(); pb.HttpErrorStatusCode != nil && (c < 200 || c > 299) {
			return &OpError{Op: pb.GetName(), Codes: []string{fmt.Sprintf("HTTP_%d", c)}, Msgs: []string{err.Error()}}
		}
	}
	return fmt.Errorf("%w: operation %s: %v", burst.ErrOutcomeUnknown, pb.GetName(), err)
}

// opFailure returns the operation's own error list as an *OpError, or nil.
func opFailure(pb *computepb.Operation) *OpError {
	errs := pb.GetError().GetErrors()
	if len(errs) == 0 {
		return nil
	}
	oe := &OpError{Op: pb.GetName()}
	for _, e := range errs {
		oe.Codes = append(oe.Codes, e.GetCode())
		oe.Msgs = append(oe.Msgs, e.GetMessage())
	}
	return oe
}

// capacityCodeIn returns the capacity code named in msg, or "". Longer codes
// are checked first, so ..._WITH_DETAILS is not reported as its prefix.
func capacityCodeIn(msg string) string {
	codes := slices.Clone(capacityCodes)
	slices.SortStableFunc(codes, func(a, b string) int { return len(b) - len(a) })
	for _, c := range codes {
		if strings.Contains(msg, c) {
			return c
		}
	}
	return ""
}

func (p *Provider) instance(pool config.BurstPool, name string) *computepb.Instance {
	g := p.cfg.GCE
	sa := g.VMServiceAccount
	if sa == "" {
		sa = "default"
	}
	nic := &computepb.NetworkInterface{Network: proto.String(qualify(g.Network, "global/networks/"))}
	if g.Subnetwork != "" {
		nic.Subnetwork = proto.String(qualify(g.Subnetwork, "regions/"+region(g.Zone)+"/subnetworks/"))
	}
	if g.ExternalIP {
		nic.AccessConfigs = []*computepb.AccessConfig{{
			Name: proto.String("External NAT"), Type: proto.String("ONE_TO_ONE_NAT"),
		}}
	}
	sched := &computepb.Scheduling{AutomaticRestart: proto.Bool(false), OnHostMaintenance: proto.String("TERMINATE")}
	if g.Spot {
		sched.ProvisioningModel = proto.String("SPOT")
		sched.InstanceTerminationAction = proto.String("DELETE")
	}
	// Never set MinCpuPlatform: GCE rejects it for E2 and T2A machine types.
	return &computepb.Instance{
		Name:        proto.String(name),
		MachineType: proto.String(fmt.Sprintf("zones/%s/machineTypes/%s", g.Zone, pool.MachineType)),
		Disks: []*computepb.AttachedDisk{{
			Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: diskParams(pool),
		}},
		NetworkInterfaces: []*computepb.NetworkInterface{nic},
		ServiceAccounts: []*computepb.ServiceAccount{{
			Email:  proto.String(sa),
			Scopes: []string{"https://www.googleapis.com/auth/logging.write"},
		}},
		Scheduling: sched,
		Labels:     map[string]string{labelManagedBy: labelValue, labelPool: pool.Name},
		Metadata:   &computepb.Metadata{Items: p.metadata(pool)},
	}
}

func (p *Provider) metadata(pool config.BurstPool) []*computepb.Items {
	item := func(k, v string) *computepb.Items {
		return &computepb.Items{Key: proto.String(k), Value: proto.String(v)}
	}
	items := []*computepb.Items{
		item("startup-script", bootstrapScript),
		item("shutdown-script", shutdownScript),
		item("runner-config-url", p.cfg.PublicURL),
		item("runner-version", p.cfg.RunnerVersion),
		item("install-docker", strconv.FormatBool(p.cfg.InstallDocker)),
		item("runner-dir", pool.RunnerDir),
		item("runner-user", pool.RunnerUser),
	}
	if len(pool.RunnerEnv) > 0 {
		items = append(items, item("runner-env", strings.Join(pool.RunnerEnv, "\n")))
	}
	if len(pool.Packages) > 0 {
		items = append(items, item("packages", strings.Join(pool.Packages, " ")))
	}
	return items
}

// Delete removes a VM. It returns once GCE accepts the request.
func (p *Provider) Delete(ctx context.Context, name string) error {
	return p.api.Delete(ctx, &computepb.DeleteInstanceRequest{
		Project: p.cfg.GCE.Project, Zone: p.cfg.GCE.Zone, Instance: name,
	})
}

// List returns this scaler's VMs in the zone (by label). The controller sorts
// them into pools by name prefix.
func (p *Provider) List(ctx context.Context) ([]burst.Instance, error) {
	items, err := p.api.List(ctx, &computepb.ListInstancesRequest{
		Project: p.cfg.GCE.Project, Zone: p.cfg.GCE.Zone,
		Filter: proto.String(fmt.Sprintf("labels.%s=%s", labelManagedBy, labelValue)),
	})
	if err != nil {
		return nil, err
	}
	out := make([]burst.Instance, 0, len(items))
	for _, it := range items {
		created, err := time.Parse(time.RFC3339, it.GetCreationTimestamp())
		if err != nil {
			return nil, fmt.Errorf("instance %s: bad creationTimestamp %q", it.GetName(), it.GetCreationTimestamp())
		}
		st := it.GetStatus()
		out = append(out, burst.Instance{
			Name:    it.GetName(),
			Running: st == "PROVISIONING" || st == "STAGING" || st == "RUNNING",
			Created: created,
		})
	}
	return out, nil
}

func diskParams(pool config.BurstPool) *computepb.AttachedDiskInitializeParams {
	d := &computepb.AttachedDiskInitializeParams{SourceImage: proto.String(qualify(pool.Image, "global/images/"))}
	if pool.DiskGB > 0 {
		d.DiskSizeGb = proto.Int64(int64(pool.DiskGB))
	}
	return d
}

// qualify returns v as-is when it is already a path or URL, else prefix+v.
func qualify(v, prefix string) string {
	if strings.Contains(v, "/") {
		return v
	}
	return prefix + v
}

// region returns the region of a zone ("us-central1-a" -> "us-central1").
func region(zone string) string {
	if i := strings.LastIndex(zone, "-"); i > 0 {
		return zone[:i]
	}
	return zone
}

// sdkAPI adapts the SDK client to computeAPI.
type sdkAPI struct{ c *compute.InstancesClient }

type sdkOp struct{ op *compute.Operation }

func (o sdkOp) Wait(ctx context.Context) error { return o.op.Wait(ctx) }
func (o sdkOp) Proto() *computepb.Operation    { return o.op.Proto() }
func (s sdkAPI) Close() error                  { return s.c.Close() }

func (s sdkAPI) Insert(ctx context.Context, req *computepb.InsertInstanceRequest) (operation, error) {
	op, err := s.c.Insert(ctx, req)
	if err != nil {
		return nil, err
	}
	return sdkOp{op}, nil
}

func (s sdkAPI) Delete(ctx context.Context, req *computepb.DeleteInstanceRequest) error {
	_, err := s.c.Delete(ctx, req)
	return err
}

func (s sdkAPI) List(ctx context.Context, req *computepb.ListInstancesRequest) ([]*computepb.Instance, error) {
	var out []*computepb.Instance
	it := s.c.List(ctx, req)
	for {
		inst, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
}
