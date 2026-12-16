package gce

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/idtoken"
	"google.golang.org/protobuf/proto"

	"github.com/cecil-the-coder/gha-webhook-scaler/internal/burst"
	"github.com/cecil-the-coder/gha-webhook-scaler/internal/config"
)

type fakeOp struct {
	waitErr error
	pb      *computepb.Operation
}

func (o fakeOp) Wait(context.Context) error  { return o.waitErr }
func (o fakeOp) Proto() *computepb.Operation { return o.pb }

type fakeAPI struct {
	insertReq *computepb.InsertInstanceRequest
	insertErr error
	op        fakeOp
	listReq   *computepb.ListInstancesRequest
	items     []*computepb.Instance
	deleted   string
}

func (f *fakeAPI) Insert(_ context.Context, r *computepb.InsertInstanceRequest) (operation, error) {
	f.insertReq = r
	if f.insertErr != nil {
		return nil, f.insertErr
	}
	return f.op, nil
}
func (f *fakeAPI) Delete(_ context.Context, r *computepb.DeleteInstanceRequest) error {
	f.deleted = r.GetInstance()
	return nil
}
func (f *fakeAPI) List(_ context.Context, r *computepb.ListInstancesRequest) ([]*computepb.Instance, error) {
	f.listReq = r
	return f.items, nil
}
func (f *fakeAPI) Close() error { return nil }

func testProvider(api *fakeAPI) *Provider {
	return &Provider{api: api, opWait: time.Second, cfg: config.BurstConfig{
		PublicURL: "https://scaler.example.com/v1/runner-config", RunnerVersion: "latest", InstallDocker: true,
		GCE: config.GCEConfig{Project: "proj", Zone: "europe-west4-b", Network: "default",
			Subnetwork: "runners", Spot: true, ExternalIP: true},
	}}
}

var pool = config.BurstPool{Name: "arm", MachineType: "t2a-standard-4",
	Image: "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-arm64", Arch: "arm64",
	DiskGB: 40, Prefix: "gha-burst-arm-", RunnerEnv: []string{"A=1", "B=two"},
	Packages:  []string{"cmake", "libfreetype-dev"},
	RunnerDir: "/home/ghrunner/actions-runner", RunnerUser: "ghrunner"}

func TestCreate_RequestShape(t *testing.T) {
	api := &fakeAPI{op: fakeOp{pb: &computepb.Operation{Name: proto.String("op-1")}}}
	if err := testProvider(api).Create(context.Background(), pool, "gha-burst-arm-0a0b0c0d"); err != nil {
		t.Fatal(err)
	}
	r := api.insertReq
	if r.GetProject() != "proj" || r.GetZone() != "europe-west4-b" {
		t.Errorf("project/zone = %s/%s", r.GetProject(), r.GetZone())
	}
	in := r.GetInstanceResource()
	if in.GetMachineType() != "zones/europe-west4-b/machineTypes/t2a-standard-4" {
		t.Errorf("machine type = %s", in.GetMachineType())
	}
	if in.MinCpuPlatform != nil {
		t.Error("minCpuPlatform must never be set (rejected for E2/T2A)")
	}
	s := in.GetScheduling()
	if s.GetProvisioningModel() != "SPOT" || s.GetInstanceTerminationAction() != "DELETE" || s.GetAutomaticRestart() {
		t.Errorf("scheduling = %v", s)
	}
	d := in.GetDisks()[0].GetInitializeParams()
	if d.GetSourceImage() != pool.Image || d.GetDiskSizeGb() != 40 {
		t.Errorf("disk = %v", d)
	}
	nic := in.GetNetworkInterfaces()[0]
	if nic.GetNetwork() != "global/networks/default" || nic.GetSubnetwork() != "regions/europe-west4/subnetworks/runners" ||
		len(nic.GetAccessConfigs()) != 1 {
		t.Errorf("nic = %v", nic)
	}
	if sa := in.GetServiceAccounts()[0]; sa.GetEmail() != "default" || len(sa.GetScopes()) != 1 ||
		!strings.HasSuffix(sa.GetScopes()[0], "logging.write") {
		t.Errorf("service account = %v", sa)
	}
	if in.GetLabels()["managed-by"] != "gha-webhook-scaler" || in.GetLabels()["gha-scaler-pool"] != "arm" {
		t.Errorf("labels = %v", in.GetLabels())
	}
	meta := map[string]string{}
	for _, it := range in.GetMetadata().GetItems() {
		meta[it.GetKey()] = it.GetValue()
	}
	want := map[string]string{"runner-config-url": "https://scaler.example.com/v1/runner-config",
		"runner-version": "latest", "install-docker": "true", "runner-env": "A=1\nB=two", "packages": "cmake libfreetype-dev",
		"runner-dir": "/home/ghrunner/actions-runner", "runner-user": "ghrunner"}
	for k, v := range want {
		if meta[k] != v {
			t.Errorf("metadata %s = %q, want %q", k, meta[k], v)
		}
	}
	if !strings.HasPrefix(meta["shutdown-script"], "#!/bin/bash") {
		t.Error("shutdown-script must be set, so a preempted runner fails its job at once")
	}
	if !strings.HasPrefix(meta["startup-script"], "#!/bin/bash") || len(meta) != 9 {
		t.Errorf("metadata keys = %d, startup-script ok = %v", len(meta), strings.HasPrefix(meta["startup-script"], "#!"))
	}
}

