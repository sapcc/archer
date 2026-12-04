// SPDX-FileCopyrightText: Copyright 2025 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"

	sq "github.com/Masterminds/squirrel"
	"github.com/georgysavva/scany/v2/dbscan"
	"github.com/georgysavva/scany/v2/pgxscan"
	"github.com/go-openapi/runtime/middleware"
	"github.com/go-openapi/strfmt"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions/networkipavailabilities"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/networks"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/ports"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sapcc/go-bits/gopherpolicy"
	log "github.com/sirupsen/logrus"

	"github.com/sapcc/archer/v2/internal"
	"github.com/sapcc/archer/v2/internal/auth"
	"github.com/sapcc/archer/v2/internal/config"
	"github.com/sapcc/archer/v2/internal/db"
	aerr "github.com/sapcc/archer/v2/internal/errors"
	"github.com/sapcc/archer/v2/internal/neutron"
	"github.com/sapcc/archer/v2/models"
	"github.com/sapcc/archer/v2/restapi/operations/service"
)

// CPNetworkID is the placeholder network ID used for cp provider services that don't have a real network.
const CPNetworkID = strfmt.UUID("00000000-0000-0000-0000-000000000000")

// maskCPServiceIPAddresses clears IP addresses for CP services unless the user has cloud_admin rights.
// This is a security measure to prevent exposing internal service IP addresses to regular users.
func maskCPServiceIPAddresses(svc *models.Service, principal any) {
	if svc == nil {
		return
	}
	if svc.Provider != nil && *svc.Provider == "cp" {
		if t, ok := principal.(*gopherpolicy.Token); ok {
			if t.Check("service:read-global") {
				return // cloud_admin can see IP addresses
			}
		}
		svc.IPAddresses = nil
	}
}

func (c *Controller) GetServiceHandler(params service.GetServiceParams, principal any) middleware.Responder {
	q := db.Select("service.*", "(SELECT COUNT(*) FROM endpoint WHERE endpoint.service_id = service.id) AS in_use").
		From("service")
	projectId := auth.GetProjectID(params.HTTPRequest)
	if projectId != "" {
		// RBAC support
		q = q.Where(
			sq.Or{
				sq.Eq{"project_id": projectId},
				sq.Eq{"visibility": "public"},
				db.Select("1").
					Prefix("EXISTS(").
					From("rbac r").
					Where("r.target_project = ?", projectId).
					Where("r.service_id = service.id").
					Suffix(")"),
			})
	}
	pagination := db.NewPagination(params).
		WithFilter("availability_zone", params.AvailabilityZone).
		WithFilter("enabled", params.Enabled).
		WithFilter("host", params.Host).
		WithFilter("network_id", params.NetworkID).
		WithFilter("project_id", params.ProjectID).
		WithFilter("provider", params.Provider).
		WithFilter("status", params.Status).
		WithFilter("visibility", params.Visibility)
	sql, args, err := pagination.Query(c.pool, q)
	if err != nil {
		panic(err)
	}

	var servicesResponse = make([]*models.Service, 0)
	if err := pgxscan.Select(params.HTTPRequest.Context(), c.pool, &servicesResponse, sql, args...); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == pgerrcode.UndefinedColumn {
			return service.NewGetServiceBadRequest().WithPayload(&models.Error{
				Code:    http.StatusBadRequest,
				Message: "Unknown sort column.",
			})
		}
		panic(err)
	}

	for _, svc := range servicesResponse {
		maskCPServiceIPAddresses(svc, principal)
	}
	links := pagination.GetLinks(servicesResponse)
	return service.NewGetServiceOK().WithPayload(&service.GetServiceOKBody{Items: servicesResponse, Links: links})
}

