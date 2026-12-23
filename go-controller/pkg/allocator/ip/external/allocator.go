// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"context"
	"fmt"
	"net"
	"time"

	"k8s.io/klog/v2"

	ipallocator "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip/subnet"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// A note on the word "owner".
//
// subnet.Allocator's owner argument and the plugin contract's `owner` field are
// not the same thing, and conflating them is the easiest mistake to make here:
//
//   - subnet.Allocator's owner is the holder of the reservation. For a pod it
//     is podIdAllocationName(nadKey, uid); for an IPAMClaim it is
//     persistentips.IPAMClaimOwner(claim). That maps onto the contract's
//     `workload_id`, which is likewise opaque and unique within the cluster.
//   - The contract's `owner` is the IPAMClaim reference namespace/claim-name,
//     and exists so the plugin can hand the same address back to a workload
//     that migrated. v1 always sends it empty; see the TODO on AllocateIPs.
//
// So: subnet.Allocator owner -> contract workload_id, and contract owner is
// unused for now.

// defaultOpTimeout bounds a whole allocator operation, retries included. The
// subnet.Allocator interface carries no context, so operations get this
// instead of inheriting the caller's deadline. It is generous relative to the
// per-request timeout so a single slow response does not fail a pod, but
// bounded so a wedged plugin cannot park a controller worker forever.
const defaultOpTimeout = 30 * time.Second

// Allocator implements subnet.Allocator by delegating every allocation to an
// external IPAM plugin. There is no local bitmap: the plugin is the source of
// truth, which is what lets several clusters share one pool.
//
// Only cluster-manager uses it, and only for a primary Layer2 network, so the
// subnet set it manages is always the single network it was built for.
type Allocator struct {
	client  *Client
	network string

	// subnets, excludeIPs and excludeSubnets are the pool definition sent
	// at registration. They are fixed for the lifetime of the network: the
	// contract requires a deregister/re-register to change a pool, and
	// NetInfo.canReconcile already forces a delete+create when they move.
	subnets        []*net.IPNet
	excludeIPs     []net.IP
	excludeSubnets []*net.IPNet

	// opTimeout bounds one operation. Overridden by tests.
	opTimeout time.Duration
}

var _ subnet.Allocator = &Allocator{}

// NewAllocator builds an allocator for a network whose ipam.mode is External.
//
// clusterName and certDir are this cluster's identity to the plugin: the name
// appears in every request path, and the certificate in certDir is what the
// plugin derives that identity from. They must agree, and NewAllocator fails
// rather than let them disagree.
func NewAllocator(netInfo util.NetInfo, clusterName, certDir string) (*Allocator, error) {
	if netInfo.IPAMMode() != types.IPAMModeExternal {
		return nil, fmt.Errorf("network %q does not use external IPAM", netInfo.GetNetworkName())
	}
	cfg := netInfo.ExternalIPAM()
	if cfg == nil || cfg.URL == "" {
		return nil, fmt.Errorf("network %q uses external IPAM but has no externalIPAM.url", netInfo.GetNetworkName())
	}

	// TODO(OKEP-6831): IPAMClaim support. persistentips drives its own
	// reservations through this allocator under a different owner string
	// ("ipamclaim/<uid>") than the pod flow uses, so the same address would
	// be claimed twice under two workload_ids and the second attempt would
	// come back as a terminal 409. Supporting it properly means sending the
	// claim reference in the contract's `owner` field instead, which is how
	// the plugin does same-cluster reclaim and cross-cluster co-hold.
	// Until then, fail the network loudly rather than emit 409s per pod.
	if netInfo.AllowsPersistentIPs() {
		return nil, fmt.Errorf("network %q: ipam.lifecycle Persistent is not yet implemented for ipam.mode %q",
			netInfo.GetNetworkName(), types.IPAMModeExternal)
	}

	client, err := NewClient(ClientConfig{
		URL:         cfg.URL,
		CABundle:    cfg.CABundle,
		Timeout:     time.Duration(cfg.TimeoutSeconds) * time.Second,
		ClusterName: clusterName,
		CertDir:     certDir,
	})
	if err != nil {
		return nil, fmt.Errorf("network %q: %w", netInfo.GetNetworkName(), err)
	}

	subnets := make([]*net.IPNet, 0, len(netInfo.Subnets()))
	for _, entry := range netInfo.Subnets() {
		subnets = append(subnets, entry.CIDR)
	}
	if len(subnets) == 0 {
		return nil, fmt.Errorf("network %q uses external IPAM but has no subnets", netInfo.GetNetworkName())
	}

	excludeIPs, excludeSubnets := poolExclusions(netInfo)

	return &Allocator{
		client:         client,
		network:        netInfo.GetNetworkName(),
		subnets:        subnets,
		excludeIPs:     excludeIPs,
		excludeSubnets: excludeSubnets,
		opTimeout:      defaultOpTimeout,
	}, nil
}

