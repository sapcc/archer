// SPDX-FileCopyrightText: Copyright 2025 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	policy "github.com/databus23/goslo.policy"
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag/conv"
	"github.com/gophercloud/gophercloud/v2/testhelper/fixture"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sapcc/go-bits/gopherpolicy"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"

	"github.com/sapcc/archer/v2/internal/config"
	"github.com/sapcc/archer/v2/internal/db"
	"github.com/sapcc/archer/v2/models"
	"github.com/sapcc/archer/v2/restapi/operations/endpoint"
	"github.com/sapcc/archer/v2/restapi/operations/service"
)

var (
	networkId      = strfmt.UUID("7e0be670-deb6-45d2-af1a-f8ca524f5ac4")
	testProject1   = models.Project("test-project-1")
	testProject2   = models.Project("test-project-2")
	headerProject1 = http.Request{Header: http.Header{"X-Project-Id": []string{string(testProject1)}}, URL: &url.URL{}}
	headerProject2 = http.Request{Header: http.Header{"X-Project-Id": []string{string(testProject2)}}, URL: &url.URL{}}
	testService    = models.Service{
		Name:        "test",
		NetworkID:   &networkId,
		IPAddresses: []models.InetAddress{"1.2.3.4"},
		Ports:       []int32{0},
		ProjectID:   testProject1,
	}
)

func (t *SuiteTest) addAgent(az *string) {
	sql, args := db.Insert("agents").
		Columns("host", "availability_zone", "physnet", "heartbeat_at").
		Values("test-host", az, config.Global.Agent.PhysicalNetwork, sq.Expr("NOW()")).
		Suffix("ON CONFLICT DO NOTHING").
		MustSql()
	if _, err := t.c.pool.Exec(context.Background(), sql, args...); err != nil {
		t.FailNow("Failed inserting agent host", err)
	}
}

func (t *SuiteTest) createService(svc models.Service) strfmt.UUID {
	t.addAgent(nil)
	t.ResetHttpServer()
	t.setupNeutronHandlersForServiceCreate(*svc.NetworkID)
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc},
		nil)

	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	payload := res.(*service.PostServiceCreated).Payload
	assert.Equal(t.T(), networkId, *payload.NetworkID)
	return payload.ID
}

func (t *SuiteTest) TestGetServiceHandler() {
	serviceId := t.createService(testService)

	header := headerProject1
	header.URL = new(url.URL)
	res := t.c.GetServiceHandler(service.GetServiceParams{HTTPRequest: &header}, nil)
	assert.IsType(t.T(), &service.GetServiceOK{}, res)
	services := res.(*service.GetServiceOK)
	assert.Len(t.T(), services.Payload.Items, 1)
	assert.Equal(t.T(), serviceId, services.Payload.Items[0].ID)
	assert.Equal(t.T(), &networkId, services.Payload.Items[0].NetworkID)
	assert.Zero(t.T(), services.Payload.Items[0].InUse)
}

func (t *SuiteTest) TestGetServiceHandlerFilters() {
	serviceID := t.createService(testService)
	az := "test-az"
	_, err := t.c.pool.Exec(t.ctx, "UPDATE service SET availability_zone = $1 WHERE id = $2", az, serviceID)
	assert.NoError(t.T(), err)

	header := headerProject1
	header.URL = new(url.URL)
	res := t.c.GetServiceHandler(service.GetServiceParams{
		HTTPRequest:      &header,
		Host:             new("test-host"),
		Provider:         new("tenant"),
		Status:           new("PENDING_CREATE"),
		AvailabilityZone: &az,
		NetworkID:        &networkId,
		Visibility:       new("private"),
		Enabled:          new(true),
	}, nil)
	assert.IsType(t.T(), &service.GetServiceOK{}, res)
	assert.Len(t.T(), res.(*service.GetServiceOK).Payload.Items, 1)

	res = t.c.GetServiceHandler(service.GetServiceParams{
		HTTPRequest: &header,
		Host:        new("other-host"),
	}, nil)
	assert.IsType(t.T(), &service.GetServiceOK{}, res)
	assert.Empty(t.T(), res.(*service.GetServiceOK).Payload.Items)
}

func (t *SuiteTest) TestGetServiceHandlerUnknownSortColumn() {
	header := headerProject1
	header.URL = new(url.URL)
	res := t.c.GetServiceHandler(service.GetServiceParams{HTTPRequest: &header, Sort: conv.Pointer("unknown")}, nil)
	assert.IsType(t.T(), &service.GetServiceBadRequest{}, res)
	assert.Equal(t.T(), "Unknown sort column.", res.(*service.GetServiceBadRequest).Payload.Message)
}

func (t *SuiteTest) TestGetServiceHandlerEmptyGet() {
	// empty get from random uuid
	u := strfmt.UUID("30971832-4f4d-4068-97fb-b0cfe816cae0")

	res := t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: u},
		nil)

	// not found
	assert.IsType(t.T(), &service.GetServiceServiceIDNotFound{}, res)
}

func (t *SuiteTest) TestServicePost() {
	// post and get
	serviceId := t.createService(testService)

	res := t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	assert.Zero(t.T(), res.(*service.GetServiceServiceIDOK).Payload.InUse)
}

func (t *SuiteTest) TestServicePostScoped() {
	serviceId := t.createService(testService)

	res := t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
}

func (t *SuiteTest) TestServiceAZPost() {
	// post and get
	testServiceWithAZ := testService
	testServiceWithAZ.AvailabilityZone = conv.Pointer("test-az")

	t.setupNeutronHandlersForServiceCreate(networkId)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1,
		Body: &testServiceWithAZ}, nil)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "No available host agent found.", res.(*service.PostServiceConflict).Payload.Message)

	t.addAgent(conv.Pointer("test-az"))
	res = t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1,
		Body: &testServiceWithAZ}, nil)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
}

func (t *SuiteTest) TestServicePostOneConnectionPool() {
	// Every query of the post runs on the transaction, so the post needs only
	// the one connection the transaction holds.
	cfg, err := pgxpool.ParseConfig(config.Global.Database.Connection)
	if err != nil {
		t.FailNow("Failed parsing connection string", err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.FailNow("Failed connecting to Database", err)
	}
	defer pool.Close()
	c := NewController(pool, t.c.spec, t.c.neutron, nil)

	t.addAgent(nil)
	t.setupNeutronHandlersForServiceCreate(networkId)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc := testService
	res := c.PostServiceHandler(service.PostServiceParams{HTTPRequest: headerProject1.WithContext(ctx),
		Body: &svc}, nil)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
}

func (t *SuiteTest) TestServicePostPorts() {
	// post and get
	serviceId := t.createService(testService)
	testServiceOtherPort := testService
	testServiceOtherPort.Ports = []int32{8080, 9090, 10000}

	res := t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
}

func (t *SuiteTest) TestServicePostConflictPorts() {
	// post and get
	t.createService(testService)

	// same IP with same wildcard port -> conflict
	testServiceSamePort := testService
	testServiceSamePort.Ports = []int32{0}

	t.ResetHttpServer()
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testServiceSamePort},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "Entry for network_id, ip_address and port(s) already exists.",
		res.(*service.PostServiceConflict).Payload.Message)
}

func (t *SuiteTest) TestServicePostSnatIPConflict() {
	// Mock Neutron to return a SNAT port with the same IP we're trying to use
	t.addAgent(nil)
	t.ResetHttpServer()
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)
	t.fakeServer.Mux.HandleFunc("GET /v2.0/ports", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ports": [{"id": "snat-port-1", "network_id": "` + string(networkId) + `", "device_owner": "network:f5snat", "device_id": "other-service", "fixed_ips": [{"subnet_id": "sub1", "ip_address": "1.2.3.4"}], "mac_address": "fa:16:3e:00:00:01"}]}`))
	})

	svc := testService
	svc.IPAddresses = []models.InetAddress{"1.2.3.4"}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc}, nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Contains(t.T(), res.(*service.PostServiceConflict).Payload.Message,
		"conflicts with an allocated SNAT or SelfIP port")
}