func (c *Controller) PostServiceHandler(params service.PostServiceParams, principal any) middleware.Responder {
	ctx := params.HTTPRequest.Context()
	var serviceResponse models.Service

	projectId := auth.GetProjectID(params.HTTPRequest)
	if projectId != "" {
		if err := db.CheckQuota(c.pool, params.HTTPRequest, "service"); err != nil {
			if errors.Is(err, aerr.ErrQuotaExceeded) {
				return service.NewPostServiceForbidden().WithPayload(&models.Error{
					Code:    http.StatusForbidden,
					Message: "Quota has been met for Resource: service",
				})
			}
			panic(err)
		}

		params.Body.ProjectID = models.Project(projectId)
	}

	// Validate: network_id is required for tenant provider, optional for cp provider
	if params.Body.NetworkID == nil {
		if params.Body.Provider == nil || *params.Body.Provider != "cp" {
			return service.NewPostServiceUnprocessableEntity().WithPayload(&models.Error{
				Code:    http.StatusUnprocessableEntity,
				Message: "network_id is required for tenant provider",
			})
		}
		// Set placeholder network ID for cp provider when network_id is not provided
		params.Body.NetworkID = new(CPNetworkID)
	}

	// Skip network validation for cp provider placeholder network ID
	if *params.Body.NetworkID != CPNetworkID {
		if network, err := networks.Get(params.HTTPRequest.Context(), c.neutron.ServiceClient, string(*params.Body.NetworkID)).Extract(); err != nil {
			if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
				return service.NewPostServiceConflict().WithPayload(&models.Error{
					Code:    http.StatusConflict,
					Message: "Network not found.",
				})
			}
			panic(err)
		} else if network.ProjectID != projectId {
			// TODO: check if network is shared
			return service.NewPostServiceConflict().WithPayload(&models.Error{
				Code:    http.StatusConflict,
				Message: "Network not accessible.",
			})
		}

		// check if subnet has ip addresses available
		if networkIpAvailability, err := networkipavailabilities.Get(params.HTTPRequest.Context(), c.neutron.ServiceClient, string(*params.Body.NetworkID)).Extract(); err != nil {
			if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
				return service.NewPostServiceConflict().WithPayload(&models.Error{
					Code:    http.StatusConflict,
					Message: "Network not found.",
				})
			}
			panic(err)
		} else {
			var totalIPs, usedIPs big.Int
			if _, ok := usedIPs.SetString(networkIpAvailability.UsedIPs, 10); !ok {
				panic(fmt.Errorf("failed to parse UsedIPs: %s", networkIpAvailability.UsedIPs))
			}
			if _, ok := totalIPs.SetString(networkIpAvailability.TotalIPs, 10); !ok {
				panic(fmt.Errorf("failed to parse TotalIPs: %s", networkIpAvailability.TotalIPs))
			}
			if usedIPs.Cmp(&totalIPs) >= 0 {
				return service.NewPostServiceConflict().WithPayload(&models.Error{
					Code:    http.StatusConflict,
					Message: "No available IP addresses in network.",
				})
			}
		}
	}

	// Validate IP addresses
	if err := validateIPAddresses(params.Body.IPAddresses); err != nil {
		return service.NewPostServiceBadRequest().WithPayload(&models.Error{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		})
	}

	// Set default values
	if err := c.SetModelDefaults(params.Body); err != nil {
		panic(err)
	}

	// Validate wildcard port constraints
	if err := validatePorts(params.Body.Ports, *params.Body.Provider); err != nil {
		return service.NewPostServiceBadRequest().WithPayload(&models.Error{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		})
	}

	if *params.Body.Provider != "tenant" {
		if t, ok := principal.(*gopherpolicy.Token); ok {
			if !t.Check("service:create:provider") {
				return service.NewPostServiceForbidden()
			}
		}
	}

	// snat_pool_size is only supported for the f5/tenant provider.
	if params.Body.SnatPoolSize != nil && *params.Body.Provider != "tenant" {
		return service.NewPostServiceUnprocessableEntity().WithPayload(&models.Error{
			Code:    http.StatusUnprocessableEntity,
			Message: "snat_pool_size is only supported for provider=f5",
		})
	}

	var host string
	if err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		// schedule: find least-loaded healthy agent
		q := db.Select("agents.host", "COUNT(service.id) AS usage").
			From("agents").
			LeftJoin("service ON service.host = agents.host").
			Where(sq.And{
				sq.Eq{"agents.enabled": true},
				sq.Eq{"agents.provider": params.Body.Provider},
				sq.Eq{"agents.availability_zone": params.Body.AvailabilityZone},
				// Only consider agents with recent heartbeat (within stale timeout)
				sq.Expr("agents.heartbeat_at > NOW() - INTERVAL '1 second' * ?",
					int(config.Global.Agent.AgentStaleTimeout.Seconds())),
			}).
			OrderBy("usage ASC", "agents.heartbeat_at DESC").
			GroupBy("agents.host").
			Limit(1)

		sql, args, err := q.ToSql()
		if err != nil {
			return err
		}

		var usage int
		if err = tx.QueryRow(ctx, sql, args...).Scan(&host, &usage); err != nil {
			return err
		}

		log.Infof("Found host '%s' (usage=%d) for service request (provider=%+v)", host, usage,
			params.Body.Provider)
		params.Body.Host = &host

		// check for conflicts (only for tenant/F5 provider, not for cp/NI)
		if *params.Body.Provider == "tenant" {
			check := &ServiceConflictChecker{
				networkID:   *params.Body.NetworkID,
				ipAddresses: params.Body.IPAddresses,
				ports:       params.Body.Ports,
			}
			if err = check.checkForServiceConflict(ctx, tx); err != nil {
				return err
			}

			// Check that the service IP addresses don't collide with existing SNAT ports on this host.
			if err = c.checkSnatIPConflict(ctx, *params.Body.NetworkID, params.Body.IPAddresses, host); err != nil {
				return err
			}
		}

		// When the client didn't supply snat_pool_size, bind the literal SQL
		// DEFAULT keyword so the column's DB DEFAULT (1) applies. A nil bind
		// would emit SQL NULL, which violates the NOT NULL constraint
		// (DEFAULT only fires when the column is absent or DEFAULT is bound,
		// not when NULL is bound).
		var snatPoolSize any = sq.Expr("DEFAULT")
		if params.Body.SnatPoolSize != nil {
			snatPoolSize = *params.Body.SnatPoolSize
		}
		sql, args, err = db.Insert("service").
			Columns("enabled", "name", "description", "network_id", "ip_addresses", "require_approval",
				"visibility", "availability_zone", "proxy_protocol", "project_id", "ports", "tags", "provider", "host",
				"protocol", "snat_pool_size").
			Values(params.Body.Enabled, params.Body.Name, params.Body.Description, params.Body.NetworkID,
				params.Body.IPAddresses, params.Body.RequireApproval, params.Body.Visibility,
				params.Body.AvailabilityZone, params.Body.ProxyProtocol, params.Body.ProjectID,
				params.Body.Ports, internal.Unique(params.Body.Tags), params.Body.Provider, params.Body.Host,
				params.Body.Protocol, snatPoolSize).
			Suffix("RETURNING *").ToSql()
		if err != nil {
			return err
		}

		if err = pgxscan.Get(ctx, tx, &serviceResponse, sql, args...); err != nil {
			return err
		}
		return nil
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return service.NewPostServiceConflict().WithPayload(&models.Error{
				Code:    http.StatusConflict,
				Message: "No available host agent found.",
			})
		}

		if errors.Is(err, aerr.ErrSnatIPConflict) {
			return service.NewPostServiceConflict().WithPayload(&models.Error{
				Code:    http.StatusConflict,
				Message: err.Error(),
			})
		}

		if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pgerrcode.IsIntegrityConstraintViolation(pe.Code) {
			return service.NewPostServiceConflict().WithPayload(&models.Error{
				Code:    http.StatusConflict,
				Message: "Entry for network_id, ip_address and port(s) already exists.",
			})
		}
		panic(err)
	}

	db.NotifyService(c.pool, host)
	return service.NewPostServiceCreated().WithXTargetID(serviceResponse.ID).WithPayload(&serviceResponse)
}