// poolExclusions works out what the plugin must never hand out.
//
// It mirrors what the built-in allocator reserves for the same network, rather
// than only forwarding the CUDN's defaultGatewayIPs. When infrastructureSubnets
// is set, that range already covers the gateway and management addresses and
// is excluded wholesale. When it is not set, those two addresses are derived
// from the subnet (.1 and .2 by default) and nothing else would keep them out
// of the pool, so they are excluded individually. Handing the management IP to
// a pod would break host-to-pod traffic for the whole network.
func poolExclusions(netInfo util.NetInfo) ([]net.IP, []*net.IPNet) {
	excludeSubnets := append([]*net.IPNet{}, netInfo.ExcludeSubnets()...)
	excludeSubnets = append(excludeSubnets, netInfo.InfrastructureSubnets()...)

	var excludeIPs []net.IP
	for _, entry := range netInfo.Subnets() {
		if gwIP := netInfo.GetNodeGatewayIP(entry.CIDR); gwIP != nil && gwIP.IP != nil {
			excludeIPs = append(excludeIPs, gwIP.IP)
		}
		if len(netInfo.InfrastructureSubnets()) == 0 {
			if mgmtIP := netInfo.GetNodeManagementIP(entry.CIDR); mgmtIP != nil && mgmtIP.IP != nil {
				excludeIPs = append(excludeIPs, mgmtIP.IP)
			}
		}
	}
	return excludeIPs, excludeSubnets
}

// Network returns the network this allocator serves.
func (a *Allocator) Network() string {
	return a.network
}

// Close releases the pooled connections to the plugin.
func (a *Allocator) Close() {
	a.client.Close()
}

func (a *Allocator) context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), a.opTimeout)
}

// Register declares the pool to the plugin. Idempotent for an identical pool,
// so it is safe to call on every cluster-manager restart.
func (a *Allocator) Register(ctx context.Context) error {
	req := RegisterRequest{
		Subnets: make([]string, 0, len(a.subnets)),
	}
	for _, subnet := range a.subnets {
		req.Subnets = append(req.Subnets, subnet.String())
	}
	for _, ip := range a.excludeIPs {
		req.ExcludeIPs = append(req.ExcludeIPs, ip.String())
	}
	for _, subnet := range a.excludeSubnets {
		req.ExcludeSubnets = append(req.ExcludeSubnets, subnet.String())
	}

	klog.Infof("Registering network %q with external IPAM: subnets %v, exclude_ips %v, exclude_subnets %v",
		a.network, req.Subnets, req.ExcludeIPs, req.ExcludeSubnets)
	if err := a.client.RegisterNetwork(ctx, a.network, req); err != nil {
		return fmt.Errorf("failed to register network %q with external IPAM: %w", a.network, err)
	}
	return nil
}

// Deregister drops this cluster's registration. The pool survives for other
// clusters until the last one leaves.
func (a *Allocator) Deregister(ctx context.Context) error {
	if err := a.client.DeregisterNetwork(ctx, a.network); err != nil {
		return fmt.Errorf("failed to deregister network %q from external IPAM: %w", a.network, err)
	}
	return nil
}

