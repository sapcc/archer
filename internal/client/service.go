// SPDX-FileCopyrightText: Copyright 2025 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/sethvargo/go-retry"

	"github.com/sapcc/archer/v2/client/service"
	"github.com/sapcc/archer/v2/models"
)

func toInetAddresses(addrs []string) []models.InetAddress {
	if addrs == nil {
		return nil
	}
	result := make([]models.InetAddress, len(addrs))
	for i, a := range addrs {
		result[i] = models.InetAddress(a)
	}
	return result
}

var ServiceOptions struct {
	ServiceList     `command:"list" description:"List Services"`
	ServiceEndpoint `command:"endpoint" description:"Service Endpoint Commands"`
	ServiceShow     `command:"show" description:"Show Service"`
	ServiceCreate   `command:"create" description:"Create Service"`
	ServiceSet      `command:"set" description:"Update Service"`
	ServiceDelete   `command:"delete" description:"Delete Service"`
	ServiceMigrate  `command:"migrate" description:"Migrate Service to another agent"`
}

type ServiceList struct {
	Tags             []string `long:"tags" description:"List services which have all given tag(s) (repeat option for multiple tags)"`
	AnyTags          []string `long:"any-tags" description:"List services which have any given tag(s) (repeat option for multiple tags)"`
	NotTags          []string `long:"not-tags" description:"Exclude services which have all given tag(s) (repeat option for multiple tags)"`
	NotAnyTags       []string `long:"not-any-tags" description:"Exclude services which have any given tag(s) (repeat option for multiple tags)"`
	Project          *string  `short:"p" long:"project" description:"List services in the given project (ID)"`
	Host             *string  `long:"host" description:"List services assigned to the given agent hostname"`
	Provider         *string  `long:"provider" description:"List services using the given provider" choice:"tenant" choice:"cp"`
	Status           *string  `long:"status" description:"List services with the given provisioning status" choice:"AVAILABLE" choice:"PENDING_CREATE" choice:"PENDING_UPDATE" choice:"PENDING_DELETE" choice:"UNAVAILABLE" choice:"ERROR_QUOTA" choice:"ERROR_CONFLICT"`
	AvailabilityZone *string  `long:"availability-zone" description:"List services in the given availability zone"`
	Network          *string  `long:"network" description:"List services on the given provider network (name or ID)"`
	Visibility       *string  `long:"visibility" description:"List services with the given visibility" choice:"private" choice:"public"`
	Enabled          bool     `long:"enabled" description:"List enabled services"`
	Disabled         bool     `long:"disabled" description:"List disabled services"`
}

func (*ServiceList) Execute(_ []string) error {
	var networkID *strfmt.UUID
	if ServiceOptions.ServiceList.Network != nil {
		id, err := ResolveNetworkID(*ServiceOptions.ServiceList.Network)
		if err != nil {
			return err
		}
		networkID = &id
	}

	params := service.NewGetServiceParams().
		WithTags(ServiceOptions.ServiceList.Tags).
		WithTagsAny(ServiceOptions.ServiceList.AnyTags).
		WithNotTags(ServiceOptions.ServiceList.NotTags).
		WithNotTagsAny(ServiceOptions.ServiceList.NotAnyTags).
		WithProjectID(ServiceOptions.ServiceList.Project).
		WithHost(ServiceOptions.ServiceList.Host).
		WithProvider(ServiceOptions.ServiceList.Provider).
		WithStatus(ServiceOptions.ServiceList.Status).
		WithAvailabilityZone(ServiceOptions.ServiceList.AvailabilityZone).
		WithNetworkID(networkID).
		WithVisibility(ServiceOptions.ServiceList.Visibility).
		WithEnabled(boolFlag(ServiceOptions.ServiceList.Enabled, ServiceOptions.ServiceList.Disabled))
	resp, err := ArcherClient.Service.GetService(params, nil)
	if err != nil {
		return err
	}
	DefaultColumns = []string{"id", "name", "ports", "enabled", "provider", "host", "status", "health_status", "visibility", "availability_zone", "project_id", "in_use"}
	return WriteTable(resp.GetPayload().Items)
}