func (c *Controller) GetServiceServiceIDHandler(params service.GetServiceServiceIDParams, principal any) middleware.Responder {
	q := db.Select("service.*", "(SELECT COUNT(*) FROM endpoint WHERE endpoint.service_id = service.id) AS in_use").
		From("service").
		Where("id = ?", params.ServiceID)

	if projectId := auth.GetProjectID(params.HTTPRequest); projectId != "" {
		// RBAC support
		q = q.Where(
			sq.Or{
				sq.Eq{"project_id": projectId},
				sq.Eq{"visibility": "public"},
				db.Select("1").
					Prefix("EXISTS(").
					From("rbac r").
					Where("r.target_project = ?", projectId).
					Where("r.service_id = service.id").
					Suffix(")"),
			})
	}

	var servicesResponse models.Service
	sql, args := q.MustSql()
	if err := pgxscan.Get(params.HTTPRequest.Context(), c.pool, &servicesResponse, sql, args...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return service.NewGetServiceServiceIDNotFound()
		}
		panic(err)
	}
	maskCPServiceIPAddresses(&servicesResponse, principal)
	return service.NewGetServiceServiceIDOK().WithPayload(&servicesResponse)
}

func (c *Controller) PutServiceServiceIDHandler(params service.PutServiceServiceIDParams, _ any) middleware.Responder {
	upd := db.Update("service")
	ctx := params.HTTPRequest.Context()

	if projectId := auth.GetProjectID(params.HTTPRequest); projectId != "" {
		upd = upd.Where("project_id = ?", projectId)
	}

	// Validate IP addresses if provided
	if params.Body.IPAddresses != nil {
		if err := validateIPAddresses(params.Body.IPAddresses); err != nil {
			return service.NewPutServiceServiceIDBadRequest().WithPayload(&models.Error{
				Code:    http.StatusBadRequest,
				Message: err.Error(),
			})
		}
	}

	var serviceResponse models.Service
	if err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		// Check for conflicts only for tenant/F5 provider when IP or ports change
		var existingProvider string
		var existingHost string
		var existingNetworkID *strfmt.UUID
		var existingIPAddresses []models.InetAddress
		var existingPorts []int32
		q := db.Select("provider", "host", "network_id", "ip_addresses", "ports").
			From("service").
			Where("id = ?", params.ServiceID)
		sql, args := q.MustSql()
		if err := tx.QueryRow(ctx, sql, args...).Scan(&existingProvider, &existingHost, &existingNetworkID, &existingIPAddresses, &existingPorts); err != nil {
			return err
		}

		// Validate wildcard port constraints on update
		if params.Body.Ports != nil {
			if err := validatePorts(params.Body.Ports, existingProvider); err != nil {
				return err
			}
		}

		if params.Body.IPAddresses != nil || params.Body.Ports != nil {
			// Only check conflicts for tenant/F5 provider
			if existingProvider == "tenant" {
				ipAddresses := existingIPAddresses
				ports := existingPorts
				if params.Body.IPAddresses != nil {
					ipAddresses = params.Body.IPAddresses
				}
				if params.Body.Ports != nil {
					ports = params.Body.Ports
				}

				check := &ServiceConflictChecker{
					networkID:   *existingNetworkID,
					ipAddresses: ipAddresses,
					ports:       ports,
					serviceID:   &params.ServiceID,
				}
				if err := check.checkForServiceConflict(ctx, tx); err != nil {
					return err
				}
			}
		}

		// Check SNAT IP conflict when IP addresses are being changed
		if params.Body.IPAddresses != nil && existingProvider == "tenant" {
			if err := c.checkSnatIPConflict(ctx, *existingNetworkID, params.Body.IPAddresses, existingHost); err != nil {
				return err
			}
		}

		// snat_pool_size is only supported for the f5/tenant provider.
		if params.Body.SnatPoolSize != nil && existingProvider != "tenant" {
			return aerr.ErrSnatPoolSizeUnsupportedProvider
		}

		upd = upd.Set("enabled", sq.Expr("COALESCE(?, enabled)", params.Body.Enabled)).
			Set("name", sq.Expr("COALESCE(?, name)", params.Body.Name)).
			Set("description", sq.Expr("COALESCE(?, description)", params.Body.Description)).
			Set("require_approval", sq.Expr("COALESCE(?, require_approval)", params.Body.RequireApproval)).
			Set("proxy_protocol", sq.Expr("COALESCE(?, proxy_protocol)", params.Body.ProxyProtocol)).
			Set("ports", sq.Expr("COALESCE(?, ports)", params.Body.Ports)).
			Set("ip_addresses", sq.Expr("COALESCE(?, ip_addresses)", params.Body.IPAddresses)).
			Set("visibility", sq.Expr("COALESCE(?, visibility)", params.Body.Visibility)).
			Set("tags", sq.Expr("COALESCE(?, tags)", internal.UniqueOrNil(params.Body.Tags))).
			Set("protocol", sq.Expr("COALESCE(?, protocol)", params.Body.Protocol)).
			// snat_pool_size: a nil pointer means "no change" (consistent with the rest of the
			// PUT body). Resetting to NULL is not currently expressible through this endpoint
			// because go-swagger's omitempty collapses absent and explicit null.
			Set("snat_pool_size", sq.Expr("COALESCE(?, snat_pool_size)", params.Body.SnatPoolSize)).
			Set("status", models.ServiceStatusPENDINGUPDATE).
			Set("updated_at", sq.Expr("NOW()")).
			Where("id = ?", params.ServiceID).
			Suffix("RETURNING *")

		sql, args = upd.MustSql()
		if err := pgxscan.Get(ctx, tx, &serviceResponse, sql, args...); err != nil {
			return err
		}
		return nil
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return service.NewPutServiceServiceIDNotFound()
		}

		if errors.Is(err, aerr.ErrSnatIPConflict) {
			return service.NewPutServiceServiceIDConflict().WithPayload(&models.Error{
				Code:    http.StatusConflict,
				Message: err.Error(),
			})
		}

		if errors.Is(err, aerr.ErrInvalidPorts) {
			return service.NewPutServiceServiceIDBadRequest().WithPayload(&models.Error{
				Code:    http.StatusBadRequest,
				Message: err.Error(),
			})
		}

		if errors.Is(err, aerr.ErrSnatPoolSizeUnsupportedProvider) {
			return service.NewPutServiceServiceIDUnprocessableEntity().WithPayload(&models.Error{
				Code:    http.StatusUnprocessableEntity,
				Message: "snat_pool_size is only supported for provider=f5",
			})
		}

		if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pgerrcode.IsIntegrityConstraintViolation(pe.Code) {
			return service.NewPutServiceServiceIDConflict().WithPayload(&models.Error{
				Code:    http.StatusConflict,
				Message: "Entry for network_id, ip_address and port(s) already exists.",
			})
		}
		panic(err)
	}

	db.NotifyService(c.pool, *serviceResponse.Host)
	return service.NewPutServiceServiceIDOK().WithPayload(&serviceResponse)
}

