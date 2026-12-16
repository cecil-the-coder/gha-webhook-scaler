package config

import (
	"slices"
	"strings"
	"testing"
)

// multiEnv is a valid two-provider config: GCE is the default provider, pool
// "big" runs on AWS.
func multiEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	base := map[string]string{
		"BURST_PROVIDER":              "gce",
		"BURST_GCE_PROJECT":           "my-project",
		"BURST_GCE_ZONE":              "us-central1-a",
		"BURST_AWS_REGION":            "us-east-1",
		"BURST_AWS_SUBNET_IDS":        "subnet-0123456789abcdef0",
		"BURST_AWS_INSTANCE_PROFILE":  "gha-burst-runner",
		"BURST_PUBLIC_URL":            "https://scaler.example.com",
		"AWS_REGION":                  "",
		"AWS_DEFAULT_REGION":          "",
		"BURST_POOLS":                 "x64,arm,big",
		"BURST_POOL_ARM_MACHINE_TYPE": "t2a-standard-4",
		"BURST_POOL_BIG_PROVIDER":     "AWS",
		"BURST_POOL_BIG_MACHINE_TYPE": "c7g.2xlarge",
		"BURST_AWS_VM_PREFIX":         "ci-aws",
	}
	for k, v := range kv {
		base[k] = v
	}
	for k, v := range base {
		t.Setenv(k, v)
	}
}

// Existing single-provider configs must parse exactly as before: every pool
// on BURST_PROVIDER, the same prefixes, defaults and caps, and the unordered
// (rotating, per-pool) controller mode.
func TestBurstConfig_SingleProviderUnchanged(t *testing.T) {
	type want struct{ provider, machine, image, arch, prefix string }
	cases := []struct {
		name  string
		env   func(*testing.T, map[string]string)
		pools []want
	}{
		{"gce", burstEnv, []want{
			{"gce", "e2-standard-4", defaultImageX64, "x64", "gha-burst-x64-"},
			{"gce", "t2a-standard-4", defaultImageARM64, "arm64", "gha-burst-arm-"},
		}},
		{"aws", awsBurstEnv, []want{
			{"aws", "m7i.xlarge", defaultAWSImageX64, "x64", "gha-burst-x64-"},
			{"aws", "c7g.xlarge", defaultAWSImageARM64, "arm64", "gha-burst-arm-"},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			arm := "t2a-standard-4"
			if c.name == "aws" {
				arm = "c7g.xlarge"
			}
			c.env(t, map[string]string{"BURST_POOLS": "x64,arm", "BURST_POOL_ARM_MACHINE_TYPE": arm, "BURST_MAX_VMS_TOTAL": "4"})
			b := loadBurstConfig()
			if err := b.Validate(); err != nil {
				t.Fatal(err)
			}
			if !b.Enabled() || b.Ordered() || !slices.Equal(b.Providers(), []string{c.name}) {
				t.Errorf("enabled=%v ordered=%v providers=%v", b.Enabled(), b.Ordered(), b.Providers())
			}
			if b.ProviderMaxVMs(c.name) != 0 {
				t.Errorf("no per-provider cap unless set, got %d", b.ProviderMaxVMs(c.name))
			}
			for i, w := range c.pools {
				p := b.Pools[i]
				got := want{b.ProviderOf(p), p.MachineType, p.Image, p.Arch, p.Prefix}
				if got != w || p.MaxVMs != 4 || p.HasPriority || p.Priority != 0 {
					t.Errorf("pool %s = %+v (max %d, priority %d/%v), want %+v", p.Name, got, p.MaxVMs, p.Priority, p.HasPriority, w)
				}
			}
			if names := b.PoolsByPriority(); names[0].Name != "x64" || names[1].Name != "arm" {
				t.Errorf("priority order must keep BURST_POOLS order, got %s,%s", names[0].Name, names[1].Name)
			}
		})
	}
}