func TestCreate_DiskZeroUsesImageSize(t *testing.T) {
	api := &fakeAPI{op: fakeOp{pb: &computepb.Operation{}}}
	p := pool
	p.DiskGB = 0
	testProvider(api).Create(context.Background(), p, "n")
	if api.insertReq.GetInstanceResource().GetDisks()[0].GetInitializeParams().DiskSizeGb != nil {
		t.Error("DiskGB 0 must leave the size to the image")
	}
}

func TestCreate_NoRunnerEnvNoItem(t *testing.T) {
	api := &fakeAPI{op: fakeOp{pb: &computepb.Operation{}}}
	p := pool
	p.RunnerEnv = nil
	p.Packages = nil
	testProvider(api).Create(context.Background(), p, "n")
	for _, it := range api.insertReq.GetInstanceResource().GetMetadata().GetItems() {
		if it.GetKey() == "runner-env" || it.GetKey() == "packages" {
			t.Errorf("%s item must be absent when empty", it.GetKey())
		}
	}
}

func TestCreate_Outcomes(t *testing.T) {
	opErr := func(codes ...string) *computepb.Operation {
		var es []*computepb.Errors
		for _, c := range codes {
			es = append(es, &computepb.Errors{Code: proto.String(c), Message: proto.String("m")})
		}
		return &computepb.Operation{Name: proto.String("op-9"), Error: &computepb.Error{Errors: es}}
	}
	cases := []struct {
		name     string
		api      *fakeAPI
		unknown  bool
		capacity string
		ok       bool
	}{
		{"done", &fakeAPI{op: fakeOp{pb: &computepb.Operation{}}}, false, "", true},
		{"wait timeout", &fakeAPI{op: fakeOp{waitErr: context.DeadlineExceeded, pb: &computepb.Operation{}}}, true, "", false},
		{"quota in op", &fakeAPI{op: fakeOp{pb: opErr("QUOTA_EXCEEDED")}}, false, "QUOTA_EXCEEDED", false},
		{"zone exhausted", &fakeAPI{op: fakeOp{pb: opErr("OTHER", "ZONE_RESOURCE_POOL_EXHAUSTED")}}, false, "ZONE_RESOURCE_POOL_EXHAUSTED", false},
		{"other op error", &fakeAPI{op: fakeOp{pb: opErr("INVALID")}}, false, "", false},
		{"insert quota", &fakeAPI{insertErr: errors.New("googleapi: Error 403: quotaExceeded")}, false, "QUOTA_EXCEEDED", false},
		{"insert refused", &fakeAPI{insertErr: errors.New("googleapi: Error 400: bad image")}, false, "", false},
	}
	for _, c := range cases {
		err := testProvider(c.api).Create(context.Background(), pool, "n")
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v", c.name, err)
			continue
		}
		if got := errors.Is(err, burst.ErrOutcomeUnknown); got != c.unknown {
			t.Errorf("%s: unknown = %v", c.name, got)
		}
		var ce burst.CapacityError
		code := ""
		if errors.As(err, &ce) {
			code = ce.CapacityCode()
		}
		if code != c.capacity {
			t.Errorf("%s: capacity code = %q, want %q", c.name, code, c.capacity)
		}
	}
}