func (t *SuiteTest) TestServicePostSelfIPConflict() {
	// Mock Neutron to return a SelfIP port with the same IP we're trying to use
	t.addAgent(nil)
	t.ResetHttpServer()
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)
	t.fakeServer.Mux.HandleFunc("GET /v2.0/ports", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ports": [{"id": "selfip-port-1", "network_id": "` + string(networkId) + `", "device_owner": "network:f5selfip", "device_id": "a0304c3a-4f08-4c43-88af-d796509c97d2", "fixed_ips": [{"subnet_id": "a0304c3a-4f08-4c43-88af-d796509c97d2", "ip_address": "1.2.3.4"}], "mac_address": "fa:16:3e:00:00:02"}]}`))
	})

	svc := testService
	svc.IPAddresses = []models.InetAddress{"1.2.3.4"}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc}, nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Contains(t.T(), res.(*service.PostServiceConflict).Payload.Message,
		"conflicts with an allocated SNAT or SelfIP port")
}

func (t *SuiteTest) TestServicePostSnatIPNoConflict() {
	// Mock Neutron to return a SNAT port with a different IP
	t.addAgent(nil)
	t.ResetHttpServer()
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)
	t.fakeServer.Mux.HandleFunc("GET /v2.0/ports", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ports": [{"id": "snat-port-1", "network_id": "` + string(networkId) + `", "device_owner": "network:f5snat", "device_id": "other-service", "fixed_ips": [{"subnet_id": "sub1", "ip_address": "9.9.9.9"}], "mac_address": "fa:16:3e:00:00:01"}]}`))
	})

	svc := testService
	svc.IPAddresses = []models.InetAddress{"1.2.3.4"}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc}, nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
}

func (t *SuiteTest) TestServicePostWildcardConflictsWithSpecificPort() {
	// Create a service with specific ports
	testServiceSpecific := testService
	testServiceSpecific.Ports = []int32{80, 443}
	t.createService(testServiceSpecific)

	// Try to create a wildcard service on same IP -> conflict
	testServiceWildcard := testService
	testServiceWildcard.Ports = []int32{0}

	t.ResetHttpServer()
	t.setupNeutronHandlersForServiceCreate(networkId)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testServiceWildcard},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "Entry for network_id, ip_address and port(s) already exists.",
		res.(*service.PostServiceConflict).Payload.Message)
}

func (t *SuiteTest) TestServicePostSpecificPortConflictsWithWildcard() {
	// Create a wildcard service
	t.createService(testService) // ports: [0]

	// Try to create a specific-port service on same IP -> conflict
	testServiceSpecific := testService
	testServiceSpecific.Ports = []int32{443}

	t.ResetHttpServer()
	t.setupNeutronHandlersForServiceCreate(networkId)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testServiceSpecific},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "Entry for network_id, ip_address and port(s) already exists.",
		res.(*service.PostServiceConflict).Payload.Message)
}

func (t *SuiteTest) TestServicePostWildcardMixedPortsRejected() {
	// Port 0 cannot be combined with other ports -> 400
	testServiceMixed := testService
	testServiceMixed.Ports = []int32{0, 1234}

	t.addAgent(nil)
	t.ResetHttpServer()
	t.setupNeutronHandlersForServiceCreate(networkId)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testServiceMixed},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceBadRequest{}, res)
	assert.Contains(t.T(), res.(*service.PostServiceBadRequest).Payload.Message,
		"port 0 (wildcard) cannot be combined with other ports")
}

func (t *SuiteTest) TestServicePostWildcardCPProviderRejected() {
	// Port 0 is not supported for cp provider -> 400
	testServiceCP := models.Service{
		Name:        "test-cp",
		IPAddresses: []models.InetAddress{"1.2.3.4"},
		Ports:       []int32{0},
		ProjectID:   testProject1,
		Provider:    conv.Pointer("cp"),
	}

	// Insert a cp agent
	sql, args := db.Insert("agents").
		Columns("host", "availability_zone", "provider", "physnet", "heartbeat_at").
		Values("test-host-cp", nil, "cp", config.Global.Agent.PhysicalNetwork, sq.Expr("NOW()")).
		Suffix("ON CONFLICT DO NOTHING").
		MustSql()
	_, err := t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testServiceCP},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceBadRequest{}, res)
	assert.Contains(t.T(), res.(*service.PostServiceBadRequest).Payload.Message,
		"port 0 (wildcard) is not supported for cp provider")
}

func (t *SuiteTest) TestServicePostQuotaMet() {
	config.Global.Quota.Enabled = true
	config.Global.Quota.DefaultQuotaService = 0
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testService},
		nil)
	config.Global.Quota.Enabled = false
	fmt.Print(res)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceForbidden{}, res)
	assert.Equal(t.T(), "Quota has been met for Resource: service", res.(*service.PostServiceForbidden).Payload.Message)
}

func (t *SuiteTest) TestServicePostNetworkNotFound() {
	testServiceUnknownNetwork := testService
	unknownNetwork := strfmt.UUID("c655688a-f4e3-4117-a4fe-30f73fce2950")
	testServiceUnknownNetwork.NetworkID = &unknownNetwork
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1,
		Body: &testServiceUnknownNetwork}, nil)

	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "Network not found.", res.(*service.PostServiceConflict).Payload.Message)
}

func (t *SuiteTest) TestServicePostNetworkNotAccessible() {
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject2,
		Body: &testService}, nil)

	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "Network not accessible.", res.(*service.PostServiceConflict).Payload.Message)
}

func (t *SuiteTest) TestServicePostNetwortNoIpAvailability() {
	t.addAgent(nil)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpNoAvailabilityResponseFixture, http.StatusOK)
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1,
		Body: &testService}, nil)

	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "No available IP addresses in network.",
		res.(*service.PostServiceConflict).Payload.Message)
}

func (t *SuiteTest) TestServiceNegativeAZPost() {
	t.addAgent(conv.Pointer("test-az")) // only az-aware agent
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1,
		Body: &testService}, nil)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "No available host agent found.", res.(*service.PostServiceConflict).Payload.Message)
}

type TestEnforcerDenyAll struct{}

func (t *TestEnforcerDenyAll) Enforce(_ string, _ policy.Context) bool {
	return false
}

func (t *SuiteTest) TestServicePostNotTenant() {
	testServiceNotTenantProvider := testService
	testServiceNotTenantProvider.Provider = conv.Pointer("cp")
	testServiceNotTenantProvider.Ports = []int32{80}
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1,
		Body: &testServiceNotTenantProvider}, &gopherpolicy.Token{Enforcer: &TestEnforcerDenyAll{}})

	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceForbidden{}, res)
}

func (t *SuiteTest) TestServicePostNoAgentFound() {
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1,
		Body: &testService}, nil)

	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)
	assert.Equal(t.T(), "No available host agent found.", res.(*service.PostServiceConflict).Payload.Message)
}

func (t *SuiteTest) TestServiceScopedGetFromOtherProject() {
	// post and get
	serviceId := t.createService(testService)

	res := t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &headerProject2, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDNotFound{}, res)

	// change visibility to public
	visibility := models.ServiceVisibilityPublic
	res = t.c.PutServiceServiceIDHandler(
		service.PutServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId,
			Body: &models.ServiceUpdatable{Visibility: &visibility}},
		nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDOK{}, res)

	res = t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &headerProject2, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
}