func TestBurstConfig_MultiProvider(t *testing.T) {
	multiEnv(t, map[string]string{
		"BURST_POOL_BIG_PRIORITY": "-1",
		"BURST_POOL_ARM_PRIORITY": "5",
		"BURST_GCE_MAX_VMS":       "3",
		"BURST_AWS_MAX_VMS":       "2",
	})
	b := loadBurstConfig()
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	if !b.Ordered() || !slices.Equal(b.Providers(), []string{"aws", "gce"}) {
		t.Errorf("ordered=%v providers=%v", b.Ordered(), b.Providers())
	}
	x64, arm, big := b.Pools[0], b.Pools[1], b.Pools[2]
	if b.ProviderOf(x64) != "gce" || x64.MachineType != "e2-standard-4" || x64.Prefix != "gha-burst-x64-" {
		t.Errorf("x64 = %+v", x64)
	}
	if b.ProviderOf(arm) != "gce" || arm.Arch != "arm64" || arm.Image != defaultImageARM64 {
		t.Errorf("arm = %+v", arm)
	}
	// AWS defaults and arch detection follow the pool's provider, not BURST_PROVIDER.
	if b.ProviderOf(big) != "aws" || big.Arch != "arm64" || big.Image != defaultAWSImageARM64 || big.Prefix != "ci-aws-big-" {
		t.Errorf("big = %+v", big)
	}
	if b.PoolProvider("big") != "aws" || b.PoolProvider("nope") != "" {
		t.Errorf("PoolProvider: big=%q nope=%q", b.PoolProvider("big"), b.PoolProvider("nope"))
	}
	if b.ProviderMaxVMs("gce") != 3 || b.ProviderMaxVMs("aws") != 2 {
		t.Errorf("provider caps gce=%d aws=%d", b.ProviderMaxVMs("gce"), b.ProviderMaxVMs("aws"))
	}
	var order []string
	for _, p := range b.PoolsByPriority() {
		order = append(order, p.Name)
	}
	if strings.Join(order, ",") != "big,x64,arm" {
		t.Errorf("priority order = %v, want big (-1), x64 (0), arm (5)", order)
	}
	if p, ok := b.PoolFor("ci-aws-big-0a1b2c3d"); !ok || p.Name != "big" {
		t.Errorf("PoolFor aws VM = %v %v", p.Name, ok)
	}
}

func TestBurstConfig_PoolProvidersWithoutDefault(t *testing.T) {
	multiEnv(t, map[string]string{
		"BURST_PROVIDER":          "",
		"BURST_POOL_X64_PROVIDER": "gce",
		"BURST_POOL_ARM_PROVIDER": "gce",
	})
	b := loadBurstConfig()
	if !b.Enabled() {
		t.Fatal("a pool provider alone turns burst on")
	}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}

	// A pool left without any provider is an error, not silently off.
	t.Setenv("BURST_POOL_ARM_PROVIDER", "")
	err := loadBurstConfig().Validate()
	if err == nil || !strings.Contains(err.Error(), "BURST_POOL_ARM_PROVIDER") {
		t.Errorf("want a missing-provider error naming the pool, got %v", err)
	}
}

func TestBurstConfig_ProviderSettingsOnlyWhenUsed(t *testing.T) {
	// Default aws, but every pool on gce: no AWS settings needed.
	burstEnv(t, map[string]string{
		"BURST_PROVIDER":          "aws",
		"BURST_POOLS":             "x64",
		"BURST_POOL_X64_PROVIDER": "gce",
		"BURST_AWS_REGION":        "", "AWS_REGION": "", "AWS_DEFAULT_REGION": "",
	})
	if err := loadBurstConfig().Validate(); err != nil {
		t.Errorf("AWS settings must not be required when no pool is on aws: %v", err)
	}
}

func TestBurstConfig_MultiProviderRejects(t *testing.T) {
	cases := map[string]struct {
		kv   map[string]string
		want string
	}{
		"unknown pool provider": {map[string]string{"BURST_POOL_BIG_PROVIDER": "azure"}, "BURST_POOL_BIG_PROVIDER"},
		"unknown default":       {map[string]string{"BURST_PROVIDER": "azure"}, "BURST_PROVIDER"},
		"aws settings missing":  {map[string]string{"BURST_AWS_SUBNET_IDS": ""}, "needed by burst pools on aws: big"},
		"gce settings missing":  {map[string]string{"BURST_GCE_ZONE": ""}, "needed by burst pools on gce: x64, arm"},
		"aws type on aws pool":  {map[string]string{"BURST_POOL_BIG_MACHINE_TYPE": "e2-standard-4"}, "not an EC2 instance type"},
		"bad priority":          {map[string]string{"BURST_POOL_BIG_PRIORITY": "high"}, "BURST_POOL_BIG_PRIORITY"},
		"negative provider cap": {map[string]string{"BURST_AWS_MAX_VMS": "-1"}, "must not be negative"},
		// AWS pool big gets prefix gha-burst-x64-big-, which starts with GCE pool x64's.
		"overlapping prefixes": {map[string]string{"BURST_AWS_VM_PREFIX": "gha-burst-x64"}, "overlapping VM name prefixes"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			multiEnv(t, c.kv)
			err := loadBurstConfig().Validate()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}
