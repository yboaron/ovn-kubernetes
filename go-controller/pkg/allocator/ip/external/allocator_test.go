// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"

	"k8s.io/apimachinery/pkg/util/sets"

	ipallocator "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip/subnet"
	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// podWorkload is the shape subnet.Allocator's owner argument actually takes on
// the pod path: podIdAllocationName(nadKey, uid).
const podWorkload = "tenant-a/blue-nad/d4e5f6"

// TestMain puts the global config into a known state. NetConf parsing refuses
// an IPv4 subnet unless the cluster is configured for IPv4, so every test that
// builds a NetInfo depends on this.
func TestMain(m *testing.M) {
	if err := config.PrepareTestConfig(); err != nil {
		panic(err)
	}
	config.IPv4Mode = true
	os.Exit(m.Run())
}

type netConfOption func(*ovncnitypes.NetConf)

func withInfrastructureSubnets(subnets string) netConfOption {
	return func(nc *ovncnitypes.NetConf) { nc.InfrastructureSubnets = subnets }
}

func withIPAMMode(mode string) netConfOption {
	return func(nc *ovncnitypes.NetConf) { nc.IPAMMode = mode }
}

func withExternalIPAM(cfg *ovncnitypes.ExternalIPAMConfig) netConfOption {
	return func(nc *ovncnitypes.NetConf) { nc.ExternalIPAM = cfg }
}

func withPersistentIPs() netConfOption {
	return func(nc *ovncnitypes.NetConf) { nc.AllowPersistentIPs = true }
}

// newExternalNetInfo builds the NetInfo cluster-manager would hold for a
// primary Layer2 CUDN using external IPAM, going through the real NAD parsing
// rather than a hand-built struct.
func newExternalNetInfo(t *testing.T, serverURL string, opts ...netConfOption) util.NetInfo {
	t.Helper()
	netConf := &ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: testNetwork},
		Topology: types.Layer2Topology,
		NADName:  "tenant-a/blue-nad",
		Role:     types.NetworkRolePrimary,
		Subnets:  "10.50.0.0/16",
		IPAMMode: types.IPAMModeExternal,
		ExternalIPAM: &ovncnitypes.ExternalIPAMConfig{
			Name:           "atlas-test",
			URL:            serverURL,
			TimeoutSeconds: 5,
		},
	}
	for _, opt := range opts {
		opt(netConf)
	}
	netInfo, err := util.NewNetInfo(netConf)
	if err != nil {
		t.Fatalf("NewNetInfo: %v", err)
	}
	return netInfo
}

// withPreconfiguredUDNAddresses turns on the feature gate that makes NAD
// parsing honour infrastructureSubnets, reservedSubnets and defaultGatewayIPs,
// restoring it afterwards so other tests see the default.
func withPreconfiguredUDNAddresses(t *testing.T) {
	t.Helper()
	savedSegmentation := config.OVNKubernetesFeature.EnableMultiNetwork
	savedNetworkSegmentation := config.OVNKubernetesFeature.EnableNetworkSegmentation
	savedPreconfigured := config.OVNKubernetesFeature.EnablePreconfiguredUDNAddresses
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnablePreconfiguredUDNAddresses = true
	t.Cleanup(func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = savedSegmentation
		config.OVNKubernetesFeature.EnableNetworkSegmentation = savedNetworkSegmentation
		config.OVNKubernetesFeature.EnablePreconfiguredUDNAddresses = savedPreconfigured
	})
}

func newTestAllocator(t *testing.T, netInfo util.NetInfo) *Allocator {
	t.Helper()
	allocator, err := NewAllocator(netInfo, testCluster, "")
	if err != nil {
		t.Fatalf("NewAllocator: %v", err)
	}
	// Share the retry settings the client tests use so a failure injection
	// does not sleep for real seconds.
	allocator.client.backoff = fastBackoff
	t.Cleanup(allocator.Close)
	return allocator
}