func (t *SuiteTest) TestServicePut() {
	// post and get
	serviceId := t.createService(testService)

	name := "test2"
	res := t.c.PutServiceServiceIDHandler(
		service.PutServiceServiceIDParams{HTTPRequest: &http.Request{},
			ServiceID: serviceId, Body: &models.ServiceUpdatable{Name: &name}},
		nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDOK{}, res)

	// get -> updated
	res = t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	assert.Equal(t.T(), "test2", res.(*service.GetServiceServiceIDOK).Payload.Name)

	// not found
	res = t.c.PutServiceServiceIDHandler(
		service.PutServiceServiceIDParams{HTTPRequest: &http.Request{},
			ServiceID: "11fb8be3-6154-4244-80f1-6b0bef94aa1e",
			Body:      &models.ServiceUpdatable{Name: &name}},
		nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDNotFound{}, res)
}

func (t *SuiteTest) TestServiceDelete() {
	// create, delete, get
	// post and get
	serviceId := t.createService(testService)

	// delete
	res := t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDAccepted{}, res)

	// not found
	res = t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	assert.Equal(t.T(), models.ServiceStatusPENDINGDELETE, res.(*service.GetServiceServiceIDOK).Payload.Status)

	// delete not found
	res = t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1,
			ServiceID: "11fb8be3-6154-4244-80f1-6b0bef94aa1e"},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDNotFound{}, res)
}

// TestServiceDeleteLockContention reproduces the incident: a concurrent holder
// keeps a FOR UPDATE lock on the service row while the DELETE handler tries to
// acquire it. With the bounded lock_timeout the handler must fail fast with a
// lock-timeout panic well before the (30s) request deadline, rather than
// blocking and panicking on a cancelled context. The recovery middleware maps
// that panic to a retryable 503 (see the middlewares package tests).
func (t *SuiteTest) TestServiceDeleteLockContention() {
	serviceId := t.createService(testService)

	// Shorten the lock timeout for the test and restore it afterwards.
	orig := t.c.lockTimeout
	t.c.lockTimeout = 500 * time.Millisecond
	defer func() { t.c.lockTimeout = orig }()

	// Hold a FOR UPDATE lock on the service row in a separate transaction,
	// simulating an agent mid-reconcile.
	holderTx, err := t.c.pool.Begin(context.Background())
	assert.NoError(t.T(), err)
	defer func() { _ = holderTx.Rollback(context.Background()) }()

	sql, args := db.Select("id").From("service").
		Where("id = ?", serviceId).Suffix("FOR UPDATE").MustSql()
	var lockedID strfmt.UUID
	assert.NoError(t.T(), holderTx.QueryRow(context.Background(), sql, args...).Scan(&lockedID))

	// The DELETE handler should panic with a lock-timeout error promptly
	// (bounded by lock_timeout), not hang until the request deadline.
	start := time.Now()
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		t.c.DeleteServiceServiceIDHandler(
			service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
			nil)
	}()
	elapsed := time.Since(start)

	assert.Less(t.T(), elapsed, 5*time.Second, "handler should fail fast on lock timeout")
	err, ok := recovered.(error)
	assert.True(t.T(), ok, "handler should panic with an error")
	assert.True(t.T(), db.IsLockTimeout(err), "panic should be a lock_timeout error, got: %v", recovered)
}

// TestLogLockBlockersIntegration verifies against a real Postgres that
// LogLockBlockers finds the session actually holding a lock on the service row
// and reports it. A dedicated connection with a recognizable application_name
// holds a FOR UPDATE lock inside an open transaction (mirroring an agent
// mid-reconcile); LogLockBlockers must surface that connection.
func (t *SuiteTest) TestLogLockBlockersIntegration() {
	serviceId := t.createService(testService)

	// Acquire a separate connection whose application_name we control, so we can
	// unambiguously recognize it in the diagnostic output.
	holder, err := t.c.pool.Acquire(context.Background())
	assert.NoError(t.T(), err)
	defer holder.Release()

	_, err = holder.Exec(context.Background(), "SET application_name = 'archer-test-holder'")
	assert.NoError(t.T(), err)

	holderTx, err := holder.Begin(context.Background())
	assert.NoError(t.T(), err)
	defer func() { _ = holderTx.Rollback(context.Background()) }()

	sql, args := db.Select("id").From("service").
		Where("id = ?", serviceId).Suffix("FOR UPDATE").MustSql()
	var lockedID strfmt.UUID
	assert.NoError(t.T(), holderTx.QueryRow(context.Background(), sql, args...).Scan(&lockedID))

	hook := logtest.NewGlobal()
	defer hook.Reset()

	db.LogLockBlockers(context.Background(), t.c.pool, "service")

	// Find the error-level entry naming our holder connection.
	var found *logrus.Entry
	for _, e := range hook.AllEntries() {
		if e.Level == logrus.ErrorLevel && e.Data["application_name"] == "archer-test-holder" {
			found = e
			break
		}
	}
	if assert.NotNil(t.T(), found, "LogLockBlockers should report the holding session") {
		assert.Equal(t.T(), "service", found.Data["relation"])
		assert.Contains(t.T(), found.Data["blocker_query"], "FOR UPDATE")
		assert.NotEmpty(t.T(), found.Data["blocker_pid"])
	}
}

func (t *SuiteTest) TestServiceDuplicatePayload() {
	t.setupNeutronHandlersForServiceCreate(networkId)

	t.addAgent(conv.Pointer("zone1"))
	s := models.Service{
		Name:             "test",
		NetworkID:        &networkId,
		IPAddresses:      []models.InetAddress{"1.2.3.4"},
		Ports:            []int32{0},
		AvailabilityZone: conv.Pointer("zone1"),
	}

	// post two identical services
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &s},
		nil)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	res = t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &s},
		nil)
	assert.IsType(t.T(), &service.PostServiceConflict{}, res)

	// create a second service with a different ip
	s.IPAddresses = []models.InetAddress{"1.2.3.5"}
	serviceID := t.createService(s)

	// update to 1.2.3.4 -> conflict
	res = t.c.PutServiceServiceIDHandler(
		service.PutServiceServiceIDParams{HTTPRequest: &headerProject1,
			ServiceID: serviceID, Body: &models.ServiceUpdatable{IPAddresses: []models.InetAddress{"1.2.3.4"}}},
		nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDConflict{}, res)
}

func (t *SuiteTest) TestServiceDeleteInUse() {
	serviceId := t.createService(testService)
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// delete conflict
	res := t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDConflict{}, res)

	// get ok
	res = t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
}

func (t *SuiteTest) TestServiceDeleteCascade() {
	// Create service with multiple endpoints in different states
	serviceId := t.createService(testService)

	// Create endpoints
	network1 := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	network2 := strfmt.UUID("a97c6721-32d9-436d-9cd1-5327d65de67b")
	ep1 := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network1})
	ep2 := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network2})

	// Set ep2 to AVAILABLE (simulate agent processed it)
	sql, args := db.Update("endpoint").
		Set("status", models.EndpointStatusAVAILABLE).
		Where("id = ?", ep2.ID).
		MustSql()
	_, err := t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	// Without cascade: delete should fail (endpoints in use)
	cascade := false
	res := t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId, Cascade: &cascade},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDConflict{}, res)

	// With cascade: delete should succeed
	cascade = true
	res = t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId, Cascade: &cascade},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDAccepted{}, res)

	// Verify service is in PENDING_DELETE state
	res = t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	assert.Equal(t.T(), models.ServiceStatusPENDINGDELETE, res.(*service.GetServiceServiceIDOK).Payload.Status)

	// Verify both endpoints were transitioned to PENDING_DELETE
	var ep1Status, ep2Status models.EndpointStatus
	epSQL, epArgs := db.Select("status").From("endpoint").Where("id = ?", ep1.ID).MustSql()
	err = t.c.pool.QueryRow(context.Background(), epSQL, epArgs...).Scan(&ep1Status)
	assert.NoError(t.T(), err)
	assert.Equal(t.T(), models.EndpointStatusPENDINGDELETE, ep1Status)

	epSQL, epArgs = db.Select("status").From("endpoint").Where("id = ?", ep2.ID).MustSql()
	err = t.c.pool.QueryRow(context.Background(), epSQL, epArgs...).Scan(&ep2Status)
	assert.NoError(t.T(), err)
	assert.Equal(t.T(), models.EndpointStatusPENDINGDELETE, ep2Status)
}