func (c *Controller) DeleteServiceServiceIDHandler(params service.DeleteServiceServiceIDParams, _ any) middleware.Responder {
	var host string
	q := db.Select("host").
		From("service").
		Where("id = ?", params.ServiceID).
		Suffix("FOR UPDATE")

	if projectId := auth.GetProjectID(params.HTTPRequest); projectId != "" {
		q = q.Where("project_id = ?", projectId)
	}

	tx, err := db.BeginWithLockTimeout(params.HTTPRequest.Context(), c.pool, c.lockTimeout)
	if err != nil {
		panic(err)
	}
	defer func() { _ = tx.Rollback(params.HTTPRequest.Context()) }()

	// First check if service exists and is "accessible", and lock the row
	sql, args := q.MustSql()
	if err := tx.QueryRow(params.HTTPRequest.Context(), sql, args...).Scan(&host); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return service.NewDeleteServiceServiceIDNotFound()
		}
		if db.IsLockTimeout(err) {
			db.LogLockBlockers(params.HTTPRequest.Context(), c.pool, "service")
		}
		panic(err)
	}

	var endpointIDsToNotify []strfmt.UUID
	cascade := params.Cascade != nil && *params.Cascade

	// Set endpoints to PENDING_DELETE so the agent cleans up their associated Neutron ports.
	// With cascade: transition ALL non-terminal endpoints.
	// Without cascade: only transition REJECTED/PENDING_REJECTED endpoints (avoids 409 race
	// when operator rejects endpoints and immediately issues DELETE before the agent has
	// transitioned them from PENDING_REJECTED to REJECTED).
	endpointUpdate := db.Update("endpoint").
		Set("status", models.EndpointStatusPENDINGDELETE).
		Set("updated_at", sq.Expr("NOW()")).
		Where("service_id = ?", params.ServiceID).
		Suffix("RETURNING id")
	if cascade {
		endpointUpdate = endpointUpdate.Where(sq.NotEq{"status": []models.EndpointStatus{
			models.EndpointStatusPENDINGDELETE,
		}})
	} else {
		endpointUpdate = endpointUpdate.Where(sq.Eq{"status": []models.EndpointStatus{
			models.EndpointStatusREJECTED,
			models.EndpointStatusPENDINGREJECTED,
		}})
	}
	endpointSQL, endpointArgs := endpointUpdate.MustSql()
	if err = pgxscan.Select(params.HTTPRequest.Context(), tx, &endpointIDsToNotify, endpointSQL, endpointArgs...); err != nil {
		panic(err)
	}

	// Update status if no non-terminal endpoints are attached.
	// PENDING_DELETE endpoints (including the ones we just transitioned above)
	// are excluded so they do not block service deletion.
	u := db.Update("service").
		Set("status", models.ServiceStatusPENDINGDELETE).
		Where(sq.And{
			sq.Eq{"id": params.ServiceID},
			db.Select("1").
				From("endpoint").
				Where("service_id = service.id").
				Where(sq.NotEq{"status": []models.EndpointStatus{
					models.EndpointStatusPENDINGDELETE, // All rejected endpoints moved to PENDING_DELETE above.
				}}).
				Prefix("NOT EXISTS(").
				Suffix(")"), // RBAC subquery
		})
	sql, args = u.MustSql()
	if ct, err := tx.Exec(params.HTTPRequest.Context(), sql, args...); err != nil {
		panic(err)
	} else if ct.RowsAffected() == 0 {
		return service.NewDeleteServiceServiceIDConflict().WithPayload(&models.Error{
			Code:    http.StatusConflict,
			Message: "Service in use",
		})
	}
	if err = tx.Commit(params.HTTPRequest.Context()); err != nil {
		panic(err)
	}

	// Notify agent to clean up Neutron ports for the transitioned endpoints.
	for _, id := range endpointIDsToNotify {
		db.NotifyEndpoint(c.pool, host, id)
	}
	db.NotifyService(c.pool, host)
	return service.NewDeleteServiceServiceIDAccepted()
}