// AddOrUpdateSubnet records the subnet set. It deliberately makes no call to
// the plugin: registration is an explicit step driven by the controller, which
// has a context and can report failure, whereas this is called from
// constructors that have neither.
//
// A changed subnet set is rejected rather than applied, because the contract
// requires a deregister/re-register to change a live pool and the caller
// cannot do that here.
func (a *Allocator) AddOrUpdateSubnet(config subnet.SubnetConfig) error {
	if config.Name != a.network {
		return fmt.Errorf("external IPAM allocator for network %q cannot manage subnet set %q",
			a.network, config.Name)
	}
	if len(config.ReservedSubnets) > 0 {
		return fmt.Errorf("network %q: reservedSubnets is not supported with external IPAM", a.network)
	}
	if !util.IsIPNetsEqual(config.Subnets, a.subnets) {
		return fmt.Errorf("network %q: external IPAM subnets cannot be changed in place, got %v want %v",
			a.network, util.StringSlice(config.Subnets), util.StringSlice(a.subnets))
	}
	// InitialAllocations are the addresses recovered from pod annotations
	// on restart. There is no local bitmap to seed: the plugin already
	// knows about them, and re-asserting each one would be a needless
	// round trip per pod at startup.
	return nil
}

// DeleteSubnet forgets the subnet set. Deregistration is driven explicitly by
// the controller through Deregister, which can report an error; this method
// cannot.
func (a *Allocator) DeleteSubnet(name string) {
	if name != a.network {
		klog.Warningf("External IPAM allocator for network %q asked to delete unknown subnet set %q", a.network, name)
	}
}

// GetSubnets returns the pool CIDRs, copied so callers cannot mutate them.
func (a *Allocator) GetSubnets(name string) ([]*net.IPNet, error) {
	if name != a.network {
		return nil, subnet.ErrSubnetNotFound
	}
	subnets := make([]*net.IPNet, len(a.subnets))
	for i, s := range a.subnets {
		copied := *s
		subnets[i] = &copied
	}
	return subnets, nil
}

// GetSubnetName returns this network's name when the given subnets are its
// pool.
func (a *Allocator) GetSubnetName(subnets []*net.IPNet) (string, bool) {
	for _, candidate := range subnets {
		for _, mine := range a.subnets {
			if mine.Contains(candidate.IP) {
				return a.network, true
			}
		}
	}
	return "", false
}

// AllocateUntilFull is a unit-test helper on the built-in allocator and has no
// meaning against a remote pool.
func (a *Allocator) AllocateUntilFull(string) error {
	return fmt.Errorf("AllocateUntilFull is not supported with external IPAM")
}

// OwnsIPs reports whether the addresses belong to this network's pool.
//
// It cannot answer the stricter question the built-in allocator answers --
// whether this specific owner holds them -- without a round trip per call, and
// its only callers are in ovnkube-controller, which never sees this allocator.
// Containment is the useful part of the answer here: it still tells a caller
// that the address is not from some other network.
func (a *Allocator) OwnsIPs(name, _ string, ips []*net.IPNet) bool {
	if name != a.network || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		var contained bool
		for _, mine := range a.subnets {
			if mine.Contains(ip.IP) {
				contained = true
				break
			}
		}
		if !contained {
			return false
		}
	}
	return true
}

// AllocateIPs asks the plugin for exactly these addresses, for example the
// ones already recorded in a pod annotation after a restart.
//
// It reproduces the built-in allocator's error contract, which callers depend
// on to decide whether a rollback should release anything:
//   - the workload already holds them: ipallocator.ErrAllocated, so the caller
//     treats it as success and does not release them on a later failure.
//   - someone else holds them, or they are excluded or out of pool:
//     ipallocator.ErrAllocatedByOther, which is terminal.
func (a *Allocator) AllocateIPs(name, owner string, ips []*net.IPNet) error {
	if name != a.network {
		return fmt.Errorf("failed to allocate IPs for %s: %w", name, subnet.ErrSubnetNotFound)
	}
	if len(ips) == 0 {
		return fmt.Errorf("failed to allocate IPs for %s: no IPs provided", name)
	}
	if owner == "" {
		return fmt.Errorf("failed to allocate IPs for %s: no owner provided", name)
	}

	requested := make([]string, 0, len(ips))
	for _, ip := range ips {
		requested = append(requested, ip.String())
	}

	ctx, cancel := a.context()
	defer cancel()

	// TODO(OKEP-6831): set Owner to the IPAMClaim reference
	// (namespace/claim-name) once IPAMClaims are supported, so the plugin
	// can reclaim the address for a migrating workload.
	allocation, created, err := a.client.Allocate(ctx, a.network, AllocateRequest{
		WorkloadID:   owner,
		RequestedIPs: requested,
	})
	if err != nil {
		if IsConflict(err) {
			return fmt.Errorf("IPs %v on network %s: %w: %v",
				util.StringSlice(ips), name, ipallocator.ErrAllocatedByOther, err)
		}
		return fmt.Errorf("failed to allocate IPs %v for %s: %w", util.StringSlice(ips), name, err)
	}

	// The plugin honours requested_ips exactly, so a mismatch means it gave
	// this workload a different address it already held. Surfacing that as
	// "held by other" lets the non-static path reallocate instead of
	// programming an address the plugin did not actually grant.
	if !allocationMatches(allocation, ips) {
		return fmt.Errorf("external IPAM granted %v but %v was requested for %s on network %s: %w",
			allocation.IPs, util.StringSlice(ips), owner, name, ipallocator.ErrAllocatedByOther)
	}

	if !created {
		// 200: this workload already held exactly these addresses.
		return fmt.Errorf("%w %q", ipallocator.ErrAllocated, owner)
	}
	return nil
}