func (t *SuiteTest) TestServiceDeleteCascadeWithMixedEndpointStates() {
	// Test cascade deletion with endpoints in various states
	serviceId := t.createService(testService)

	// Create endpoints
	network1 := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	network2 := strfmt.UUID("a97c6721-32d9-436d-9cd1-5327d65de67b")
	network3 := strfmt.UUID("b88c7832-43ea-547e-0ce1-6499623ff59c")
	ep1 := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network1}) // PENDING_CREATE
	ep2 := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network2})
	ep3 := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network3})

	// Set ep2 to AVAILABLE
	sql, args := db.Update("endpoint").
		Set("status", models.EndpointStatusAVAILABLE).
		Where("id = ?", ep2.ID).
		MustSql()
	_, err := t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	// Set ep3 to REJECTED
	sql, args = db.Update("endpoint").
		Set("status", models.EndpointStatusREJECTED).
		Where("id = ?", ep3.ID).
		MustSql()
	_, err = t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	// Cascade delete
	cascade := true
	res := t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId, Cascade: &cascade},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDAccepted{}, res)

	// Verify all endpoints were transitioned to PENDING_DELETE
	for _, epID := range []strfmt.UUID{ep1.ID, ep2.ID, ep3.ID} {
		var status models.EndpointStatus
		epSQL, epArgs := db.Select("status").From("endpoint").Where("id = ?", epID).MustSql()
		err = t.c.pool.QueryRow(context.Background(), epSQL, epArgs...).Scan(&status)
		assert.NoError(t.T(), err)
		assert.Equal(t.T(), models.EndpointStatusPENDINGDELETE, status, "endpoint %s should be PENDING_DELETE", epID)
	}
}

func (t *SuiteTest) TestServiceDeleteWithRejectedEndpoint() {
	serviceId := t.createService(testService)
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	ep := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// delete should fail while endpoint is active
	res := t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDConflict{}, res)

	// set endpoint status to REJECTED directly in the DB
	sql, args := db.Update("endpoint").
		Set("status", models.EndpointStatusREJECTED).
		Where("id = ?", ep.ID).
		MustSql()
	_, err := t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	// delete should succeed now since only rejected endpoints remain
	res = t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDAccepted{}, res)

	// verify service is in PENDING_DELETE state
	res = t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	assert.Equal(t.T(), models.ServiceStatusPENDINGDELETE, res.(*service.GetServiceServiceIDOK).Payload.Status)

	// verify endpoints were transitioned to PENDING_DELETE (not deleted raw) so the agent can clean up ports
	var endpointStatus models.EndpointStatus
	endpointSQL, endpointArgs := db.Select("status").From("endpoint").Where("id = ?", ep.ID).MustSql()
	err = t.c.pool.QueryRow(context.Background(), endpointSQL, endpointArgs...).Scan(&endpointStatus)
	assert.NoError(t.T(), err)
	assert.Equal(t.T(), models.EndpointStatusPENDINGDELETE, endpointStatus)
}

func (t *SuiteTest) TestServiceDeleteWithPendingRejectedEndpoint() {
	serviceId := t.createService(testService)
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	ep := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// set endpoint status to PENDING_REJECTED (simulates reject API called but agent hasn't processed yet)
	sql, args := db.Update("endpoint").
		Set("status", models.EndpointStatusPENDINGREJECTED).
		Where("id = ?", ep.ID).
		MustSql()
	_, err := t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	// delete should succeed - PENDING_REJECTED endpoints should not block deletion
	res := t.c.DeleteServiceServiceIDHandler(
		service.DeleteServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.DeleteServiceServiceIDAccepted{}, res)

	// verify service is in PENDING_DELETE state
	res = t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &headerProject1, ServiceID: serviceId},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	assert.Equal(t.T(), models.ServiceStatusPENDINGDELETE, res.(*service.GetServiceServiceIDOK).Payload.Status)

	// verify endpoint was transitioned to PENDING_DELETE
	var endpointStatus models.EndpointStatus
	endpointSQL, endpointArgs := db.Select("status").From("endpoint").Where("id = ?", ep.ID).MustSql()
	err = t.c.pool.QueryRow(context.Background(), endpointSQL, endpointArgs...).Scan(&endpointStatus)
	assert.NoError(t.T(), err)
	assert.Equal(t.T(), models.EndpointStatusPENDINGDELETE, endpointStatus)
}

func (t *SuiteTest) TestGetServiceServiceIDEndpointsHandler() {
	serviceId := t.createService(testService)
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	ep := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// Get associated endpoints
	params := service.GetServiceServiceIDEndpointsParams{HTTPRequest: &headerProject1, ServiceID: serviceId}
	res := t.c.GetServiceServiceIDEndpointsHandler(params, nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDEndpointsOK{}, res)
	assert.Len(t.T(), res.(*service.GetServiceServiceIDEndpointsOK).Payload.Items, 1)
	assert.Equal(t.T(), ep.ID, res.(*service.GetServiceServiceIDEndpointsOK).Payload.Items[0].ID)
}

func (t *SuiteTest) TestGetServiceServiceIDEndpointsHandlerNotFound() {
	unknown := strfmt.UUID("50a1e876-5171-45c4-9e03-6388512ee418")

	// expect not found
	params := service.GetServiceServiceIDEndpointsParams{HTTPRequest: &headerProject1, ServiceID: unknown}
	res := t.c.GetServiceServiceIDEndpointsHandler(params, nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.GetServiceServiceIDEndpointsNotFound{}, res)
}

func (t *SuiteTest) TestGetServiceServiceIDEndpointsHandlerUnknownSortColumn() {
	serviceId := t.createService(testService)
	params := service.GetServiceServiceIDEndpointsParams{HTTPRequest: &headerProject1,
		Sort: conv.Pointer("unknown"), ServiceID: serviceId}
	res := t.c.GetServiceServiceIDEndpointsHandler(params, nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDEndpointsBadRequest{}, res)
	assert.Equal(t.T(), "Unknown sort column.", res.(*service.GetServiceServiceIDEndpointsBadRequest).Payload.Message)
}

