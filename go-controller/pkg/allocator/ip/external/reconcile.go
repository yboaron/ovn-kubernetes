// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

// listPageSize is the page size asked for when walking allocations. The plugin
// may return fewer.
const listPageSize = 500

// ListAllAllocations pages through every allocation this cluster holds on the
// network.
//
// The plugin never includes another cluster's references, which is the
// property that makes a reconcile driven off this listing safe: the peer side
// of an in-flight cross-cluster migration cannot appear here and so cannot be
// released by mistake.
func (a *Allocator) ListAllAllocations(ctx context.Context) ([]Allocation, error) {
	var all []Allocation
	var continueToken string
	for {
		page, err := a.client.ListAllocations(ctx, a.network, listPageSize, continueToken)
		if err != nil {
			return nil, fmt.Errorf("failed to list external IPAM allocations for network %q: %w", a.network, err)
		}
		all = append(all, page.References...)
		if page.Continue == "" {
			return all, nil
		}
		continueToken = page.Continue
		// A server that keeps handing back the same token would loop
		// forever; the context deadline is the backstop, but say why.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("failed to list external IPAM allocations for network %q: %w", a.network, err)
		}
	}
}

// ReleaseOrphans releases every allocation on this network whose workload_id
// is not in live.
//
// This is the restart reconcile: pods can be deleted while cluster-manager is
// down, and because nothing is kept locally -- the plugin is the source of
// truth -- those allocations would otherwise never be released. Walking the
// plugin's own listing is the only way to find them.
//
// live must be the complete set of workload IDs that should keep their
// addresses, which means live pods *and* any workload holding a persistent
// reservation whose pod happens to be absent right now. Passing an incomplete
// set releases addresses out from under running pods, so callers must build it
// from a synced informer and not from a partial walk.
func (a *Allocator) ReleaseOrphans(ctx context.Context, live sets.Set[string]) error {
	allocations, err := a.ListAllAllocations(ctx)
	if err != nil {
		return err
	}

	var errs []error
	released := 0
	for _, allocation := range allocations {
		if allocation.WorkloadID == "" {
			klog.Warningf("External IPAM returned an allocation with no workload_id on network %q, skipping: %v",
				a.network, allocation.IPs)
			continue
		}
		if live.Has(allocation.WorkloadID) {
			continue
		}
		klog.Infof("Releasing orphaned external IPAM allocation %v held by %q on network %q",
			allocation.IPs, allocation.WorkloadID, a.network)
		if err := a.client.Release(ctx, a.network, allocation.WorkloadID); err != nil {
			errs = append(errs, fmt.Errorf("failed to release orphaned allocation for %q: %w", allocation.WorkloadID, err))
			continue
		}
		released++
	}

	if released > 0 {
		klog.Infof("Released %d orphaned external IPAM allocation(s) on network %q", released, a.network)
	}
	return errors.Join(errs...)
}