func (c *Controller) GetServiceServiceIDEndpointsHandler(params service.GetServiceServiceIDEndpointsParams, _ any) middleware.Responder {
	q := db.Select("1").
		From("service").
		Where("id = ?", params.ServiceID)

	if projectId := auth.GetProjectID(params.HTTPRequest); projectId != "" {
		q = q.Where("project_id = ?", projectId)
	}

	ctx := params.HTTPRequest.Context()
	sql, args := q.MustSql()
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		panic(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ct, err := tx.Exec(params.HTTPRequest.Context(), sql, args...)
	if err != nil {
		panic(err)
	}
	if ct.RowsAffected() == 0 {
		return service.NewGetServiceServiceIDEndpointsNotFound()
	}

	pagination := db.NewPagination(params)
	q = db.Select("id", "project_id", "status").
		From("endpoint").
		Where("service_id = ?", params.ServiceID)
	sql, args, err = pagination.Query(c.pool, q)
	if err != nil {
		panic(err)
	}

	var endpointsResponse = make([]*models.EndpointConsumer, 0)
	if err = pgxscan.Select(ctx, c.pool, &endpointsResponse, sql, args...); err != nil {
		if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == pgerrcode.UndefinedColumn {
			return service.NewGetServiceServiceIDEndpointsBadRequest().WithPayload(&models.Error{
				Code:    http.StatusBadRequest,
				Message: "Unknown sort column.",
			})
		}
		panic(err)
	}

	links := pagination.GetLinks(endpointsResponse)
	return service.NewGetServiceServiceIDEndpointsOK().
		WithPayload(&service.GetServiceServiceIDEndpointsOKBody{Items: endpointsResponse, Links: links})
}

func (c *Controller) PutServiceServiceIDAcceptEndpointsHandler(params service.PutServiceServiceIDAcceptEndpointsParams, principal any) middleware.Responder {
	endpointConsumers, err := commonEndpointsActionHandler(c.pool, params, principal)
	switch {
	case errors.Is(err, aerr.ErrBadRequest):
		return service.NewPutServiceServiceIDAcceptEndpointsBadRequest().WithPayload(
			&models.Error{
				Code:    http.StatusBadRequest,
				Message: "Must declare at least one, endpoint_id(s) or project_id(s)",
			})
	case errors.Is(err, dbscan.ErrNotFound):
		return service.NewPutServiceServiceIDAcceptEndpointsNotFound()
	}

	return service.NewPutServiceServiceIDAcceptEndpointsOK().WithPayload(endpointConsumers)
}

func (c *Controller) PutServiceServiceIDRejectEndpointsHandler(params service.PutServiceServiceIDRejectEndpointsParams, principal any) middleware.Responder {
	endpointConsumers, err := commonEndpointsActionHandler(c.pool, params, principal)
	switch {
	case errors.Is(err, aerr.ErrBadRequest):
		return service.NewPutServiceServiceIDRejectEndpointsBadRequest().WithPayload(
			&models.Error{
				Code:    http.StatusBadRequest,
				Message: "Must declare at least one, endpoint_id(s) or project_id(s)",
			})
	case errors.Is(err, dbscan.ErrNotFound):
		return service.NewPutServiceServiceIDRejectEndpointsNotFound()
	}
	return service.NewPutServiceServiceIDRejectEndpointsOK().WithPayload(endpointConsumers)
}

func commonEndpointsActionHandler(pool db.PgxIface, body any, _ any) ([]*models.EndpointConsumer, error) {
	var serviceId strfmt.UUID
	var httpRequest *http.Request
	var consumerList *models.EndpointConsumerList

	q := db.Update("endpoint").
		Set("updated_at", sq.Expr("NOW()")).
		From("service").
		Suffix("RETURNING endpoint.id, endpoint.status, endpoint.project_id")

	switch params := body.(type) {
	case service.PutServiceServiceIDAcceptEndpointsParams:
		// Use CASE to set correct status based on current state:
		// - REJECTED endpoints already have Neutron ports, so use PENDING_UPDATE
		// - PENDING_APPROVAL endpoints need to be created, so use PENDING_CREATE
		q = q.Set("status", sq.Expr("CASE WHEN endpoint.status = ? THEN ? ELSE ? END",
			models.EndpointStatusREJECTED,
			models.EndpointStatusPENDINGUPDATE,
			models.EndpointStatusPENDINGCREATE)).
			// Only allow accepting endpoints that are waiting for approval or already rejected
			Where(sq.Eq{"endpoint.status": []models.EndpointStatus{
				models.EndpointStatusPENDINGAPPROVAL,
				models.EndpointStatusREJECTED,
			}})
		serviceId = params.ServiceID
		httpRequest = params.HTTPRequest
		consumerList = params.Body
	case service.PutServiceServiceIDRejectEndpointsParams:
		q = q.Set("status", models.EndpointStatusPENDINGREJECTED).
			// Only allow rejecting endpoints that are waiting for approval or already available
			Where(sq.Eq{"endpoint.status": []models.EndpointStatus{
				models.EndpointStatusPENDINGAPPROVAL,
				models.EndpointStatusAVAILABLE,
			}})
		serviceId = params.ServiceID
		httpRequest = params.HTTPRequest
		consumerList = params.Body
	}
	q = q.Where("service_id = ?", serviceId)

	if projectId := auth.GetProjectID(httpRequest); projectId != "" {
		q = q.Where(db.Select("1").
			Prefix("EXISTS(").
			From("service").
			Where("project_id = ?", projectId).
			Where("id = ?", serviceId).
			Suffix(")"), // service subquery
		)
	}

	if len(consumerList.EndpointIds) == 0 && len(consumerList.ProjectIds) == 0 {
		return nil, aerr.ErrBadRequest
	}

	q = q.Where(sq.Or{
		sq.Eq{"endpoint.id": consumerList.EndpointIds},
		sq.Eq{"endpoint.project_id": consumerList.ProjectIds},
	})

	sql, args := q.MustSql()
	var endpointConsumers []*models.EndpointConsumer
	rows, err := pool.Query(httpRequest.Context(), sql, args...)
	if err != nil {
		return nil, err
	}

	if err = pgxscan.ScanAll(&endpointConsumers, rows); err != nil {
		return nil, err
	}
	if len(endpointConsumers) == 0 {
		return nil, dbscan.ErrNotFound
	}

	// Get host for notification
	sql, args = db.Select("host").
		From("service").
		Where("id = ?", serviceId).
		MustSql()
	var host string
	if err = pgxscan.Get(httpRequest.Context(), pool, &host, sql, args...); err != nil {
		log.WithError(err).WithField("service_id", serviceId).
			Error("Failed to get host for notification, endpoints may not be processed")
	} else {
		// Notify agent for each updated endpoint
		for _, ec := range endpointConsumers {
			db.NotifyEndpoint(pool, host, ec.ID)
		}
	}

	return endpointConsumers, nil
}

// ServiceConflictChecker checks for service conflicts based on network, IP, and port overlap.
// Only used for tenant/F5 provider services.
type ServiceConflictChecker struct {
	networkID   strfmt.UUID
	ipAddresses []models.InetAddress
	ports       []int32
	serviceID   *strfmt.UUID
}

func (s *ServiceConflictChecker) checkForServiceConflict(ctx context.Context, tx pgx.Tx) error {
	// Check if port/ip/network combination already exists.
	// A wildcard port (0) overlaps with any other port(s) on the same IP/network.
	//
	// Port overlap conditions:
	//   1. Normal overlap: ports && <new_ports>
	//   2. New service is wildcard (ports=[0]): conflicts with anything
	//   3. Existing service is wildcard (ports @> ARRAY[0]): conflicts with anything
	portCondition := sq.Or{
		sq.Expr("ports && ?", s.ports),
		sq.Expr("ports @> ARRAY[0]::INTEGER[]"),
	}
	// If the new service uses wildcard port, it conflicts with any existing service
	if len(s.ports) == 1 && s.ports[0] == 0 {
		portCondition = append(portCondition, sq.Expr("TRUE"))
	}

	q := db.Select("1").
		From("service").
		Where(sq.And{
			sq.Eq{"network_id": s.networkID},
			sq.Expr("ip_addresses && ?", s.ipAddresses),
			portCondition,
		})

	// Exclude self in case of update
	if s.serviceID != nil {
		q = q.Where(sq.NotEq{"id": *s.serviceID})
	}
	sql, args, err := q.ToSql()
	if err != nil {
		return err
	}

	var ct int
	if err = tx.QueryRow(ctx, sql, args...).Scan(&ct); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// no existing entry, continue
	}
	if ct > 0 {
		return &pgconn.PgError{Code: pgerrcode.CheckViolation}
	}
	return nil
}