func (t *SuiteTest) TestPutServiceServiceIDAcceptEndpointsHandler() {
	// create service and set require approval
	serviceId := t.createService(testService)
	params := service.PutServiceServiceIDParams{
		HTTPRequest: &headerProject1,
		Body:        &models.ServiceUpdatable{RequireApproval: conv.Pointer(true)},
		ServiceID:   serviceId,
	}
	assert.IsType(t.T(), &service.PutServiceServiceIDOK{}, t.c.PutServiceServiceIDHandler(params, nil))

	// create endpoint
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	ep := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// validate endpoint is status PENDING_APPROVAL
	epParams := endpoint.GetEndpointEndpointIDParams{HTTPRequest: &headerProject1, EndpointID: ep.ID}
	epRes := t.c.GetEndpointEndpointIDHandler(epParams, nil)
	assert.IsType(t.T(), &endpoint.GetEndpointEndpointIDOK{}, epRes)
	assert.Equal(t.T(), models.EndpointStatusPENDINGAPPROVAL, epRes.(*endpoint.GetEndpointEndpointIDOK).Payload.Status)

	putParams := service.PutServiceServiceIDAcceptEndpointsParams{
		HTTPRequest: &headerProject1,
		ServiceID:   serviceId,
		Body:        &models.EndpointConsumerList{EndpointIds: []strfmt.UUID{ep.ID}},
	}

	// try accepting endpoint with from unauthorized project
	unauthorizedParams := putParams
	unauthorizedParams.HTTPRequest = &headerProject2
	res := t.c.PutServiceServiceIDAcceptEndpointsHandler(unauthorizedParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDAcceptEndpointsNotFound{}, res)

	// try accepting with invalid endpoint id
	invalidEPIDParams := putParams
	invalidEPIDParams.Body = &models.EndpointConsumerList{
		EndpointIds: []strfmt.UUID{"50a1e876-5171-45c4-9e03-6388512ee418"}}
	res = t.c.PutServiceServiceIDAcceptEndpointsHandler(invalidEPIDParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDAcceptEndpointsNotFound{}, res)

	// try accepting without correct consumer list
	missingConsumerListParams := putParams
	missingConsumerListParams.Body = &models.EndpointConsumerList{}
	res = t.c.PutServiceServiceIDAcceptEndpointsHandler(missingConsumerListParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDAcceptEndpointsBadRequest{}, res)
	assert.Equal(t.T(), "Must declare at least one, endpoint_id(s) or project_id(s)",
		res.(*service.PutServiceServiceIDAcceptEndpointsBadRequest).Payload.Message)

	// accept endpoint and validate status is PENDING_CREATE
	res = t.c.PutServiceServiceIDAcceptEndpointsHandler(putParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDAcceptEndpointsOK{}, res)
	assert.Len(t.T(), res.(*service.PutServiceServiceIDAcceptEndpointsOK).Payload, 1)
	assert.Equal(t.T(), models.EndpointStatusPENDINGCREATE,
		res.(*service.PutServiceServiceIDAcceptEndpointsOK).Payload[0].Status)
}

func (t *SuiteTest) TestPutServiceServiceIDAcceptRejectedEndpointHandler() {
	// Test that accepting a REJECTED endpoint transitions to PENDING_UPDATE (not PENDING_CREATE)
	// because REJECTED endpoints already have Neutron ports allocated

	// create service and set require approval
	serviceId := t.createService(testService)
	params := service.PutServiceServiceIDParams{
		HTTPRequest: &headerProject1,
		Body:        &models.ServiceUpdatable{RequireApproval: conv.Pointer(true)},
		ServiceID:   serviceId,
	}
	assert.IsType(t.T(), &service.PutServiceServiceIDOK{}, t.c.PutServiceServiceIDHandler(params, nil))

	// create endpoint
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	ep := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// set endpoint status to REJECTED directly in the DB (simulates agent processed a rejection)
	sql, args := db.Update("endpoint").
		Set("status", models.EndpointStatusREJECTED).
		Where("id = ?", ep.ID).
		MustSql()
	_, err := t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	// accept the rejected endpoint
	putParams := service.PutServiceServiceIDAcceptEndpointsParams{
		HTTPRequest: &headerProject1,
		ServiceID:   serviceId,
		Body:        &models.EndpointConsumerList{EndpointIds: []strfmt.UUID{ep.ID}},
	}
	res := t.c.PutServiceServiceIDAcceptEndpointsHandler(putParams, nil)

	// should succeed and transition to PENDING_UPDATE (not PENDING_CREATE)
	assert.IsType(t.T(), &service.PutServiceServiceIDAcceptEndpointsOK{}, res)
	assert.Len(t.T(), res.(*service.PutServiceServiceIDAcceptEndpointsOK).Payload, 1)
	assert.Equal(t.T(), models.EndpointStatusPENDINGUPDATE,
		res.(*service.PutServiceServiceIDAcceptEndpointsOK).Payload[0].Status)
}

func (t *SuiteTest) TestPutServiceServiceIDAcceptEndpointInTransitionalStateFails() {
	// Test that accepting an endpoint in a transitional state (e.g., PENDING_CREATE) returns not found.
	// This prevents lock contention with the agent that may be processing the endpoint.

	// create service without require approval (endpoint goes straight to PENDING_CREATE)
	serviceId := t.createService(testService)

	// create endpoint - it will be in PENDING_CREATE status
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	ep := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// verify endpoint is in PENDING_CREATE
	epRes := t.c.GetEndpointEndpointIDHandler(
		endpoint.GetEndpointEndpointIDParams{HTTPRequest: &headerProject1, EndpointID: ep.ID}, nil)
	assert.IsType(t.T(), &endpoint.GetEndpointEndpointIDOK{}, epRes)
	assert.Equal(t.T(), models.EndpointStatusPENDINGCREATE, epRes.(*endpoint.GetEndpointEndpointIDOK).Payload.Status)

	// try to accept - should return not found because endpoint is not in an acceptable state
	putParams := service.PutServiceServiceIDAcceptEndpointsParams{
		HTTPRequest: &headerProject1,
		ServiceID:   serviceId,
		Body:        &models.EndpointConsumerList{EndpointIds: []strfmt.UUID{ep.ID}},
	}
	res := t.c.PutServiceServiceIDAcceptEndpointsHandler(putParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDAcceptEndpointsNotFound{}, res)
}

func (t *SuiteTest) TestPutServiceServiceIDRejectEndpointsHandler() {
	// create service with require approval
	svcReqApproval := testService
	svcReqApproval.RequireApproval = conv.Pointer(true)
	serviceId := t.createService(svcReqApproval)

	// create endpoint
	network := strfmt.UUID("d714f65e-bffd-494f-8219-8eb0a85d7a2d")
	ep := t.createEndpoint(serviceId, models.EndpointTarget{Network: &network})

	// validate endpoint is status PENDING_APPROVAL
	epParams := endpoint.GetEndpointEndpointIDParams{HTTPRequest: &headerProject1, EndpointID: ep.ID}
	epRes := t.c.GetEndpointEndpointIDHandler(epParams, nil)
	assert.IsType(t.T(), &endpoint.GetEndpointEndpointIDOK{}, epRes)
	assert.Equal(t.T(), models.EndpointStatusPENDINGAPPROVAL, epRes.(*endpoint.GetEndpointEndpointIDOK).Payload.Status)

	putParams := service.PutServiceServiceIDRejectEndpointsParams{
		HTTPRequest: &headerProject1,
		ServiceID:   serviceId,
		Body:        &models.EndpointConsumerList{EndpointIds: []strfmt.UUID{ep.ID}},
	}

	// try Rejecting endpoint with from unauthorized project
	unauthorizedParams := putParams
	unauthorizedParams.HTTPRequest = &headerProject2
	res := t.c.PutServiceServiceIDRejectEndpointsHandler(unauthorizedParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDRejectEndpointsNotFound{}, res)

	// try Rejecting with invalid endpoint id
	invalidEPIDParams := putParams
	invalidEPIDParams.Body = &models.EndpointConsumerList{
		EndpointIds: []strfmt.UUID{"50a1e876-5171-45c4-9e03-6388512ee418"}}
	res = t.c.PutServiceServiceIDRejectEndpointsHandler(invalidEPIDParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDRejectEndpointsNotFound{}, res)

	// try Rejecting without correct consumer list
	missingConsumerListParams := putParams
	missingConsumerListParams.Body = &models.EndpointConsumerList{}
	res = t.c.PutServiceServiceIDRejectEndpointsHandler(missingConsumerListParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDRejectEndpointsBadRequest{}, res)
	assert.Equal(t.T(), "Must declare at least one, endpoint_id(s) or project_id(s)",
		res.(*service.PutServiceServiceIDRejectEndpointsBadRequest).Payload.Message)

	// Reject endpoint and validate status is PENDING_REJECTED
	res = t.c.PutServiceServiceIDRejectEndpointsHandler(putParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDRejectEndpointsOK{}, res)
	assert.Len(t.T(), res.(*service.PutServiceServiceIDRejectEndpointsOK).Payload, 1)
	assert.Equal(t.T(), models.EndpointStatusPENDINGREJECTED,
		res.(*service.PutServiceServiceIDRejectEndpointsOK).Payload[0].Status)
}