type ServiceShow struct {
	Positional struct {
		Service string `description:"Service to display (name or ID)"`
	} `positional-args:"yes" required:"yes"`
}

func (*ServiceShow) Execute(_ []string) error {
	serviceID, err := ResolveServiceID(ServiceOptions.ServiceShow.Positional.Service)
	if err != nil {
		return err
	}
	params := service.NewGetServiceServiceIDParams().WithServiceID(serviceID)
	resp, err := ArcherClient.Service.GetServiceServiceID(params, nil)
	if err != nil {
		return err
	}

	return WriteTable(resp.GetPayload())
}

type ServiceCreate struct {
	Name              string   `short:"n" long:"name" description:"New service name"`
	Description       string   `long:"description" description:"Set service description"`
	Provider          *string  `long:"provider" description:"Provider type" choice:"tenant" choice:"cp"`
	Enable            bool     `long:"enable" description:"Enable service"`
	Disable           bool     `long:"disable" description:"Disable service"`
	Network           *string  `long:"network" description:"Network (name or ID, required for tenant provider)"`
	IPAddresses       []string `long:"ip-address" description:"IP Addresses of the providing service (IPv4 or IPv6), multiple addresses will be round robin load balanced." required:"true"`
	Port              []int32  `long:"port" description:"Port exposed by the service (repeat option to set multiple ports)"`
	AllPorts          bool     `long:"all-ports" description:"Expose all TCP ports (wildcard, equivalent to --port 0). Mutually exclusive with --port."`
	Protocol          *string  `long:"protocol" description:"Protocol type of the service" choice:"TCP" choice:"HTTP"`
	ProxyProtocol     bool     `long:"proxy-protocol" description:"Enable proxy protocol v2."`
	NoProxyProtocol   bool     `long:"no-proxy-protocol" description:"Disable proxy protocol v2."`
	RequireApproval   bool     `long:"require-approval" description:"Require explicit project approval for the service owner."`
	NoRequireApproval bool     `long:"no-require-approval" description:"Disable require approval for the service owner."`
	SnatPoolSize      *int32   `long:"snat-pool-size" description:"Number of SNAT IP addresses allocated for this service (1-8, f5 provider only). Leave unset for default behavior."`
	Tags              []string `long:"tag" description:"Tag to be added to the service (repeat option to set multiple tags)"`
	Visibility        *string  `long:"visibility" description:"Set global visibility of the service. For private visibility, RBAC policies can extend the visibility to specific projects" choice:"private" choice:"public"`
	Wait              bool     `long:"wait" description:"Wait for service to be ready"`
	AvailabilityZone  *string  `long:"availability-zone" description:"Availability zone for the service"`
}

func (*ServiceCreate) Execute(_ []string) error {
	// Validate: network is required for tenant provider
	if ServiceOptions.ServiceCreate.Network == nil {
		if ServiceOptions.ServiceCreate.Provider == nil || *ServiceOptions.ServiceCreate.Provider != "cp" {
			return errors.New("--network is required for tenant provider")
		}
	}

	// Handle --all-ports flag
	if ServiceOptions.ServiceCreate.AllPorts {
		if len(ServiceOptions.ServiceCreate.Port) > 0 {
			return errors.New("--all-ports and --port are mutually exclusive")
		}
		ServiceOptions.ServiceCreate.Port = []int32{0}
	} else if len(ServiceOptions.ServiceCreate.Port) == 0 {
		return errors.New("--port or --all-ports is required")
	}

	var networkID *strfmt.UUID
	if ServiceOptions.ServiceCreate.Network != nil {
		id, err := ResolveNetworkID(*ServiceOptions.ServiceCreate.Network)
		if err != nil {
			return err
		}
		networkID = &id
	}

	sv := models.Service{
		Name:             ServiceOptions.ServiceCreate.Name,
		Description:      ServiceOptions.ServiceCreate.Description,
		Provider:         ServiceOptions.ServiceCreate.Provider,
		Enabled:          boolFlag(ServiceOptions.ServiceCreate.Enable, ServiceOptions.ServiceCreate.Disable),
		NetworkID:        networkID,
		IPAddresses:      toInetAddresses(ServiceOptions.ServiceCreate.IPAddresses),
		Ports:            ServiceOptions.ServiceCreate.Port,
		Protocol:         ServiceOptions.ServiceCreate.Protocol,
		ProxyProtocol:    boolFlag(ServiceOptions.ServiceCreate.ProxyProtocol, ServiceOptions.ServiceCreate.NoProxyProtocol),
		RequireApproval:  boolFlag(ServiceOptions.ServiceCreate.RequireApproval, ServiceOptions.ServiceCreate.NoRequireApproval),
		SnatPoolSize:     ServiceOptions.ServiceCreate.SnatPoolSize,
		Tags:             ServiceOptions.ServiceCreate.Tags,
		Visibility:       ServiceOptions.ServiceCreate.Visibility,
		AvailabilityZone: ServiceOptions.ServiceCreate.AvailabilityZone,
	}
	resp, err := ArcherClient.Service.PostService(service.NewPostServiceParams().WithBody(&sv), nil)
	if err != nil {
		return err
	}

	var res *models.Service
	res = resp.GetPayload()
	if ServiceOptions.ServiceCreate.Wait {
		if res, err = waitForService(res.ID, false); err != nil {
			return err
		}
	}
	return WriteTable(res)
}