func TestNewAllocatorRejectsUnusableNetworks(t *testing.T) {
	fake := newFakeServer(t)

	tests := []struct {
		name    string
		opts    []netConfOption
		wantErr string
	}{
		{
			name:    "not an external network",
			opts:    []netConfOption{withIPAMMode(""), withExternalIPAM(nil)},
			wantErr: "does not use external IPAM",
		},
		{
			name: "external without a URL",
			opts: []netConfOption{withExternalIPAM(&ovncnitypes.ExternalIPAMConfig{Name: "atlas-test"})},
			// NetConf validation catches this first, which is the
			// point: an unusable NAD never reaches the allocator.
			wantErr: "externalIPAM.url",
		},
		{
			name: "persistent IPs are not implemented yet",
			opts: []netConfOption{withPersistentIPs()},
			// IPAMClaims would allocate under a second owner string
			// for the same address; see the TODO in NewAllocator.
			wantErr: "not yet implemented",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			netConf := &ovncnitypes.NetConf{
				NetConf:  cnitypes.NetConf{Name: testNetwork},
				Topology: types.Layer2Topology,
				NADName:  "tenant-a/blue-nad",
				Role:     types.NetworkRolePrimary,
				Subnets:  "10.50.0.0/16",
				IPAMMode: types.IPAMModeExternal,
				ExternalIPAM: &ovncnitypes.ExternalIPAMConfig{
					Name: "atlas-test",
					URL:  fake.URL,
				},
			}
			for _, opt := range tt.opts {
				opt(netConf)
			}

			var err error
			if validateErr := util.ValidateNetConf(netConf.NADName, netConf); validateErr != nil {
				err = validateErr
			} else {
				netInfo, newErr := util.NewNetInfo(netConf)
				if newErr != nil {
					t.Fatalf("NewNetInfo: %v", newErr)
				}
				_, err = NewAllocator(netInfo, testCluster, "")
			}

			if err == nil {
				t.Fatalf("expected an error containing %q, got none", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestNewAllocatorRequiresClusterName(t *testing.T) {
	fake := newFakeServer(t)
	netInfo := newExternalNetInfo(t, fake.URL)

	_, err := NewAllocator(netInfo, "", "")
	if err == nil || !strings.Contains(err.Error(), "--cluster-name") {
		t.Fatalf("expected the error to point at --cluster-name, got %v", err)
	}
}

// TestRegisterSendsInfrastructureExclusions is the one that matters for
// correctness of the datapath: the plugin must never hand out the gateway or
// management address.
func TestRegisterSendsInfrastructureExclusions(t *testing.T) {
	t.Run("derived gateway and management IPs when infrastructureSubnets is unset", func(t *testing.T) {
		fake := newFakeServer(t)
		allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))

		if err := allocator.Register(context.Background()); err != nil {
			t.Fatalf("Register: %v", err)
		}

		pool := fake.pools[poolKey(testNetwork, testCluster)]
		if pool == nil {
			t.Fatal("the pool was not registered")
		}
		excluded := map[string]bool{}
		for _, addr := range pool.excludeIPs {
			excluded[addr.String()] = true
		}
		for _, want := range []string{"10.50.0.1", "10.50.0.2"} {
			if !excluded[want] {
				t.Errorf("expected %s to be excluded, got %v", want, pool.excludeIPs)
			}
		}

		// With the exclusions in place, the first dynamic address must
		// skip both of them.
		ips, err := allocator.AllocateNextIPs(testNetwork, podWorkload)
		if err != nil {
			t.Fatalf("AllocateNextIPs: %v", err)
		}
		if got := ips[0].IP.String(); got == "10.50.0.1" || got == "10.50.0.2" {
			t.Fatalf("the plugin handed out an infrastructure address: %s", got)
		}
	})

	t.Run("infrastructureSubnets is forwarded as exclude_subnets", func(t *testing.T) {
		// infrastructureSubnets is only parsed out of the NAD when the
		// preconfigured-addresses feature is on.
		withPreconfiguredUDNAddresses(t)

		fake := newFakeServer(t)
		allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL,
			withInfrastructureSubnets("10.50.0.0/28")))

		if err := allocator.Register(context.Background()); err != nil {
			t.Fatalf("Register: %v", err)
		}

		pool := fake.pools[poolKey(testNetwork, testCluster)]
		if len(pool.excludeSubnets) != 1 || pool.excludeSubnets[0].String() != "10.50.0.0/28" {
			t.Fatalf("expected the infrastructure subnet to be excluded, got %v", pool.excludeSubnets)
		}

		ips, err := allocator.AllocateNextIPs(testNetwork, podWorkload)
		if err != nil {
			t.Fatalf("AllocateNextIPs: %v", err)
		}
		if ips[0].IP.String() != "10.50.0.16" {
			t.Fatalf("expected the first address past the excluded /28, got %s", ips[0].IP)
		}
	})
}

func TestRegisterIsIdempotentAcrossRestarts(t *testing.T) {
	fake := newFakeServer(t)
	netInfo := newExternalNetInfo(t, fake.URL)
	ctx := context.Background()

	first := newTestAllocator(t, netInfo)
	if err := first.Register(ctx); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// A restart builds a fresh allocator from the same NetInfo and
	// re-registers; that must not conflict.
	second := newTestAllocator(t, netInfo)
	if err := second.Register(ctx); err != nil {
		t.Fatalf("re-register after restart: %v", err)
	}
}

func TestAllocateNextIPsAndRelease(t *testing.T) {
	fake := newFakeServer(t)
	allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))
	ctx := context.Background()
	if err := allocator.Register(ctx); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ips, err := allocator.AllocateNextIPs(testNetwork, podWorkload)
	if err != nil {
		t.Fatalf("AllocateNextIPs: %v", err)
	}
	if len(ips) != 1 {
		t.Fatalf("expected one address, got %v", ips)
	}
	// The mask must come from the pool subnet, not be a host mask: the pod
	// annotation carries the prefix length.
	if ones, _ := ips[0].Mask.Size(); ones != 16 {
		t.Fatalf("expected a /16 mask from the pool subnet, got /%d", ones)
	}

	if err := allocator.ReleaseIPs(testNetwork, podWorkload, ips); err != nil {
		t.Fatalf("ReleaseIPs: %v", err)
	}
	if count := fake.allocationCount(testNetwork, testCluster); count != 0 {
		t.Fatalf("expected the allocation to be gone, got %d", count)
	}

	// Releasing twice must succeed; pod deletion can be retried.
	if err := allocator.ReleaseIPs(testNetwork, podWorkload, ips); err != nil {
		t.Fatalf("repeat ReleaseIPs must be a no-op, got %v", err)
	}
}