// sdkWaitErr builds the error the Compute SDK's Operation.Wait returns when a
// poll fetches a finished operation with an HTTP error status: Poll stores the
// operation, then returns a googleapi.Error (wrapped by apierror) whose message
// is "<httpErrorMessage>: <operation error list>".
func sdkWaitErr(pb *computepb.Operation) error {
	return &googleapi.Error{
		Code:    int(pb.GetHttpErrorStatusCode()),
		Message: fmt.Sprintf("%s: %v", pb.GetHttpErrorMessage(), pb.GetError()),
	}
}

func TestCreate_WaitErrorClassification(t *testing.T) {
	done := computepb.Operation_DONE.Enum()
	running := computepb.Operation_RUNNING.Enum()
	finished := func(httpCode int32, httpMsg string, codes ...string) *computepb.Operation {
		pb := &computepb.Operation{Name: proto.String("op-7"), Status: done,
			HttpErrorStatusCode: proto.Int32(httpCode), HttpErrorMessage: proto.String(httpMsg)}
		if len(codes) > 0 {
			var es []*computepb.Errors
			for _, c := range codes {
				es = append(es, &computepb.Errors{Code: proto.String(c), Message: proto.String("m")})
			}
			pb.Error = &computepb.Error{Errors: es}
		}
		return pb
	}
	quotaOp := finished(403, "FORBIDDEN", "QUOTA_EXCEEDED")
	zoneOp := finished(503, "SERVICE UNAVAILABLE", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS")
	// The same failure when the stored operation lost its error list: only the
	// Wait error's text carries the code.
	textOnly := finished(403, "FORBIDDEN")
	textOnlyErr := errors.New(`googleapi: Error 403: FORBIDDEN: errors:{code:"QUOTA_EXCEEDED" message:"Quota 'CPUS' exceeded."}`)
	badImage := finished(400, "BAD REQUEST", "RESOURCE_NOT_FOUND")
	stale := &computepb.Operation{Name: proto.String("op-8"), Status: running}

	cases := []struct {
		name     string
		op       fakeOp
		unknown  bool
		capacity string
	}{
		{"sdk: finished with quota", fakeOp{waitErr: sdkWaitErr(quotaOp), pb: quotaOp}, false, "QUOTA_EXCEEDED"},
		{"sdk: finished zone exhausted", fakeOp{waitErr: sdkWaitErr(zoneOp), pb: zoneOp}, false, "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"},
		{"code only in wait error", fakeOp{waitErr: textOnlyErr, pb: textOnly}, false, "QUOTA_EXCEEDED"},
		{"long code only in wait error", fakeOp{waitErr: errors.New(`googleapi: Error 503: errors:{code:"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"}`), pb: finished(503, "x")},
			false, "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS"},
		{"finished, other failure", fakeOp{waitErr: sdkWaitErr(badImage), pb: badImage}, false, ""},
		{"finished, http error, no list", fakeOp{waitErr: errors.New("googleapi: Error 500"), pb: finished(500, "x")}, false, ""},
		{"our deadline", fakeOp{waitErr: context.DeadlineExceeded, pb: stale}, true, ""},
		{"poll transport error", fakeOp{waitErr: errors.New("connection reset by peer"), pb: stale}, true, ""},
		// A failed operations.get that mentions quota (API rate quota) says
		// nothing about the insert: the stored operation is not DONE.
		{"poll refused on api quota", fakeOp{waitErr: errors.New("googleapi: Error 403: QUOTA_EXCEEDED for operations.get"), pb: stale}, true, ""},
	}
	for _, c := range cases {
		err := testProvider(&fakeAPI{op: c.op}).Create(context.Background(), pool, "n")
		if err == nil {
			t.Errorf("%s: want an error", c.name)
			continue
		}
		if got := errors.Is(err, burst.ErrOutcomeUnknown); got != c.unknown {
			t.Errorf("%s: unknown = %v (%v)", c.name, got, err)
		}
		var ce burst.CapacityError
		code := ""
		if errors.As(err, &ce) {
			code = ce.CapacityCode()
		}
		if code != c.capacity {
			t.Errorf("%s: capacity code = %q, want %q (%v)", c.name, code, c.capacity, err)
		}
		var oe *OpError
		if !c.unknown && !errors.As(err, &oe) {
			t.Errorf("%s: a finished failed operation must be an *OpError, got %T", c.name, err)
		}
	}
}

func TestListAndDelete(t *testing.T) {
	api := &fakeAPI{items: []*computepb.Instance{
		{Name: proto.String("a"), Status: proto.String("RUNNING"), CreationTimestamp: proto.String("2026-01-02T03:04:05.000-07:00")},
		{Name: proto.String("b"), Status: proto.String("TERMINATED"), CreationTimestamp: proto.String("2026-01-02T03:04:05Z")},
	}}
	p := testProvider(api)
	got, err := p.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if api.listReq.GetFilter() != "labels.managed-by=gha-webhook-scaler" {
		t.Errorf("filter = %s", api.listReq.GetFilter())
	}
	if len(got) != 2 || !got[0].Running || got[1].Running || got[0].Created.IsZero() {
		t.Errorf("list = %+v", got)
	}
	p.Delete(context.Background(), "a")
	if api.deleted != "a" {
		t.Errorf("deleted = %s", api.deleted)
	}
}

func TestVerifier(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	payload := func(iss string, iat int64, ce map[string]any) *idtoken.Payload {
		claims := map[string]any{}
		if ce != nil {
			claims["google"] = map[string]any{"compute_engine": ce}
		}
		return &idtoken.Payload{Issuer: iss, IssuedAt: iat, Claims: claims}
	}
	good := map[string]any{"project_id": "proj", "zone": "europe-west4-b", "instance_name": "gha-burst-arm-1"}
	cases := []struct {
		name    string
		p       *idtoken.Payload
		valErr  error
		wantErr bool
	}{
		{"ok", payload("https://accounts.google.com", now.Unix(), good), nil, false},
		{"ok bare issuer", payload("accounts.google.com", now.Unix(), good), nil, false},
		{"bad signature", nil, errors.New("sig"), true},
		{"issuer", payload("https://evil.example.com", now.Unix(), good), nil, true},
		{"future iat", payload("accounts.google.com", now.Add(5*time.Minute).Unix(), good), nil, true},
		{"no compute claims", payload("accounts.google.com", now.Unix(), nil), nil, true},
		{"other project", payload("accounts.google.com", now.Unix(), map[string]any{"project_id": "x", "zone": "europe-west4-b", "instance_name": "n"}), nil, true},
		{"other zone", payload("accounts.google.com", now.Unix(), map[string]any{"project_id": "proj", "zone": "us-east1-b", "instance_name": "n"}), nil, true},
	}
	for _, c := range cases {
		var gotAud string
		v := &Verifier{Audience: "https://scaler.example.com/v1/runner-config", Project: "proj", Zone: "europe-west4-b",
			now: func() time.Time { return now },
			validate: func(_ context.Context, tok, aud string) (*idtoken.Payload, error) {
				gotAud = aud
				return c.p, c.valErr
			}}
		id, err := v.Verify(context.Background(), "secret-token-value")
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v", c.name, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret-token-value") {
			t.Errorf("%s: error leaks the token", c.name)
		}
		if err == nil && id.InstanceName != "gha-burst-arm-1" {
			t.Errorf("%s: name = %q", c.name, id.InstanceName)
		}
		if gotAud != "" && gotAud != v.Audience {
			t.Errorf("%s: audience passed = %q", c.name, gotAud)
		}
	}
}

func TestVerifierRecognizes(t *testing.T) {
	v := &Verifier{}
	if !v.Recognizes("eyJhbGciOiJSUzI1NiJ9.eyJhdWQiOiJ4In0.c2ln-bmF0_dXJl") {
		t.Error("a JWT must be recognised")
	}
	for _, tok := range []string{
		"eyJtZXRob2QiOiJQT1NUIn0=", // base64 JSON (an AWS token)
		"a.b",
		"a..c",
		"a.b.c.d",
		"a+b.c.d", // not base64url
	} {
		if v.Recognizes(tok) {
			t.Errorf("Recognizes(%q) = true", tok)
		}
	}
}