func validateIPAddresses(ipAddresses []models.InetAddress) error {
	for _, ip := range ipAddresses {
		if net.ParseIP(string(ip)) == nil {
			return fmt.Errorf("invalid IP address: %s", ip)
		}
	}
	return nil
}

// checkSnatIPConflict verifies that the proposed service IP addresses do not collide with
// SNAT or SelfIP ports already allocated on the same host/network. Both port types are
// allocated by the F5 agent from the same subnet and tracked as Neutron ports.
func (c *Controller) checkSnatIPConflict(ctx context.Context, networkID strfmt.UUID, ipAddresses []models.InetAddress, host string) error {
	usedIPs := make(map[string]struct{})
	for _, deviceOwner := range []string{neutron.SnatPortDeviceOwner, neutron.SelfIPDeviceOwner} {
		agentPorts, err := c.neutron.ListPorts(ctx, ports.ListOpts{
			NetworkID:   networkID.String(),
			DeviceOwner: deviceOwner,
		}, host)
		if err != nil {
			return fmt.Errorf("listing %s ports: %w", deviceOwner, err)
		}
		for _, p := range agentPorts {
			for _, fixedIP := range p.FixedIPs {
				usedIPs[fixedIP.IPAddress] = struct{}{}
			}
		}
	}

	for _, ip := range ipAddresses {
		if _, conflict := usedIPs[string(ip)]; conflict {
			return fmt.Errorf("%w: IP address %s conflicts with an allocated SNAT or SelfIP port on the same network",
				aerr.ErrSnatIPConflict, ip)
		}
	}
	return nil
}