func (t *SuiteTest) TestPutServiceServiceIDAcceptEndpointHandlerMultipleServices() {
	// create two services with require approval
	svcReqApproval := testService
	svcReqApproval.RequireApproval = conv.Pointer(true)
	serviceID1 := t.createService(svcReqApproval)

	svcReqApproval.Name = "test2"
	svcReqApproval.IPAddresses = []models.InetAddress{"2.3.4.5"}
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svcReqApproval},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	serviceID2 := res.(*service.PostServiceCreated).Payload.ID

	// create endpoints for both services
	var network strfmt.UUID
	network = "d714f65e-bffd-494f-8219-8eb0a85d7a2d"
	t.createEndpoint(serviceID1, models.EndpointTarget{Network: &network})
	network = "a97c6721-32d9-436d-9cd1-5327d65de67b"
	t.createEndpoint(serviceID2, models.EndpointTarget{Network: &network})

	// accept endpoints for service1 by project ID
	putParams := service.PutServiceServiceIDAcceptEndpointsParams{
		HTTPRequest: &headerProject1,
		ServiceID:   serviceID1,
		Body:        &models.EndpointConsumerList{ProjectIds: []models.Project{testProject1}},
	}
	// we expect only one endpoint to be returned (only service1's endpoint, not service2's)
	res = t.c.PutServiceServiceIDAcceptEndpointsHandler(putParams, nil)
	assert.IsType(t.T(), &service.PutServiceServiceIDAcceptEndpointsOK{}, res)
	assert.Len(t.T(), res.(*service.PutServiceServiceIDAcceptEndpointsOK).Payload, 1)
	assert.Equal(t.T(), models.EndpointStatusPENDINGCREATE,
		res.(*service.PutServiceServiceIDAcceptEndpointsOK).Payload[0].Status)
}

func (t *SuiteTest) TestServicePutConflictPorts() {
	// Create first service with specific ports
	testServiceFirst := testService
	testServiceFirst.Ports = []int32{80, 443}
	svc := t.createService(testServiceFirst)

	// Create second service with non-overlapping ports
	testServiceOtherPort := testService
	testServiceOtherPort.Ports = []int32{1234, 2345}

	t.ResetHttpServer()
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityResponseFixture, http.StatusOK)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testServiceOtherPort},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)

	// Update first service to port 2345 -> conflict with second service
	res = t.c.PutServiceServiceIDHandler(
		service.PutServiceServiceIDParams{HTTPRequest: &headerProject1,
			ServiceID: svc, Body: &models.ServiceUpdatable{Ports: []int32{2345, 3456}}},
		nil)
	assert.NotNil(t.T(), res)
	assert.IsType(t.T(), &service.PutServiceServiceIDConflict{}, res)
	assert.Equal(t.T(), "Entry for network_id, ip_address and port(s) already exists.",
		res.(*service.PutServiceServiceIDConflict).Payload.Message)
}

func (t *SuiteTest) addAgentWithHost(host string, az *string) {
	sql, args := db.Insert("agents").
		Columns("host", "availability_zone", "physnet", "heartbeat_at").
		Values(host, az, config.Global.Agent.PhysicalNetwork, sq.Expr("NOW()")).
		Suffix("ON CONFLICT DO NOTHING").
		MustSql()
	if _, err := t.c.pool.Exec(context.Background(), sql, args...); err != nil {
		t.FailNow("Failed inserting agent host", err)
	}
}

// TestServiceMigrateWithNullAZ tests that migrating a service with null availability_zone
// to a specific target host works correctly. This is a regression test for the issue where
// the query used "availability_zone = ?" instead of sq.Eq{"availability_zone": az} which
// doesn't properly handle NULL comparisons in SQL.
func (t *SuiteTest) TestServiceMigrateWithNullAZ() {
	// Create a service (which will have null AZ by default)
	serviceId := t.createService(testService)

	// Add a second agent with null AZ
	targetHost := "target-host-null-az"
	t.addAgentWithHost(targetHost, nil)

	// Try to migrate to the specific target host
	res := t.c.PostServiceServiceIDMigrateHandler(
		service.PostServiceServiceIDMigrateParams{
			HTTPRequest: &headerProject1,
			ServiceID:   serviceId,
			Body:        service.PostServiceServiceIDMigrateBody{TargetHost: targetHost},
		},
		nil)

	// Should succeed (not return 404)
	assert.IsType(t.T(), &service.PostServiceServiceIDMigrateOK{}, res)
	payload := res.(*service.PostServiceServiceIDMigrateOK).Payload
	assert.Equal(t.T(), targetHost, *payload.Host)
	assert.Equal(t.T(), models.ServiceStatusPENDINGUPDATE, payload.Status)
}

// TestServiceMigrateWithAZ tests that migrating a service with a specific availability_zone
// to a target host in the same AZ works correctly.
func (t *SuiteTest) TestServiceMigrateWithAZ() {
	// Create agents with AZ - we need at least 2 to migrate between them
	az := "test-az-migrate"
	t.addAgentWithHost("source-host-az", &az)
	t.addAgentWithHost("target-host-az", &az)

	// Create a service in that AZ
	testServiceWithAZ := testService
	testServiceWithAZ.AvailabilityZone = &az
	t.setupNeutronHandlersForServiceCreate(networkId)

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &testServiceWithAZ},
		nil)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	serviceId := res.(*service.PostServiceCreated).Payload.ID
	currentHost := *res.(*service.PostServiceCreated).Payload.Host

	// Determine which host to migrate to (the other one)
	var targetHost string
	if currentHost == "source-host-az" {
		targetHost = "target-host-az"
	} else {
		targetHost = "source-host-az"
	}

	// Try to migrate to the target host in the same AZ
	res = t.c.PostServiceServiceIDMigrateHandler(
		service.PostServiceServiceIDMigrateParams{
			HTTPRequest: &headerProject1,
			ServiceID:   serviceId,
			Body:        service.PostServiceServiceIDMigrateBody{TargetHost: targetHost},
		},
		nil)

	assert.IsType(t.T(), &service.PostServiceServiceIDMigrateOK{}, res)
	payload := res.(*service.PostServiceServiceIDMigrateOK).Payload
	assert.Equal(t.T(), targetHost, *payload.Host)
}

// TestServiceMigrateToWrongAZFails tests that migrating a service to an agent
// in a different availability zone fails.
func (t *SuiteTest) TestServiceMigrateToWrongAZFails() {
	// Create a service with null AZ
	serviceId := t.createService(testService)

	// Add an agent with a specific AZ (different from null)
	differentAZ := "different-az"
	t.addAgentWithHost("target-host-different-az", &differentAZ)

	// Try to migrate to the agent with different AZ - should fail
	res := t.c.PostServiceServiceIDMigrateHandler(
		service.PostServiceServiceIDMigrateParams{
			HTTPRequest: &headerProject1,
			ServiceID:   serviceId,
			Body:        service.PostServiceServiceIDMigrateBody{TargetHost: "target-host-different-az"},
		},
		nil)

	// Should return 404 because target agent is in different AZ
	assert.IsType(t.T(), &service.PostServiceServiceIDMigrateNotFound{}, res)
	assert.Equal(t.T(), "Target agent not found or not healthy",
		res.(*service.PostServiceServiceIDMigrateNotFound).Payload.Message)
}

