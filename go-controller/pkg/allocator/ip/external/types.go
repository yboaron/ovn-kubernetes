// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package external implements the client side of the OVN-Kubernetes External
// IPAM Plugin API (OKEP-6831), which lets a primary Layer2 CUDN delegate
// address assignment to a plugin shared by several clusters.
//
// The wire contract is frozen and owned by the OKEP. See CONTRACT.md in this
// directory for the pinned OpenAPI commit, the operation table, and the
// status-code semantics the client has to preserve.
package external

// The structs below mirror the OpenAPI component schemas verbatim. Field names
// and JSON tags are part of the frozen contract; do not rename them. Unknown
// fields in a response are ignored by design, so the server can add optional
// fields within the same major version.

// RegisterRequest is the body of PUT /networks/{network}/clusters/{cluster}.
type RegisterRequest struct {
	// Subnets are the CIDR ranges backing the pool, one per address family.
	// Populated from the CUDN Layer2 subnets.
	Subnets []string `json:"subnets"`

	// ExcludeIPs are individual IPs that must never be handed out, neither
	// dynamically nor through a static request. Populated from the CUDN
	// Layer2 defaultGatewayIPs.
	ExcludeIPs []string `json:"exclude_ips,omitempty"`

	// ExcludeSubnets are sub-ranges of the pool that must never be handed
	// out, same hard semantics as ExcludeIPs. Populated from the CUDN
	// Layer2 infrastructureSubnets.
	ExcludeSubnets []string `json:"exclude_subnets,omitempty"`
}

// AllocateRequest is the body of
// POST /networks/{network}/clusters/{cluster}/allocations.
type AllocateRequest struct {
	// WorkloadID is opaque to the plugin and unique within the cluster.
	// OVN-Kubernetes uses the pod allocation name, namespace/name/uid.
	WorkloadID string `json:"workload_id"`

	// Owner is the IPAMClaim reference, namespace/claim-name. It is what
	// lets the plugin give the same address back to a workload that moved,
	// on this cluster or another one. Empty means a plain pod allocation.
	Owner string `json:"owner,omitempty"`

	// RequestedIPs asks for exactly these addresses. When empty the plugin
	// picks the next available one per address family.
	RequestedIPs []string `json:"requested_ips,omitempty"`

	// Metadata is opaque caller context. The plugin may log it but must not
	// let it influence allocation.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Reference is one holder of an allocation. An allocation carries at most two,
// which is what allows a workload to be co-held across two clusters while it
// migrates.
type Reference struct {
	WorkloadID  string `json:"workload_id"`
	Cluster     string `json:"cluster"`
	AllocatedAt string `json:"allocated_at,omitempty"`
}

// Allocation is one workload's addresses.
type Allocation struct {
	WorkloadID string `json:"workload_id"`
	Network    string `json:"network,omitempty"`

	// IPs are CIDRs, not bare addresses: a dual-stack network yields one
	// IPv4 and one IPv6 entry.
	IPs []string `json:"ips"`

	Owner      string      `json:"owner,omitempty"`
	References []Reference `json:"references,omitempty"`
}

// AllocationList is one page of GET .../allocations. The field is named
// "references" in the contract even though it holds Allocations.
type AllocationList struct {
	References []Allocation `json:"references"`

	// Continue is the token for the next page, empty on the last page.
	Continue string `json:"continue"`
}

// PoolUsageByFamily reports per-address-family counts. Available is omitted for
// a family too large to count usefully, such as a /64.
type PoolUsageByFamily struct {
	Allocated int  `json:"allocated"`
	Available *int `json:"available,omitempty"`
}

// Pool is the per-network aggregate reported by GET /status.
type Pool struct {
	Subnets []string `json:"subnets,omitempty"`
	Usage   struct {
		IPv4 *PoolUsageByFamily `json:"IPv4,omitempty"`
		IPv6 *PoolUsageByFamily `json:"IPv6,omitempty"`
	} `json:"usage,omitempty"`
}

// Status is the body of GET /status.
type Status struct {
	// Ready is how readiness is conveyed; the endpoint answers 200 even
	// when the plugin cannot serve allocations.
	Ready bool `json:"ready"`

	APIVersion           string   `json:"api_version"`
	SupportedAPIVersions []string `json:"supported_api_versions"`

	// Capabilities lists optional features, which clients gate optional
	// behaviour on.
	Capabilities []string `json:"capabilities,omitempty"`

	Pools map[string]Pool `json:"pools,omitempty"`
}

// Problem is an RFC 9457 error body, served as application/problem+json.
type Problem struct {
	Type     string `json:"type,omitempty"`
	Title    string `json:"title,omitempty"`
	Status   int    `json:"status,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Instance string `json:"instance,omitempty"`
}