// validatePorts checks wildcard port constraints: port 0 (wildcard) cannot be
// combined with other ports, and is not supported for the cp provider.
func validatePorts(ports []int32, provider string) error {
	for _, p := range ports {
		if p == 0 {
			if len(ports) != 1 {
				return fmt.Errorf("%w: port 0 (wildcard) cannot be combined with other ports", aerr.ErrInvalidPorts)
			}
			if provider == "cp" {
				return fmt.Errorf("%w: port 0 (wildcard) is not supported for cp provider", aerr.ErrInvalidPorts)
			}
		}
	}
	return nil
}

func (c *Controller) PostServiceServiceIDMigrateHandler(params service.PostServiceServiceIDMigrateParams, _ any) middleware.Responder {
	ctx := params.HTTPRequest.Context()
	var serviceResponse models.Service

	var currentHost, targetHost string
	var provider string
	var az *string
	var currentStatus string

	if err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", c.lockTimeout.Milliseconds())); err != nil {
			return err
		}

		// Get current service details
		sql, args := db.Select("host", "provider", "availability_zone", "status").
			From("service").
			Where("id = ?", params.ServiceID).
			Suffix("FOR UPDATE").
			MustSql()

		if err := tx.QueryRow(ctx, sql, args...).Scan(&currentHost, &provider, &az, &currentStatus); err != nil {
			return err
		}

		// Reject re-migration while in flight; resetting PENDING_UPDATE would prevent convergence.
		if currentStatus == string(models.ServiceStatusPENDINGUPDATE) {
			return aerr.ErrMigrationInProgress
		}

		// Determine target host
		if params.Body.TargetHost != "" {
			targetHost = params.Body.TargetHost

			// Validate target host exists and is healthy
			sql, args = db.Select("1").
				From("agents").
				Where("host = ?", targetHost).
				Where("enabled = true").
				Where("provider = ?", provider).
				Where(sq.Eq{"availability_zone": az}).
				Where("heartbeat_at > NOW() - INTERVAL '1 second' * ?",
					int(config.Global.Agent.AgentStaleTimeout.Seconds())).
				MustSql()

			var exists int
			if err := tx.QueryRow(ctx, sql, args...).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return aerr.ErrNotFound
				}
				return err
			}
		} else {
			// Find least-loaded agent (exclude current host)
			q := db.Select("agents.host", "COUNT(service.id) AS usage").
				From("agents").
				LeftJoin("service ON service.host = agents.host").
				Where(sq.And{
					sq.Eq{"agents.enabled": true},
					sq.Eq{"agents.provider": provider},
					sq.Eq{"agents.availability_zone": az},
					sq.NotEq{"agents.host": currentHost},
					sq.Expr("agents.heartbeat_at > NOW() - INTERVAL '1 second' * ?",
						int(config.Global.Agent.AgentStaleTimeout.Seconds())),
				}).
				GroupBy("agents.host").
				OrderBy("usage ASC", "agents.heartbeat_at DESC").
				Limit(1)

			sql, args, err := q.ToSql()
			if err != nil {
				return err
			}

			var usage int
			if err = tx.QueryRow(ctx, sql, args...).Scan(&targetHost, &usage); err != nil {
				return err
			}
		}

		if targetHost == currentHost {
			return aerr.ErrBadRequest
		}

		log.WithFields(log.Fields{
			"service": params.ServiceID,
			"from":    currentHost,
			"to":      targetHost,
		}).Info("Migrating service")

		// Update service host
		sql, args = db.Update("service").
			Set("host", targetHost).
			Set("status", models.ServiceStatusPENDINGUPDATE).
			Set("updated_at", sq.Expr("NOW()")).
			Where("id = ?", params.ServiceID).
			Suffix("RETURNING *").
			MustSql()

		if err := pgxscan.Get(ctx, tx, &serviceResponse, sql, args...); err != nil {
			return err
		}

		// Update all AVAILABLE endpoints to PENDING_UPDATE
		sql, args = db.Update("endpoint").
			Set("status", models.EndpointStatusPENDINGUPDATE).
			Set("updated_at", sq.Expr("NOW()")).
			Where("service_id = ?", params.ServiceID).
			Where("status = ?", models.EndpointStatusAVAILABLE).
			MustSql()

		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			return err
		}

		return nil
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return service.NewPostServiceServiceIDMigrateNotFound().WithPayload(&models.Error{
				Code:    http.StatusNotFound,
				Message: "Service not found or no available agent",
			})
		}
		if errors.Is(err, aerr.ErrNotFound) {
			return service.NewPostServiceServiceIDMigrateNotFound().WithPayload(&models.Error{
				Code:    http.StatusNotFound,
				Message: "Target agent not found or not healthy",
			})
		}
		if errors.Is(err, aerr.ErrBadRequest) {
			return service.NewPostServiceServiceIDMigrateBadRequest().WithPayload(&models.Error{
				Code:    http.StatusBadRequest,
				Message: "Service is already on the target host",
			})
		}
		if errors.Is(err, aerr.ErrMigrationInProgress) {
			return service.NewPostServiceServiceIDMigrateBadRequest().WithPayload(&models.Error{
				Code:    http.StatusBadRequest,
				Message: "Migration already in progress; wait for the service to become AVAILABLE before migrating again",
			})
		}
		if db.IsLockTimeout(err) {
			db.LogLockBlockers(ctx, c.pool, "service")
		}
		panic(err)
	}

	// Notify both agents
	db.NotifyService(c.pool, currentHost)
	db.NotifyService(c.pool, targetHost)

	return service.NewPostServiceServiceIDMigrateOK().WithPayload(&serviceResponse)
}
