// SPDX-FileCopyrightText: Copyright 2025 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package f5

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/georgysavva/scany/v2/pgxscan"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/subnets"
	log "github.com/sirupsen/logrus"

	common "github.com/sapcc/archer/v2/internal/agent"
	"github.com/sapcc/archer/v2/internal/agent/f5/as3"
	"github.com/sapcc/archer/v2/internal/config"
	"github.com/sapcc/archer/v2/internal/db"
	internal "github.com/sapcc/archer/v2/internal/errors"
	"github.com/sapcc/archer/v2/models"
)

func (a *Agent) getExtendedService(ctx context.Context, s *models.Service) (*as3.ExtendedService, error) {
	// Fetch SNAT ports from neutron
	service := &as3.ExtendedService{Service: *s}
	pendingDelete := service.Status == models.ServiceStatusPENDINGDELETE

	network, err := a.neutron.GetNetwork(ctx, service.NetworkID.String())
	if err != nil {
		if pendingDelete {
			// We tolerate deleted networks in case the service is going to be deleted
			return service, nil
		}
		return nil, fmt.Errorf("GetNetwork: %w", err)
	}

	service.MTU = network.MTU

	if len(network.Subnets) == 0 {
		return nil, fmt.Errorf("GetNetwork: %w", internal.ErrNoSubnetFound)
	}

	// Try to allocate SNAT ports from the subnet that has the service in it.
	// Sized by snat_pool_size (default 1).
	err = nil
	for i, subnetID := range network.Subnets {
		var subnet *subnets.Subnet
		if subnet, err = a.neutron.GetSubnet(ctx, subnetID); err != nil {
			return nil, fmt.Errorf("GetSubnet: %w", err)
		}

		var ipnet *net.IPNet
		if _, ipnet, err = net.ParseCIDR(subnet.CIDR); err != nil {
			return nil, fmt.Errorf("ParseCIDR: %w", err)
		}

		found := false
		for _, ip := range service.IPAddresses {
			var ipAddress net.IP
			if ipAddress, _, err = net.ParseCIDR(string(ip)); err != nil {
				ipAddress = net.ParseIP(string(ip))
				if ipAddress == nil {
					return nil, fmt.Errorf("ParseCIDR: invalid CIDR address: %s", ip)
				}
			}

			if ipnet.Contains(ipAddress) {
				found = true
				break
			}
		}
		if !found && i < len(network.Subnets)-1 {
			// Skip this subnet and try the next if there are more subnets
			// for backwards compatibility - else just allow invalid configuration.
			continue
		}

		service.NeutronPorts, err = a.neutron.EnsureServiceSnatPorts(ctx,
			service.ID, subnetID, int(*service.SnatPoolSize), pendingDelete)
		if err == nil {
			service.SubnetID = subnetID
			break
		}

		if gerr, ok := errors.AsType[gophercloud.ErrUnexpectedResponseCode](err); ok && gerr.Actual == 409 {
			if bytes.Contains(gerr.Body, []byte("OverQuota")) {
				return nil, fmt.Errorf("EnsureServiceSnatPorts: %w, %w", err, internal.ErrQuotaExceeded)
			} else if bytes.Contains(gerr.Body, []byte("No more IP addresses available")) {
				continue // try next subnet
			}
		}

		// unexpected error from neutron
		return nil, fmt.Errorf("EnsureServiceSnatPorts: %w", err)
	}
	if err != nil || service.SubnetID == "" {
		// All subnet IPs are exhausted
		return nil, fmt.Errorf("EnsureServiceSnatPorts: %w, %w", err, internal.ErrNoIPsAvailable)
	}

	// Neutron IPAM is unaware of the service's own IPs (stored in the Archer DB,
	// not as Neutron ports), so an auto-allocated SNAT port can land on one.
	serviceIPSet := make(map[string]struct{}, len(service.IPAddresses))
	for _, ip := range service.IPAddresses {
		serviceIPSet[string(ip)] = struct{}{}
	}
	for _, snatPort := range service.NeutronPorts {
		for _, fixedIP := range snatPort.FixedIPs {
			if _, conflict := serviceIPSet[fixedIP.IPAddress]; conflict {
				return nil, fmt.Errorf("%w: snat port %s conflicts with service IP %s on subnet %s",
					internal.ErrIPConflict, snatPort.ID, fixedIP.IPAddress, service.SubnetID)
			}
		}
	}

	// Fetch segmentID for the network
	if len(service.NeutronPorts) > 0 {
		// we only expect a valid segment if we have at least one Service port bound
		if service.SegmentId, err = a.neutron.GetNetworkSegment(ctx, service.NetworkID.String(),
			config.Global.Agent.PhysicalNetwork); err != nil {
			return nil, fmt.Errorf("GetNetworkSegment: %w", err)
		}
	}

	return service, nil
}