type ServiceSet struct {
	Positional struct {
		Service string `positional-arg-name:"service" description:"Service to set (name or ID)"`
	} `positional-args:"yes" required:"yes"`
	NoTags            bool     `long:"no-tag" description:"Clear tags associated with the service. Specify both --tag and --no-tag to overwrite current tags"`
	Tags              []string `long:"tag" description:"Tag to be added to the service (repeat option to set multiple tags)"`
	Description       *string  `long:"description" description:"Set service description"`
	Enable            bool     `long:"enable" description:"Enable service"`
	Disable           bool     `long:"disable" description:"Disable service"`
	IPAddresses       []string `long:"ip-address" description:"IP Addresses of the providing service (IPv4 or IPv6), multiple addresses will be round robin load balanced."`
	Name              *string  `long:"name" description:"Service name"`
	Port              []int32  `long:"port" description:"Port exposed by the service (repeat option to set multiple ports)"`
	Protocol          *string  `long:"protocol" description:"Protocol type of the service" choice:"TCP" choice:"HTTP"`
	ProxyProtocol     bool     `long:"proxy-protocol" description:"Enable proxy protocol v2."`
	NoProxyProtocol   bool     `long:"no-proxy-protocol" description:"Disable proxy protocol v2."`
	RequireApproval   bool     `long:"require-approval" description:"Require explicit project approval for the service owner."`
	NoRequireApproval bool     `long:"no-require-approval" description:"Disable require approval for the service owner."`
	SnatPoolSize      *int32   `long:"snat-pool-size" description:"Number of SNAT IP addresses allocated for this service (1-8, f5 provider only)."`
	Visibility        *string  `long:"visibility" description:"Set global visibility of the service. For private visibility, RBAC policies can extend the visibility to specific projects" choice:"private" choice:"public"`
	Wait              bool     `long:"wait" description:"Wait for service to be ready"`
}