// TestServiceMigrateAutoSelectsHost tests that migrating without a target host
// automatically selects an available agent.
func (t *SuiteTest) TestServiceMigrateAutoSelectsHost() {
	// Create a service
	serviceId := t.createService(testService)

	// Add additional agents with null AZ
	t.addAgentWithHost("auto-target-host-1", nil)
	t.addAgentWithHost("auto-target-host-2", nil)

	// Migrate without specifying target host
	res := t.c.PostServiceServiceIDMigrateHandler(
		service.PostServiceServiceIDMigrateParams{
			HTTPRequest: &headerProject1,
			ServiceID:   serviceId,
			Body:        service.PostServiceServiceIDMigrateBody{},
		},
		nil)

	assert.IsType(t.T(), &service.PostServiceServiceIDMigrateOK{}, res)
	payload := res.(*service.PostServiceServiceIDMigrateOK).Payload
	// Should have migrated to a different host than the original
	assert.NotEqual(t.T(), "test-host", *payload.Host)
}

func (t *SuiteTest) TestServiceMigrateServiceNotFound() {
	unknown := strfmt.UUID("00000000-1111-2222-3333-444444444444")
	res := t.c.PostServiceServiceIDMigrateHandler(
		service.PostServiceServiceIDMigrateParams{
			HTTPRequest: &headerProject1,
			ServiceID:   unknown,
			Body:        service.PostServiceServiceIDMigrateBody{},
		},
		nil)

	assert.IsType(t.T(), &service.PostServiceServiceIDMigrateNotFound{}, res)
}

func (t *SuiteTest) TestServiceMigrateSameHostFails() {
	// Create a service
	serviceId := t.createService(testService)

	// Try to migrate to the same host (test-host is the default)
	res := t.c.PostServiceServiceIDMigrateHandler(
		service.PostServiceServiceIDMigrateParams{
			HTTPRequest: &headerProject1,
			ServiceID:   serviceId,
			Body:        service.PostServiceServiceIDMigrateBody{TargetHost: "test-host"},
		},
		nil)

	assert.IsType(t.T(), &service.PostServiceServiceIDMigrateBadRequest{}, res)
	assert.Equal(t.T(), "Service is already on the target host",
		res.(*service.PostServiceServiceIDMigrateBadRequest).Payload.Message)
}

// TestServiceMigrateRejectsWhileInProgress verifies that migrating a service
// that is already PENDING_UPDATE (a migration/reconcile in flight) is rejected
// with 400, so a retry cannot reset the in-flight run and cause host ping-pong.
func (t *SuiteTest) TestServiceMigrateRejectsWhileInProgress() {
	serviceId := t.createService(testService)
	t.addAgentWithHost("in-progress-target", nil)

	// Force the service into PENDING_UPDATE (simulating an in-flight migration).
	sql, args := db.Update("service").
		Set("status", models.ServiceStatusPENDINGUPDATE).
		Where("id = ?", serviceId).
		MustSql()
	_, err := t.c.pool.Exec(context.Background(), sql, args...)
	assert.NoError(t.T(), err)

	res := t.c.PostServiceServiceIDMigrateHandler(
		service.PostServiceServiceIDMigrateParams{
			HTTPRequest: &headerProject1,
			ServiceID:   serviceId,
			Body:        service.PostServiceServiceIDMigrateBody{TargetHost: "in-progress-target"},
		},
		nil)

	assert.IsType(t.T(), &service.PostServiceServiceIDMigrateBadRequest{}, res)
	assert.Contains(t.T(), res.(*service.PostServiceServiceIDMigrateBadRequest).Payload.Message,
		"Migration already in progress")
}

// TestMaskCPServiceIPAddresses tests the IP address masking for CP services
func (t *SuiteTest) TestMaskCPServiceIPAddresses() {
	cpProvider := "cp"

	// Test with nil service - should not panic
	maskCPServiceIPAddresses(nil, nil)

	// Test with CP service and regular user (no principal) - IPs should be masked
	svc := &models.Service{
		Provider:    &cpProvider,
		IPAddresses: []models.InetAddress{"1.2.3.4"},
	}
	maskCPServiceIPAddresses(svc, nil)
	assert.Nil(t.T(), svc.IPAddresses)

	// Test with non-CP service - IPs should not be masked
	tenantProvider := "tenant"
	svc2 := &models.Service{
		Provider:    &tenantProvider,
		IPAddresses: []models.InetAddress{"1.2.3.4"},
	}
	maskCPServiceIPAddresses(svc2, nil)
	assert.NotNil(t.T(), svc2.IPAddresses)
	assert.Len(t.T(), svc2.IPAddresses, 1)

	// Test with CP service and cloud_admin (service:read-global) - IPs should NOT be masked
	svc3 := &models.Service{
		Provider:    &cpProvider,
		IPAddresses: []models.InetAddress{"5.6.7.8"},
	}
	maskCPServiceIPAddresses(svc3, &gopherpolicy.Token{Enforcer: &TestEnforcerAllowReadGlobal{}})
	assert.NotNil(t.T(), svc3.IPAddresses)
	assert.Len(t.T(), svc3.IPAddresses, 1)

	// Test with CP service and non-admin user - IPs should be masked
	svc4 := &models.Service{
		Provider:    &cpProvider,
		IPAddresses: []models.InetAddress{"9.10.11.12"},
	}
	maskCPServiceIPAddresses(svc4, &gopherpolicy.Token{Enforcer: &TestEnforcerDenyAll{}})
	assert.Nil(t.T(), svc4.IPAddresses)
}

type TestEnforcerAllowReadGlobal struct{}

func (t *TestEnforcerAllowReadGlobal) Enforce(rule string, _ policy.Context) bool {
	return rule == "service:read-global"
}

func (t *SuiteTest) TestServicePostCPProviderWithoutNetworkID() {
	// Add an agent for CP provider
	t.addCPAgent("cp-test-host", nil)

	cpProvider := "cp"
	cpService := models.Service{
		Name:        "cp-service-test",
		Provider:    &cpProvider,
		IPAddresses: []models.InetAddress{"192.168.1.100"},
		Ports:       []int32{8080},
		ProjectID:   testProject1,
	}

	// Create CP service without network_id - should succeed with placeholder
	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &cpService},
		&gopherpolicy.Token{Enforcer: &TestEnforcerAllowProvider{}})

	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	payload := res.(*service.PostServiceCreated).Payload
	assert.NotNil(t.T(), payload.NetworkID)
	assert.Equal(t.T(), CPNetworkID, *payload.NetworkID)
	assert.Equal(t.T(), "cp", *payload.Provider)
}

func (t *SuiteTest) TestServicePostTenantProviderWithoutNetworkIDFails() {
	// Try to create a tenant service without network_id - should fail
	svc := models.Service{
		Name:        "tenant-no-network",
		IPAddresses: []models.InetAddress{"1.2.3.4"},
		Ports:       []int32{0},
		ProjectID:   testProject1,
	}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc},
		nil)

	assert.IsType(t.T(), &service.PostServiceUnprocessableEntity{}, res)
	assert.Equal(t.T(), "network_id is required for tenant provider",
		res.(*service.PostServiceUnprocessableEntity).Payload.Message)
}

type TestEnforcerAllowProvider struct{}

func (t *TestEnforcerAllowProvider) Enforce(_ string, _ policy.Context) bool {
	return true
}

func (t *SuiteTest) addCPAgent(host string, az *string) {
	sql, args := db.Insert("agents").
		Columns("host", "availability_zone", "provider", "heartbeat_at").
		Values(host, az, "cp", sq.Expr("NOW()")).
		Suffix("ON CONFLICT DO NOTHING").
		MustSql()
	if _, err := t.c.pool.Exec(context.Background(), sql, args...); err != nil {
		t.FailNow("Failed inserting cp agent host", err)
	}
}

