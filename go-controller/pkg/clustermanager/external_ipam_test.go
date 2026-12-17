// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package clustermanager

import (
	"net"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/onsi/gomega"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip/external"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip/subnet"
	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const externalIPAMTestURL = "https://external-ipam.example.net:9500"

// prepareExternalIPAMTest puts the global config into the state an External
// IPAM network needs: IPv4, multi-network, and a cluster identity.
func prepareExternalIPAMTest(t *testing.T, clusterName string) {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.IPv4Mode = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true

	saved := config.ClusterManager.ClusterName
	config.ClusterManager.ClusterName = clusterName
	t.Cleanup(func() { config.ClusterManager.ClusterName = saved })
}

func externalIPAMNetConf(mutate func(*ovncnitypes.NetConf)) *ovncnitypes.NetConf {
	netConf := &ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: "blue"},
		Topology: types.Layer2Topology,
		NADName:  "tenant-a/blue-nad",
		Role:     types.NetworkRolePrimary,
		Subnets:  "10.50.0.0/16",
		IPAMMode: types.IPAMModeExternal,
		ExternalIPAM: &ovncnitypes.ExternalIPAMConfig{
			Name:           "atlas-prod",
			URL:            externalIPAMTestURL,
			TimeoutSeconds: 5,
		},
	}
	if mutate != nil {
		mutate(netConf)
	}
	return netConf
}

// TestNewIPAllocatorForNetworkPicksAllocatorByIPAMMode is the switch the whole
// feature hangs off: External gets the plugin-backed allocator, and everything
// else keeps the built-in one.
func TestNewIPAllocatorForNetworkPicksAllocatorByIPAMMode(t *testing.T) {
	tests := []struct {
		name         string
		netConf      *ovncnitypes.NetConf
		wantExternal bool
	}{
		{
			name:         "External primary layer2 uses the external allocator",
			netConf:      externalIPAMNetConf(nil),
			wantExternal: true,
		},
		{
			name: "Enabled layer2 keeps the built-in allocator",
			netConf: externalIPAMNetConf(func(nc *ovncnitypes.NetConf) {
				nc.IPAMMode = ""
				nc.ExternalIPAM = nil
			}),
		},
		{
			name: "Disabled layer2 keeps the built-in allocator",
			netConf: externalIPAMNetConf(func(nc *ovncnitypes.NetConf) {
				nc.IPAMMode = ""
				nc.ExternalIPAM = nil
				nc.Role = types.NetworkRoleSecondary
				// Disabled mode is expressed as a secondary
				// network with no subnets.
				nc.Subnets = ""
			}),
		},
		{
			name: "layer3 keeps the built-in allocator",
			netConf: externalIPAMNetConf(func(nc *ovncnitypes.NetConf) {
				nc.IPAMMode = ""
				nc.ExternalIPAM = nil
				nc.Topology = types.Layer3Topology
				nc.Subnets = "10.50.0.0/16/24"
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			prepareExternalIPAMTest(t, "cluster-a")

			g.Expect(util.ValidateNetConf(tt.netConf.NADName, tt.netConf)).To(gomega.Succeed())
			netInfo, err := util.NewNetInfo(tt.netConf)
			g.Expect(err).NotTo(gomega.HaveOccurred())

			allocator, err := newIPAllocatorForNetwork(netInfo)
			g.Expect(err).NotTo(gomega.HaveOccurred())

			_, isExternal := allocator.(*external.Allocator)
			g.Expect(isExternal).To(gomega.Equal(tt.wantExternal),
				"expected external allocator=%v, got %T", tt.wantExternal, allocator)

			if tt.wantExternal {
				return
			}

			// The built-in allocator must behave exactly as before:
			// it knows the network's subnets and hands out
			// addresses locally, with no plugin involved.
			subnets, err := allocator.GetSubnets(netInfo.GetNetworkName())
			if len(netInfo.Subnets()) == 0 {
				// Disabled mode registers an empty subnet set.
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(subnets).To(gomega.BeEmpty())
				return
			}
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(subnets).NotTo(gomega.BeEmpty())

			if netInfo.TopologyType() != types.Layer2Topology {
				// Layer3 allocates per node, not from this set.
				return
			}
			ips, err := allocator.AllocateNextIPs(netInfo.GetNetworkName(), "tenant-a/blue-nad/uid")
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(ips).To(gomega.HaveLen(1))
			g.Expect(subnetContains(subnets, ips[0].IP)).To(gomega.BeTrue())
		})
	}
}

// TestNewIPAllocatorForNetworkRequiresClusterName covers the failure a missing
// --cluster-name produces: the network fails to initialize with a message
// naming the flag, rather than sending requests under an empty identity.
func TestNewIPAllocatorForNetworkRequiresClusterName(t *testing.T) {
	g := gomega.NewWithT(t)
	prepareExternalIPAMTest(t, "")

	netConf := externalIPAMNetConf(nil)
	netInfo, err := util.NewNetInfo(netConf)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	_, err = newIPAllocatorForNetwork(netInfo)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("--cluster-name")))
}

// TestNewIPAllocatorForNetworkRejectsPersistentIPs documents the v1 gap:
// IPAMClaims would reserve the same address under a second owner string, so
// the network is failed with a clear message instead.
func TestNewIPAllocatorForNetworkRejectsPersistentIPs(t *testing.T) {
	g := gomega.NewWithT(t)
	prepareExternalIPAMTest(t, "cluster-a")
	config.OVNKubernetesFeature.EnablePersistentIPs = true

	netConf := externalIPAMNetConf(func(nc *ovncnitypes.NetConf) {
		nc.AllowPersistentIPs = true
	})
	netInfo, err := util.NewNetInfo(netConf)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	_, err = newIPAllocatorForNetwork(netInfo)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("not yet implemented")))
}

// TestBuiltInAllocatorUnchangedForEnabledMode guards the "no behaviour change"
// requirement directly: the allocator an Enabled layer2 network gets still
// reserves the gateway and management addresses, exactly as before.
func TestBuiltInAllocatorUnchangedForEnabledMode(t *testing.T) {
	g := gomega.NewWithT(t)
	prepareExternalIPAMTest(t, "cluster-a")

	netConf := externalIPAMNetConf(func(nc *ovncnitypes.NetConf) {
		nc.IPAMMode = ""
		nc.ExternalIPAM = nil
	})
	netInfo, err := util.NewNetInfo(netConf)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	allocator, err := newIPAllocatorForNetwork(netInfo)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(allocator).To(gomega.BeAssignableToTypeOf(subnet.NewAllocator()))

	for _, reserved := range []string{"10.50.0.1/16", "10.50.0.2/16"} {
		ip, ipNet, parseErr := net.ParseCIDR(reserved)
		g.Expect(parseErr).NotTo(gomega.HaveOccurred())
		err := allocator.AllocateIPs(netInfo.GetNetworkName(), "tenant-a/blue-nad/uid",
			[]*net.IPNet{{IP: ip, Mask: ipNet.Mask}})
		g.Expect(err).To(gomega.HaveOccurred(), "%s must stay reserved for the network infrastructure", reserved)
	}
}

func subnetContains(subnets []*net.IPNet, ip net.IP) bool {
	for _, s := range subnets {
		if s.Contains(ip) {
			return true
		}
	}
	return false
}