func (*ServiceSet) Execute(_ []string) error {
	serviceID, err := ResolveServiceID(ServiceOptions.ServiceSet.Positional.Service)
	if err != nil {
		return err
	}

	tags := make([]string, 0)
	if ServiceOptions.ServiceSet.NoTags {
		tags = append(tags, ServiceOptions.ServiceSet.Tags...)
	} else {
		params := service.
			NewGetServiceServiceIDParams().
			WithServiceID(serviceID)
		resp, err := ArcherClient.Service.GetServiceServiceID(params, nil)
		if err != nil {
			var getServiceServiceIDNotFound *service.GetServiceServiceIDNotFound
			if errors.As(err, &getServiceServiceIDNotFound) {
				return errors.New("not found")
			}

			return err
		}

		tags = append(ServiceOptions.ServiceSet.Tags, resp.Payload.Tags...)
	}

	sv := models.ServiceUpdatable{
		Description:     ServiceOptions.ServiceSet.Description,
		Enabled:         boolFlag(ServiceOptions.ServiceSet.Enable, ServiceOptions.ServiceSet.Disable),
		IPAddresses:     toInetAddresses(ServiceOptions.ServiceSet.IPAddresses),
		Name:            ServiceOptions.ServiceSet.Name,
		Ports:           ServiceOptions.ServiceSet.Port,
		Protocol:        ServiceOptions.ServiceSet.Protocol,
		ProxyProtocol:   boolFlag(ServiceOptions.ServiceSet.ProxyProtocol, ServiceOptions.ServiceSet.NoProxyProtocol),
		RequireApproval: boolFlag(ServiceOptions.ServiceSet.RequireApproval, ServiceOptions.ServiceSet.NoRequireApproval),
		SnatPoolSize:    ServiceOptions.ServiceSet.SnatPoolSize,
		Tags:            tags,
		Visibility:      ServiceOptions.ServiceSet.Visibility,
	}

	params := service.
		NewPutServiceServiceIDParams().
		WithServiceID(serviceID).
		WithBody(&sv)
	resp, err := ArcherClient.Service.PutServiceServiceID(params, nil)
	if err != nil {
		return err
	}

	var res *models.Service
	res = resp.GetPayload()
	if ServiceOptions.ServiceSet.Wait {
		if res, err = waitForService(res.ID, false); err != nil {
			return err
		}
	}
	return WriteTable(res)
}

type ServiceDelete struct {
	Positional struct {
		Service string `description:"Service to delete (name or ID)"`
	} `positional-args:"yes" required:"yes"`
	Cascade bool `long:"cascade" description:"Delete all associated endpoints along with the service"`
	Wait    bool `long:"wait" description:"Wait for endpoint to be deleted"`
}

func (*ServiceDelete) Execute(_ []string) error {
	serviceID, err := ResolveServiceID(ServiceOptions.ServiceDelete.Positional.Service)
	if err != nil {
		return err
	}

	params := service.
		NewDeleteServiceServiceIDParams().
		WithServiceID(serviceID).
		WithCascade(&ServiceOptions.ServiceDelete.Cascade)
	_, err = ArcherClient.Service.DeleteServiceServiceID(params, nil)
	if err != nil {
		return err
	}

	if ServiceOptions.ServiceDelete.Wait {
		if _, err = waitForService(params.ServiceID, true); err != nil {
			return err
		}
	}
	return err
}

type ServiceMigrate struct {
	Positional struct {
		Service string `description:"Service to migrate (name or ID)"`
	} `positional-args:"yes" required:"yes"`
	TargetHost *string `long:"target-host" description:"Target agent hostname. If not specified, least-loaded agent is selected."`
	Wait       bool    `long:"wait" description:"Wait for service migration to complete"`
}

func (*ServiceMigrate) Execute(_ []string) error {
	serviceID, err := ResolveServiceID(ServiceOptions.ServiceMigrate.Positional.Service)
	if err != nil {
		return err
	}

	body := service.PostServiceServiceIDMigrateBody{}
	if ServiceOptions.ServiceMigrate.TargetHost != nil {
		body.TargetHost = *ServiceOptions.ServiceMigrate.TargetHost
	}

	params := service.
		NewPostServiceServiceIDMigrateParams().
		WithServiceID(serviceID).
		WithBody(body)
	resp, err := ArcherClient.Service.PostServiceServiceIDMigrate(params, nil)
	if err != nil {
		return err
	}

	var res *models.Service
	res = resp.GetPayload()
	if ServiceOptions.ServiceMigrate.Wait {
		if res, err = waitForService(res.ID, false); err != nil {
			return err
		}
	}
	return WriteTable(res)
}

type ServiceEndpoint struct {
	Service               string `long:"service" description:"Service (name or ID)" required:"true"`
	ServiceEndpointList   `command:"list" description:"List Service Endpoints"`
	ServiceEndpointAccept `command:"accept" description:"Accept Service Endpoint"`
	ServiceEndpointReject `command:"reject" description:"Reject Service Endpoint"`
}

type ServiceEndpointList struct {
}