func TestValidateIPAddresses(t *testing.T) {
	tests := []struct {
		name    string
		ips     []models.InetAddress
		wantErr bool
	}{
		{"valid IPv4", []models.InetAddress{"1.2.3.4"}, false},
		{"valid IPv4 multiple", []models.InetAddress{"10.0.0.1", "192.168.1.1"}, false},
		{"valid IPv6 full", []models.InetAddress{"2001:0db8:85a3:0000:0000:8a2e:0370:7334"}, false},
		{"valid IPv6 compressed", []models.InetAddress{"2001:db8::1"}, false},
		{"valid IPv6 loopback", []models.InetAddress{"::1"}, false},
		{"valid IPv6 link-local", []models.InetAddress{"fe80::1"}, false},
		{"valid mixed IPv4 and IPv6", []models.InetAddress{"1.2.3.4", "2001:db8::1"}, false},
		{"invalid empty string", []models.InetAddress{""}, true},
		{"invalid garbage", []models.InetAddress{"not-an-ip"}, true},
		{"invalid CIDR notation", []models.InetAddress{"1.2.3.4/32"}, true},
		{"invalid IPv6 CIDR", []models.InetAddress{"2001:db8::1/128"}, true},
		{"invalid one bad in list", []models.InetAddress{"1.2.3.4", "bad"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateIPAddresses(tt.ips)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func (t *SuiteTest) TestServiceCreateWithIPv6() {
	t.addCPAgent("cp-ipv6-host", nil)

	cpProvider := "cp"
	svc := models.Service{
		Name:        "ipv6-service",
		Provider:    &cpProvider,
		IPAddresses: []models.InetAddress{"2001:db8::1"},
		Ports:       []int32{443},
		ProjectID:   testProject1,
	}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc},
		&gopherpolicy.Token{Enforcer: &TestEnforcerAllowProvider{}})

	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	payload := res.(*service.PostServiceCreated).Payload
	assert.Equal(t.T(), []models.InetAddress{"2001:db8::1"}, payload.IPAddresses)
}

func (t *SuiteTest) TestServiceCreateWithMixedIPv4IPv6() {
	t.addCPAgent("cp-mixed-host", nil)

	cpProvider := "cp"
	svc := models.Service{
		Name:        "mixed-ip-service",
		Provider:    &cpProvider,
		IPAddresses: []models.InetAddress{"10.0.0.1", "2001:db8::2"},
		Ports:       []int32{80},
		ProjectID:   testProject1,
	}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc},
		&gopherpolicy.Token{Enforcer: &TestEnforcerAllowProvider{}})

	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	payload := res.(*service.PostServiceCreated).Payload
	assert.Equal(t.T(), []models.InetAddress{"10.0.0.1", "2001:db8::2"}, payload.IPAddresses)
}

func (t *SuiteTest) TestServiceCreateWithInvalidIPReturns400() {
	svc := models.Service{
		Name:        "bad-ip-service",
		Provider:    conv.Pointer("cp"),
		IPAddresses: []models.InetAddress{"not-an-ip"},
		Ports:       []int32{80},
		ProjectID:   testProject1,
	}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc},
		nil)

	assert.IsType(t.T(), &service.PostServiceBadRequest{}, res)
	assert.Contains(t.T(), res.(*service.PostServiceBadRequest).Payload.Message, "invalid IP address")
}

func (t *SuiteTest) TestServicePostNetworkLargeIPv6Subnet() {
	t.addAgent(nil)
	t.ResetHttpServer()
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/networks/"+string(networkId), "GET",
		"", GetNetworkResponseFixture, http.StatusOK)
	fixture.SetupHandler(t.T(), t.fakeServer, "/v2.0/network-ip-availabilities/"+string(networkId), "GET",
		"", GetNetworkIpAvailabilityLargeIPv6ResponseFixture, http.StatusOK)
	t.fakeServer.Mux.HandleFunc("GET /v2.0/ports", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ports": []}`))
	})

	svc := models.Service{
		Name:        "ipv6-large-subnet",
		NetworkID:   &networkId,
		IPAddresses: []models.InetAddress{"fd00:1234:feed:cafe::1fb"},
		Ports:       []int32{8080},
		ProjectID:   testProject1,
	}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc}, nil)
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
}

func (t *SuiteTest) TestServiceUpdateWithInvalidIPReturns400() {
	serviceID := t.createService(testService)

	res := t.c.PutServiceServiceIDHandler(service.PutServiceServiceIDParams{
		HTTPRequest: &headerProject1,
		ServiceID:   serviceID,
		Body:        &models.ServiceUpdatable{IPAddresses: []models.InetAddress{"garbage"}},
	}, nil)

	assert.IsType(t.T(), &service.PutServiceServiceIDBadRequest{}, res)
	assert.Contains(t.T(), res.(*service.PutServiceServiceIDBadRequest).Payload.Message, "invalid IP address")
}

// TestServicePostSnatPoolSizeDefault verifies that POST without snat_pool_size
// stores 1 (the DB default) regardless of provider.
func (t *SuiteTest) TestServicePostSnatPoolSizeDefault() {
	serviceID := t.createService(testService)

	res := t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceID},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	payload := res.(*service.GetServiceServiceIDOK).Payload
	if assert.NotNil(t.T(), payload.SnatPoolSize) {
		assert.Equal(t.T(), int32(1), *payload.SnatPoolSize)
	}
}

// TestServicePostSnatPoolSizeExplicit verifies that a client-supplied value is
// preserved as-is.
func (t *SuiteTest) TestServicePostSnatPoolSizeExplicit() {
	svc := testService
	svc.SnatPoolSize = conv.Pointer(int32(5))
	serviceID := t.createService(svc)

	res := t.c.GetServiceServiceIDHandler(
		service.GetServiceServiceIDParams{HTTPRequest: &http.Request{}, ServiceID: serviceID},
		nil)
	assert.IsType(t.T(), &service.GetServiceServiceIDOK{}, res)
	payload := res.(*service.GetServiceServiceIDOK).Payload
	if assert.NotNil(t.T(), payload.SnatPoolSize) {
		assert.Equal(t.T(), int32(5), *payload.SnatPoolSize)
	}
}

// TestServicePostSnatPoolSizeRejectedForCP verifies that a client-supplied
// snat_pool_size is rejected for non-tenant providers.
func (t *SuiteTest) TestServicePostSnatPoolSizeRejectedForCP() {
	t.addCPAgent("cp-test-host", nil)

	cpProvider := "cp"
	svc := models.Service{
		Name:         "cp-snat-rejected",
		Provider:     &cpProvider,
		IPAddresses:  []models.InetAddress{"192.168.1.101"},
		Ports:        []int32{8080},
		ProjectID:    testProject1,
		SnatPoolSize: conv.Pointer(int32(3)),
	}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc},
		&gopherpolicy.Token{Enforcer: &TestEnforcerAllowProvider{}})

	assert.IsType(t.T(), &service.PostServiceUnprocessableEntity{}, res)
	assert.Equal(t.T(), "snat_pool_size is only supported for provider=f5",
		res.(*service.PostServiceUnprocessableEntity).Payload.Message)
}

// TestServicePostSnatPoolSizeCPDefault verifies that a CP service created
// without snat_pool_size gets the inert DB default 1 stored, since the column
// is NOT NULL.
func (t *SuiteTest) TestServicePostSnatPoolSizeCPDefault() {
	t.addCPAgent("cp-test-host", nil)

	cpProvider := "cp"
	svc := models.Service{
		Name:        "cp-snat-default",
		Provider:    &cpProvider,
		IPAddresses: []models.InetAddress{"192.168.1.102"},
		Ports:       []int32{8080},
		ProjectID:   testProject1,
	}

	res := t.c.PostServiceHandler(service.PostServiceParams{HTTPRequest: &headerProject1, Body: &svc},
		&gopherpolicy.Token{Enforcer: &TestEnforcerAllowProvider{}})
	assert.IsType(t.T(), &service.PostServiceCreated{}, res)
	payload := res.(*service.PostServiceCreated).Payload
	if assert.NotNil(t.T(), payload.SnatPoolSize) {
		assert.Equal(t.T(), int32(1), *payload.SnatPoolSize)
	}
}