// TestAllocateIPsErrorContract covers the part callers in pod_annotation.go
// branch on: ErrAllocated means "already ours, do not release on rollback",
// ErrAllocatedByOther means "terminal".
func TestAllocateIPsErrorContract(t *testing.T) {
	fake := newFakeServer(t)
	allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))
	ctx := context.Background()
	if err := allocator.Register(ctx); err != nil {
		t.Fatalf("Register: %v", err)
	}

	requested := []*net.IPNet{mustCIDR(t, "10.50.0.20/16")}

	t.Run("a fresh reservation succeeds", func(t *testing.T) {
		if err := allocator.AllocateIPs(testNetwork, podWorkload, requested); err != nil {
			t.Fatalf("AllocateIPs: %v", err)
		}
	})

	t.Run("the same owner re-asserting gets ErrAllocated", func(t *testing.T) {
		// This is the restart path: the pod annotation already holds
		// the address and cluster-manager re-asserts it.
		err := allocator.AllocateIPs(testNetwork, podWorkload, requested)
		if !ipallocator.IsErrAllocated(err) {
			t.Fatalf("expected ErrAllocated, got %v", err)
		}
		if errors.Is(err, ipallocator.ErrAllocatedByOther) {
			t.Fatal("the owner's own reservation must not look like someone else's")
		}
	})

	t.Run("another owner gets ErrAllocatedByOther", func(t *testing.T) {
		err := allocator.AllocateIPs(testNetwork, "tenant-a/blue-nad/other-uid", requested)
		if !errors.Is(err, ipallocator.ErrAllocatedByOther) {
			t.Fatalf("expected ErrAllocatedByOther, got %v", err)
		}
	})

	t.Run("an excluded address is terminal", func(t *testing.T) {
		err := allocator.AllocateIPs(testNetwork, "tenant-a/blue-nad/gw-uid",
			[]*net.IPNet{mustCIDR(t, "10.50.0.1/16")})
		if !errors.Is(err, ipallocator.ErrAllocatedByOther) {
			t.Fatalf("expected the excluded gateway to be refused, got %v", err)
		}
	})

	t.Run("input is validated before any request", func(t *testing.T) {
		if err := allocator.AllocateIPs("other-network", podWorkload, requested); !errors.Is(err, subnet.ErrSubnetNotFound) {
			t.Fatalf("expected ErrSubnetNotFound for an unknown subnet set, got %v", err)
		}
		if err := allocator.AllocateIPs(testNetwork, "", requested); err == nil {
			t.Fatal("expected an empty owner to be rejected")
		}
		if err := allocator.AllocateIPs(testNetwork, podWorkload, nil); err == nil {
			t.Fatal("expected an empty IP list to be rejected")
		}
	})
}