func (*ServiceEndpointList) Execute(_ []string) error {
	serviceID, err := ResolveServiceID(ServiceOptions.Service)
	if err != nil {
		return err
	}

	params := service.NewGetServiceServiceIDEndpointsParams().
		WithServiceID(serviceID)
	resp, err := ArcherClient.Service.GetServiceServiceIDEndpoints(params, nil)
	if err != nil {
		return err
	}

	Table.AppendHeader(table.Row{"ID", "Project", "Status", "Service"})
	for _, ep := range resp.Payload.Items {
		Table.AppendRow(table.Row{ep.ID, ep.ProjectID, ep.Status, serviceID})
	}
	Table.Render()
	return nil
}

type ServiceEndpointAccept struct {
	Endpoints []strfmt.UUID `long:"endpoint" description:"Accept endpoint (repeat option to accept multiple endpoints)"`
	Projects  []strfmt.UUID `long:"project" description:"Accept all endpoints of project (repeat option to accept multiple projects)"`
}

func (*ServiceEndpointAccept) Execute(_ []string) error {
	serviceID, err := ResolveServiceID(ServiceOptions.Service)
	if err != nil {
		return err
	}

	var projects []models.Project
	for _, project := range ServiceOptions.ServiceEndpointAccept.Projects {
		projects = append(projects, models.Project(project.String()))
	}
	consumerList := models.EndpointConsumerList{
		EndpointIds: ServiceOptions.ServiceEndpointAccept.Endpoints,
		ProjectIds:  projects,
	}

	params := service.
		NewPutServiceServiceIDAcceptEndpointsParams().
		WithServiceID(serviceID).
		WithBody(&consumerList)
	resp, err := ArcherClient.Service.PutServiceServiceIDAcceptEndpoints(params, nil)
	if err != nil {
		return err
	}

	Table.AppendHeader(table.Row{"ID", "Project", "Status", "Service"})
	for _, ep := range resp.Payload {
		Table.AppendRow(table.Row{ep.ID, ep.ProjectID, ep.Status, serviceID})
	}
	Table.Render()
	return nil
}

type ServiceEndpointReject struct {
	Endpoints []strfmt.UUID `long:"endpoint" description:"Reject endpoint (repeat option to reject multiple endpoints)"`
	Projects  []strfmt.UUID `long:"project" description:"Reject all endpoints of project (repeat option to reject multiple projects)"`
}

func (*ServiceEndpointReject) Execute(_ []string) error {
	serviceID, err := ResolveServiceID(ServiceOptions.Service)
	if err != nil {
		return err
	}

	var projects []models.Project
	for _, project := range ServiceOptions.ServiceEndpointReject.Projects {
		projects = append(projects, models.Project(project.String()))
	}
	consumerList := models.EndpointConsumerList{
		EndpointIds: ServiceOptions.ServiceEndpointReject.Endpoints,
		ProjectIds:  projects,
	}

	params := service.
		NewPutServiceServiceIDRejectEndpointsParams().
		WithServiceID(serviceID).
		WithBody(&consumerList)
	resp, err := ArcherClient.Service.PutServiceServiceIDRejectEndpoints(params, nil)
	if err != nil {
		return err
	}

	Table.AppendHeader(table.Row{"ID", "Project", "Status", "Service"})
	for _, ep := range resp.Payload {
		Table.AppendRow(table.Row{ep.ID, ep.ProjectID, ep.Status, serviceID})
	}
	Table.Render()
	return nil
}

func init() {
	if _, err := Parser.AddCommand("service", "Services",
		"Service Commands.", &ServiceOptions); err != nil {
		panic(err)
	}
}

func waitForService(id strfmt.UUID, deleted bool) (*models.Service, error) {
	var res *models.Service

	b := retry.NewConstant(1 * time.Second)
	ctx := context.Background()
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	if err := retry.Do(ctx, b, func(ctx context.Context) error {
		params := service.NewGetServiceServiceIDParams().WithServiceID(id)
		r, err := ArcherClient.Service.GetServiceServiceID(params, nil)
		if err != nil {
			var getServiceServiceIDNotFound *service.GetServiceServiceIDNotFound
			if errors.As(err, &getServiceServiceIDNotFound) && deleted {
				return nil
			}
			return err
		}

		res = r.GetPayload()
		if deleted || res.Status != models.ServiceStatusAVAILABLE {
			return retry.RetryableError(errors.New("service not processed"))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return res, nil
}