// AllocateNextIPs asks the plugin for the next available address per address
// family.
func (a *Allocator) AllocateNextIPs(name, owner string) ([]*net.IPNet, error) {
	if name != a.network {
		return nil, fmt.Errorf("failed to allocate new IPs for %s: %w", name, subnet.ErrSubnetNotFound)
	}
	if owner == "" {
		return nil, fmt.Errorf("failed to allocate new IPs for %s: no owner provided", name)
	}

	ctx, cancel := a.context()
	defer cancel()

	// TODO(OKEP-6831): set Owner, as above.
	allocation, _, err := a.client.Allocate(ctx, a.network, AllocateRequest{WorkloadID: owner})
	if err != nil {
		return nil, fmt.Errorf("failed to allocate new IPs for %s: %w", name, err)
	}

	ips, err := util.ParseIPNets(allocation.IPs)
	if err != nil {
		return nil, fmt.Errorf("external IPAM returned unparsable IPs %v for %s on network %s: %w",
			allocation.IPs, owner, name, err)
	}
	if err := a.validateInPool(ips); err != nil {
		return nil, fmt.Errorf("external IPAM returned an unusable allocation for %s on network %s: %w", owner, name, err)
	}
	return ips, nil
}

// ReleaseIPs drops this workload's reference, freeing the addresses once the
// last reference is gone.
//
// The ips argument is ignored: the contract releases by (network, cluster,
// workload_id), so the plugin frees whatever that reference holds. Releasing
// something already gone succeeds, which is what makes pod deletion
// idempotent.
func (a *Allocator) ReleaseIPs(name, owner string, _ []*net.IPNet) error {
	if name != a.network {
		return fmt.Errorf("failed to release IPs for %s: %w", name, subnet.ErrSubnetNotFound)
	}
	if owner == "" {
		return fmt.Errorf("failed to release IPs for %s: no owner provided", name)
	}

	ctx, cancel := a.context()
	defer cancel()

	if err := a.client.Release(ctx, a.network, owner); err != nil {
		return fmt.Errorf("failed to release IPs for %s on network %s: %w", owner, name, err)
	}
	return nil
}

// validateInPool rejects an address the plugin should never have handed out.
// The plugin is the authority on allocation, but programming an address from
// outside the network's own subnets would produce a pod that cannot reach its
// gateway, so it is worth failing early with a clear message.
func (a *Allocator) validateInPool(ips []*net.IPNet) error {
	for _, ip := range ips {
		var contained bool
		for _, mine := range a.subnets {
			if mine.Contains(ip.IP) {
				contained = true
				break
			}
		}
		if !contained {
			return fmt.Errorf("IP %s is outside the network subnets %v", ip.IP, util.StringSlice(a.subnets))
		}
		for _, excluded := range a.excludeIPs {
			if excluded.Equal(ip.IP) {
				return fmt.Errorf("IP %s is reserved for the network infrastructure", ip.IP)
			}
		}
	}
	return nil
}

// allocationMatches reports whether the plugin granted exactly the requested
// addresses, comparing by address and ignoring ordering between families.
func allocationMatches(allocation *Allocation, requested []*net.IPNet) bool {
	granted, err := util.ParseIPNets(allocation.IPs)
	if err != nil || len(granted) != len(requested) {
		return false
	}
	for _, want := range requested {
		var found bool
		for _, got := range granted {
			if got.IP.Equal(want.IP) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