func TestAddOrUpdateSubnetRejectsChanges(t *testing.T) {
	fake := newFakeServer(t)
	allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))

	_, poolCIDR, err := net.ParseCIDR("10.50.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	_, otherCIDR, err := net.ParseCIDR("10.60.0.0/16")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("the unchanged pool is accepted", func(t *testing.T) {
		if err := allocator.AddOrUpdateSubnet(subnet.SubnetConfig{
			Name:    testNetwork,
			Subnets: []*net.IPNet{poolCIDR},
		}); err != nil {
			t.Fatalf("AddOrUpdateSubnet: %v", err)
		}
	})

	t.Run("a different subnet set is refused", func(t *testing.T) {
		// Changing a live pool needs a deregister and re-register,
		// which this call cannot do.
		err := allocator.AddOrUpdateSubnet(subnet.SubnetConfig{
			Name:    testNetwork,
			Subnets: []*net.IPNet{otherCIDR},
		})
		if err == nil || !strings.Contains(err.Error(), "cannot be changed in place") {
			t.Fatalf("expected an in-place change to be refused, got %v", err)
		}
	})

	t.Run("reservedSubnets is refused", func(t *testing.T) {
		err := allocator.AddOrUpdateSubnet(subnet.SubnetConfig{
			Name:            testNetwork,
			Subnets:         []*net.IPNet{poolCIDR},
			ReservedSubnets: []*net.IPNet{otherCIDR},
		})
		if err == nil || !strings.Contains(err.Error(), "reservedSubnets") {
			t.Fatalf("expected reservedSubnets to be refused, got %v", err)
		}
	})

	t.Run("another network's subnet set is refused", func(t *testing.T) {
		err := allocator.AddOrUpdateSubnet(subnet.SubnetConfig{
			Name:    "red",
			Subnets: []*net.IPNet{poolCIDR},
		})
		if err == nil || !strings.Contains(err.Error(), "cannot manage subnet set") {
			t.Fatalf("expected another network's subnets to be refused, got %v", err)
		}
	})
}

func TestGetSubnetsAndOwnership(t *testing.T) {
	fake := newFakeServer(t)
	allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))

	subnets, err := allocator.GetSubnets(testNetwork)
	if err != nil {
		t.Fatalf("GetSubnets: %v", err)
	}
	if len(subnets) != 1 || subnets[0].String() != "10.50.0.0/16" {
		t.Fatalf("unexpected subnets %v", subnets)
	}
	// The returned slice must be a copy: a caller mutating it must not
	// corrupt the allocator's own pool definition.
	subnets[0].IP = net.ParseIP("10.99.0.0")
	again, err := allocator.GetSubnets(testNetwork)
	if err != nil {
		t.Fatalf("GetSubnets: %v", err)
	}
	if again[0].String() != "10.50.0.0/16" {
		t.Fatalf("GetSubnets must return a copy, pool became %v", again[0])
	}

	if _, err := allocator.GetSubnets("red"); !errors.Is(err, subnet.ErrSubnetNotFound) {
		t.Fatalf("expected ErrSubnetNotFound for an unknown network, got %v", err)
	}

	if name, ok := allocator.GetSubnetName([]*net.IPNet{mustCIDR(t, "10.50.0.5/16")}); !ok || name != testNetwork {
		t.Fatalf("GetSubnetName = %q, %v; want %q, true", name, ok, testNetwork)
	}
	if _, ok := allocator.GetSubnetName([]*net.IPNet{mustCIDR(t, "10.60.0.5/16")}); ok {
		t.Fatal("an address outside the pool must not match this network")
	}

	if !allocator.OwnsIPs(testNetwork, podWorkload, []*net.IPNet{mustCIDR(t, "10.50.0.5/16")}) {
		t.Fatal("an in-pool address must be reported as owned by this network")
	}
	if allocator.OwnsIPs(testNetwork, podWorkload, []*net.IPNet{mustCIDR(t, "10.60.0.5/16")}) {
		t.Fatal("an out-of-pool address must not be reported as owned")
	}
	if allocator.OwnsIPs(testNetwork, podWorkload, nil) {
		t.Fatal("an empty IP list must not be reported as owned")
	}
}