func (a *Agent) ProcessServices(ctx context.Context) error {
	// Serialize runs without row locks; see tryAdvisoryLock.
	lockTx, err := a.tryAdvisoryLock(ctx, advisoryLockProcessServices)
	if err != nil {
		if errors.Is(err, errAdvisoryLockHeld) {
			// Benign serialization; caller reschedules promptly (see processServicesTask).
			log.Debug("ProcessServices: another run is already in progress, skipping")
			return common.ErrProcessBusy
		}
		return err
	}
	defer func() { _ = lockTx.Rollback(ctx) }()

	var dbServices []*models.Service
	// Read without FOR UPDATE: all I/O runs with no open write tx, and status
	// transitions are persisted in a short, status-guarded final tx below.
	sql, args := db.Select("*").
		From("service").
		Where("host = ?", config.Global.Default.Host).
		Where("provider = ?", models.ServiceProviderTenant).
		MustSql()
	if err = pgxscan.Select(ctx, a.pool, &dbServices, sql, args...); err != nil {
		return err
	}

	/* ==================================================
	   Populate ExtendedService instance
	   ================================================== */
	var services []*as3.ExtendedService
	// Quota-failed services; status persisted in the final tx below.
	var quotaExceeded []*models.Service
	// Services whose allocated SNAT/SelfIP port collides with the service IP.
	var ipConflict []*models.Service
	// deferredErr holds the first unexpected per-service error. We keep iterating,
	// still reconcile Common and persist healthy services' statuses, then return it
	// so the run is retried — a single failing co-tenant service must not block
	// pruning migrated-away services or persisting the others.
	var deferredErr error
	for _, service := range dbServices {
		if extendedService, err := a.getExtendedService(ctx, service); err != nil {
			l := log.WithFields(log.Fields{"service": service.ID, "network": service.NetworkID})
			if errors.Is(err, internal.ErrQuotaExceeded) {
				service.Status = models.ServiceStatusERRORQUOTA
				quotaExceeded = append(quotaExceeded, service)
			} else if errors.Is(err, internal.ErrIPConflict) {
				l.WithError(err).Error("ProcessServices: snat port conflicts with service IP, marking ERROR_CONFLICT")
				ipConflict = append(ipConflict, service)
			} else if errors.Is(err, internal.ErrNoIPsAvailable) {
				// No more IPs available in the subnet
				l.WithError(err).Warning("ProcessServices: no more IPs available in any subnet")
			} else if errors.Is(err, internal.ErrNoPhysNetFound) {
				l.WithError(err).Warning("ProcessServices: no segment/physnet found for network")
			} else if errors.Is(err, internal.ErrNoSubnetFound) {
				l.WithError(err).Warning("ProcessServices: no subnet found for network")
			} else {
				// Unexpected error: record it and skip this service, but keep
				// going so the Common re-post still prunes departed services.
				l.WithError(err).Error("ProcessServices: unexpected error resolving service")
				if deferredErr == nil {
					deferredErr = err
				}
			}
		} else {
			services = append(services, extendedService)
		}
	}

	/* ==================================================
	   L2 Configuration
	   ================================================== */
	var healthyServices []*as3.ExtendedService
	for _, service := range services {
		if service.Status != models.ServiceStatusPENDINGDELETE {
			if err := a.EnsureL2(ctx, service.SegmentId, nil, service.MTU); err != nil {
				return err
			}
			// SelfIP on service subnet: BIG-IP L3 presence for SNAT pool and pool members in the service route domain.
			if err := a.EnsureSelfIPs(ctx, service.SubnetID, false, service.IPAddresses...); err != nil {
				if errors.Is(err, internal.ErrIPConflict) {
					log.WithFields(log.Fields{"service": service.ID, "subnet": service.SubnetID}).
						WithError(err).Error("ProcessServices: selfip conflicts with service IP, marking ERROR_CONFLICT")
					ipConflict = append(ipConflict, &service.Service)
					continue
				}
				return err
			}
		}
		healthyServices = append(healthyServices, service)
	}
	services = healthyServices

	/* ==================================================
	   Clean up orphaned endpoint tenants (e.g. after service migration)
	   ================================================== */
	// Before the Common post: deleting an orphaned net-* tenant drops any stale VS
	// referencing a Common/Shared pool, so the Common post can then delete that pool
	// instead of failing with AS3 01070265 (pool in use by a virtual server).
	var endpointNetworks map[string]struct{}
	if _, endpointNetworks, err = a.getUsedSegments(ctx); err != nil {
		log.WithError(err).Warning("ProcessServices: failed to get used segments for orphan cleanup")
	} else if err = a.cleanupOrphanedTenants(endpointNetworks); err != nil {
		log.WithError(err).Warning("ProcessServices: failed to clean up orphaned tenants")
	}

	/* ==================================================
	   Post AS3 Declaration to active BigIP
	   ================================================== */
	// updateMode "selective" fully reconciles the named tenant, so services
	// absent from `services` (e.g. one migrated to another host and thus no
	// longer in the WHERE host=<me> set) are removed from Common by absence.
	data := as3.GetAS3Declaration(map[string]as3.Tenant{
		"Common": as3.GetServiceTenants(services),
	})
	if err = a.getActive().PostAS3(&data, "Common"); err != nil {
		return err
	}

	/* ==================================================
	   L2 Configuration Cleanup
	   ================================================== */
	for _, service := range services {
		if service.Status == models.ServiceStatusPENDINGDELETE {
			logWith := log.WithField("service", service.ID)
			service := service

			if service.SubnetID == "" {
				logWith.Warning("ProcessServices: no subnet found for service, skipping cleanup but continuing with deletion")
				continue
			}

			err, cleanupL2 := checkCleanupL2(ctx, a.pool, service.NetworkID.String(),
				false, true)
			if err != nil {
				return err
			}
			err, cleanupSelfIPs := a.checkCleanupSelfIPs(ctx, a.pool, service.NetworkID.String(),
				service.SubnetID, false, true)
			if err != nil {
				return err
			}

			// Get segmentID for subnet before we delete SelfIPs, since they could be the last ports holding the
			// segment
			var segmentID int
			if cleanupL2 {
				segmentID, err = a.neutron.GetSubnetSegment(ctx, service.SubnetID, config.Global.Agent.PhysicalNetwork)
				if errors.Is(err, internal.ErrNoPhysNetFound) {
					// No segment found, skip L2 cleanup
					cleanupL2 = false
				} else if err != nil {
					return err
				}
			}

			if cleanupSelfIPs {
				logWith.WithField("subnet", service.SubnetID).Info("ProcessServices: deleting SelfIPs")
				if err := a.CleanupSelfIPs(ctx, service.SubnetID); err != nil {
					return err
				}
			}

			// Delete service-scoped SNAT ports. Independent of the L2/SelfIP
			// cleanup gating because these ports belong to the service, not the
			// shared subnet pool. CleanupServiceSnatPorts is idempotent, so a
			// missing pool is a no-op.
			if err = a.neutron.CleanupServiceSnatPorts(ctx, service.ID); err != nil {
				return fmt.Errorf("CleanupServiceSnatPorts: %w", err)
			}

			if cleanupL2 {
				logWith.WithField("network", service.NetworkID).Info("ProcessServices: deleting L2.")
				if err := a.CleanupL2(ctx, segmentID); err != nil {
					log.
						WithFields(log.Fields{"service": service.ID, "vlan": service.SegmentId}).
						WithError(err).Error("CleanupL2")
				}
			}
		}
	}

	/* ==================================================
	   Persist status transitions in a short transaction
	   ================================================== */
	// I/O done; writes are status-guarded, so a row the API changed meanwhile is
	// a 0-row no-op and reconciles on the next run.
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Guard so a concurrent delete (PENDING_DELETE) is not clobbered to an error status.
	for _, errored := range []struct {
		status   models.ServiceStatus
		services []*models.Service
	}{
		{models.ServiceStatusERRORQUOTA, quotaExceeded},
		{models.ServiceStatusERRORCONFLICT, ipConflict},
	} {
		for _, service := range errored.services {
			if _, err = tx.Exec(ctx,
				`UPDATE service SET status = $2, updated_at = NOW() WHERE id = $1 AND status <> 'PENDING_DELETE';`,
				service.ID, errored.status); err != nil {
				return err
			}
		}
	}

	for _, service := range services {
		if service.Status == models.ServiceStatusPENDINGDELETE {
			if _, err = tx.Exec(ctx, `DELETE FROM service WHERE id = $1 AND status = 'PENDING_DELETE';`,
				service.ID); err != nil {
				return err
			}
		} else {
			// Guard on the read status so a concurrent API change (e.g. a delete
			// arriving mid-run) is a 0-row no-op and reconciles on the next run.
			if _, err = tx.Exec(ctx,
				`UPDATE service SET status = 'AVAILABLE', updated_at = NOW() WHERE id = $1 AND status = $2;`,
				service.ID, service.Status); err != nil {
				return err
			}
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	// Healthy services' statuses are now persisted; surface any deferred per-service error so the run is retried.
	return deferredErr
}