func TestReleaseOrphans(t *testing.T) {
	fake := newFakeServer(t)
	allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))
	ctx := context.Background()
	if err := allocator.Register(ctx); err != nil {
		t.Fatalf("Register: %v", err)
	}

	live := []string{"tenant-a/blue-nad/live-1", "tenant-a/blue-nad/live-2"}
	orphaned := []string{"tenant-a/blue-nad/gone-1", "tenant-a/blue-nad/gone-2", "tenant-a/blue-nad/gone-3"}
	for _, workload := range append(append([]string{}, live...), orphaned...) {
		if _, err := allocator.AllocateNextIPs(testNetwork, workload); err != nil {
			t.Fatalf("AllocateNextIPs %s: %v", workload, err)
		}
	}

	// More allocations than the fake's page size, so the reconcile has to
	// page through the listing to see them all.
	if err := allocator.ReleaseOrphans(ctx, sets.New(live...)); err != nil {
		t.Fatalf("ReleaseOrphans: %v", err)
	}

	remaining, err := allocator.ListAllAllocations(ctx)
	if err != nil {
		t.Fatalf("ListAllAllocations: %v", err)
	}
	if len(remaining) != len(live) {
		t.Fatalf("expected only the live workloads to remain, got %v", remaining)
	}
	for _, allocation := range remaining {
		if !sets.New(live...).Has(allocation.WorkloadID) {
			t.Fatalf("ReleaseOrphans released a live workload or kept an orphan: %q", allocation.WorkloadID)
		}
	}
}

func TestDeregister(t *testing.T) {
	fake := newFakeServer(t)
	allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))
	ctx := context.Background()
	if err := allocator.Register(ctx); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if _, err := allocator.AllocateNextIPs(testNetwork, podWorkload); err != nil {
		t.Fatalf("AllocateNextIPs: %v", err)
	}

	// Deregistering with allocations outstanding is refused, and the error
	// is retriable so the caller keeps draining.
	err := allocator.Deregister(ctx)
	if err == nil {
		t.Fatal("expected deregister to be refused while an allocation exists")
	}
	if !IsRetriable(err) {
		t.Fatalf("expected a retriable error, got %v", err)
	}

	if err := allocator.ReleaseIPs(testNetwork, podWorkload, nil); err != nil {
		t.Fatalf("ReleaseIPs: %v", err)
	}
	if err := allocator.Deregister(ctx); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
}

// TestFullPodLifecycle walks the sequence the demo does: register, allocate,
// re-assert on restart, release, and confirm the listing is empty.
func TestFullPodLifecycle(t *testing.T) {
	fake := newFakeServer(t)
	allocator := newTestAllocator(t, newExternalNetInfo(t, fake.URL))
	ctx := context.Background()

	if err := allocator.Register(ctx); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ips, err := allocator.AllocateNextIPs(testNetwork, podWorkload)
	if err != nil {
		t.Fatalf("AllocateNextIPs: %v", err)
	}

	// Restart: cluster-manager re-asserts the annotated address.
	if err := allocator.AllocateIPs(testNetwork, podWorkload, ips); !ipallocator.IsErrAllocated(err) {
		t.Fatalf("expected the re-assert to report ErrAllocated, got %v", err)
	}

	allocations, err := allocator.ListAllAllocations(ctx)
	if err != nil {
		t.Fatalf("ListAllAllocations: %v", err)
	}
	if len(allocations) != 1 || allocations[0].WorkloadID != podWorkload {
		t.Fatalf("expected exactly the one allocation, got %v", allocations)
	}

	if err := allocator.ReleaseIPs(testNetwork, podWorkload, ips); err != nil {
		t.Fatalf("ReleaseIPs: %v", err)
	}
	allocations, err = allocator.ListAllAllocations(ctx)
	if err != nil {
		t.Fatalf("ListAllAllocations: %v", err)
	}
	if len(allocations) != 0 {
		t.Fatalf("expected no allocations after release, got %v", allocations)
	}
	if err := allocator.Deregister(ctx); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
}
