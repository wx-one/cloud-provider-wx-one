package wxapi

import "context"

// API is what the cloud controller uses of WX-ONE; tests put a fake there.
type API interface {
	Instances(ctx context.Context) ([]Instance, error)
	UnsupportedVMs(ctx context.Context) ([]string, error)
	FloatingIPs(ctx context.Context) ([]FloatingIP, error)
	CreateFloatingIP(ctx context.Context, v6 bool) (*FloatingIP, error)
	DeleteFloatingIP(ctx context.Context, id string, v6 bool) error
	LoadBalancers(ctx context.Context) ([]LoadBalancer, error)
	CreateLoadBalancer(ctx context.Context, name, description string) (*LoadBalancer, error)
	DeleteLoadBalancer(ctx context.Context, id string) error
	CreateFrontend(ctx context.Context, lbID, name, floatingIPID string) error
	DeleteFrontend(ctx context.Context, id string) error
	CreateBackend(ctx context.Context, lbID, name string, vms []string) error
	CreateHealthCheck(ctx context.Context, backendID string, check HealthCheck) error
	AddVMs(ctx context.Context, backendID string, vms []string) error
	RemoveVMs(ctx context.Context, backendID string, vms []string) error
	UpdateHealthCheck(ctx context.Context, id string, check HealthCheck) error
	CreateRule(ctx context.Context, frontendID, backendID string, port int32) error
	DeleteRule(ctx context.Context, id string) error
}

type Instance struct {
	ID               string
	Name             string
	Status           string
	AvailabilityZone string
	FlavorID         string
	Addresses        []string
	FloatingIPs      []struct{ IP string }
}

type FloatingIP struct {
	ID        string
	IP        string
	IPVersion string
}

type HealthCheck struct {
	ID         string
	Protocol   string
	Port       int32
	IntervalMs int32
	TimeoutMs  int32
	Rise       int32
	Fall       int32
}

type Frontend struct {
	ID           string
	Name         string
	FloatingIPID string
	IP           string
	IPVersion    string
	Status       *struct{ State, Error string }
}

type Backend struct {
	ID          string
	Name        string
	Members     []struct{ VMID string }
	HealthCheck *HealthCheck
}

type Rule struct {
	ID           string
	FrontendIPID string
	Backend      string
	FrontendPort int32
}

type LoadBalancer struct {
	ID          string
	Name        string
	Description string
	FrontendIPs []Frontend
	Backends    []Backend
	Rules       []Rule
}

var _ API = (*Client)(nil)

const pageSize = 100

func (c *Client) Instances(ctx context.Context) ([]Instance, error) {
	const q = `query($projectId: UUID!, $pagination: PaginationInput) {
  getInstanceList(projectId: $projectId, pagination: $pagination) {
    code err pagination { nextCursor hasNext }
    msg { id name status availabilityZone flavorId addresses floatingIPs { ip } }
  }
}`
	var all []Instance
	cursor := ""
	for {
		p := map[string]any{"pageSize": pageSize, "direction": "forward"}
		if cursor != "" {
			p["cursor"] = cursor
		}
		var list []Instance
		var page struct {
			NextCursor string
			HasNext    bool
		}
		if err := c.do(ctx, q, "getInstanceList", map[string]any{"pagination": p}, &list, &page); err != nil {
			return nil, err
		}
		all = append(all, list...)
		if !page.HasNext || page.NextCursor == "" || page.NextCursor == cursor {
			return all, nil
		}
		cursor = page.NextCursor
	}
}

func (c *Client) UnsupportedVMs(ctx context.Context) ([]string, error) {
	var msg struct {
		Available      bool
		UnsupportedVms []string
	}
	err := c.do(ctx, `query($projectId: UUID!) {
  getLoadBalancerAvailability(projectId: $projectId) { code err msg { available unsupportedVms } }
}`, "getLoadBalancerAvailability", nil, &msg, nil)
	if err == nil && !msg.Available {
		err = &Error{Message: "load balancers are not available for this project", Code: "501"}
	}
	return msg.UnsupportedVms, err
}

func (c *Client) FloatingIPs(ctx context.Context) ([]FloatingIP, error) {
	const q = `query($projectId: UUID!, $ipVersion: FloatingIPVersionFilter, $pagination: PaginationInput) {
  getFloatingIPList(projectId: $projectId, ipVersion: $ipVersion, pagination: $pagination) {
    code err pagination { nextCursor hasNext } msg { id ip ipVersion }
  }
}`
	var all []FloatingIP
	for _, v := range []string{"IPv4", "IPv6"} {
		cursor := ""
		for {
			p := map[string]any{"pageSize": pageSize, "direction": "forward"}
			if cursor != "" {
				p["cursor"] = cursor
			}
			var list []FloatingIP
			var page struct {
				NextCursor string
				HasNext    bool
			}
			if err := c.do(ctx, q, "getFloatingIPList", map[string]any{"ipVersion": v, "pagination": p}, &list, &page); err != nil {
				return nil, err
			}
			all = append(all, list...)
			if !page.HasNext || page.NextCursor == "" || page.NextCursor == cursor {
				break
			}
			cursor = page.NextCursor
		}
	}
	return all, nil
}

func (c *Client) CreateFloatingIP(ctx context.Context, v6 bool) (*FloatingIP, error) {
	op := "createFloatingIP"
	if v6 {
		op = "allocateFloatingIPv6"
	}
	var ip FloatingIP
	err := c.do(ctx, `mutation($projectId: UUID!) { `+op+`(projectId: $projectId) { code err msg { id ip ipVersion } } }`, op, nil, &ip, nil)
	return &ip, err
}

func (c *Client) DeleteFloatingIP(ctx context.Context, id string, v6 bool) error {
	op := "deleteFloatingIP"
	if v6 {
		op = "releaseFloatingIPv6"
	}
	return c.do(ctx, `mutation($projectId: UUID!, $id: UUID!) { `+op+`(id: $id, projectId: $projectId) { code err } }`, op,
		map[string]any{"id": id}, nil, nil)
}

func (c *Client) LoadBalancers(ctx context.Context) ([]LoadBalancer, error) {
	var list []LoadBalancer
	err := c.do(ctx, `query($projectId: UUID!) {
  getLoadBalancerList(projectId: $projectId) { code err msg {
    id name description
    frontendIPs { id name floatingIPId ip ipVersion status { state error } }
    backends { id name members { vmId } healthCheck { id protocol port intervalMs timeoutMs rise fall } }
    rules { id frontendIPId backend frontendPort }
  } }
}`, "getLoadBalancerList", nil, &list, nil)
	return list, err
}

func (c *Client) CreateLoadBalancer(ctx context.Context, name, description string) (*LoadBalancer, error) {
	var lb LoadBalancer
	err := c.do(ctx, `mutation($projectId: UUID!, $name: String!, $description: String) {
  createLoadBalancer(projectId: $projectId, name: $name, description: $description) { code err msg { id name description } }
}`, "createLoadBalancer", map[string]any{"name": name, "description": description}, &lb, nil)
	return &lb, err
}

func (c *Client) DeleteLoadBalancer(ctx context.Context, id string) error {
	return c.do(ctx, `mutation($projectId: UUID!, $id: UUID!) { deleteLoadBalancer(id: $id, projectId: $projectId) { code err } }`,
		"deleteLoadBalancer", map[string]any{"id": id}, nil, nil)
}

func (c *Client) CreateFrontend(ctx context.Context, lbID, name, floatingIPID string) error {
	return c.do(ctx, `mutation($projectId: UUID!, $name: String!, $lb: UUID!, $ip: UUID!) {
  createLoadBalancerFrontendIP(projectId: $projectId, name: $name, loadBalancerId: $lb, floatingIPId: $ip) { code err }
}`, "createLoadBalancerFrontendIP", map[string]any{"name": name, "lb": lbID, "ip": floatingIPID}, nil, nil)
}

func (c *Client) DeleteFrontend(ctx context.Context, id string) error {
	return c.do(ctx, `mutation($projectId: UUID!, $id: UUID!) { deleteLoadBalancerFrontendIP(id: $id, projectId: $projectId) { code err } }`,
		"deleteLoadBalancerFrontendIP", map[string]any{"id": id}, nil, nil)
}

func (c *Client) CreateBackend(ctx context.Context, lbID, name string, vms []string) error {
	return c.do(ctx, `mutation($projectId: UUID!, $name: String!, $lb: UUID!, $vms: [UUID!]) {
  createLoadBalancerBackend(projectId: $projectId, name: $name, loadBalancerId: $lb, vms: $vms) { code err }
}`, "createLoadBalancerBackend", map[string]any{"name": name, "lb": lbID, "vms": vms}, nil, nil)
}

func (c *Client) CreateHealthCheck(ctx context.Context, backendID string, h HealthCheck) error {
	return c.do(ctx, `mutation($projectId: UUID!, $id: UUID!, $protocol: HealthCheckProtocol!, $port: Int!, $i: Int, $t: Int, $r: Int, $f: Int) {
  createLoadBalancerHealthCheck(projectId: $projectId, loadBalancerBackendId: $id, protocol: $protocol, port: $port, intervalMs: $i, timeoutMs: $t, rise: $r, fall: $f) { code err }
}`, "createLoadBalancerHealthCheck", map[string]any{"id": backendID, "protocol": h.Protocol, "port": h.Port,
		"i": h.IntervalMs, "t": h.TimeoutMs, "r": h.Rise, "f": h.Fall}, nil, nil)
}

func (c *Client) members(ctx context.Context, op, backendID string, vms []string) error {
	return c.do(ctx, `mutation($projectId: UUID!, $id: UUID!, $vms: [UUID!]!) {
  `+op+`(projectId: $projectId, loadBalancerBackendId: $id, vms: $vms) { code err }
}`, op, map[string]any{"id": backendID, "vms": vms}, nil, nil)
}

func (c *Client) AddVMs(ctx context.Context, backendID string, vms []string) error {
	return c.members(ctx, "addVmsToLoadBalancerBackend", backendID, vms)
}

func (c *Client) RemoveVMs(ctx context.Context, backendID string, vms []string) error {
	return c.members(ctx, "removeVmsFromLoadBalancerBackend", backendID, vms)
}

func (c *Client) UpdateHealthCheck(ctx context.Context, id string, h HealthCheck) error {
	return c.do(ctx, `mutation($projectId: UUID!, $id: UUID!, $protocol: HealthCheckProtocol!, $port: Int!, $i: Int, $t: Int, $r: Int, $f: Int) {
  updateLoadBalancerHealthCheck(id: $id, projectId: $projectId, protocol: $protocol, port: $port, intervalMs: $i, timeoutMs: $t, rise: $r, fall: $f) { code err }
}`, "updateLoadBalancerHealthCheck", map[string]any{"id": id, "protocol": h.Protocol, "port": h.Port,
		"i": h.IntervalMs, "t": h.TimeoutMs, "r": h.Rise, "f": h.Fall}, nil, nil)
}

func (c *Client) CreateRule(ctx context.Context, frontendID, backendID string, port int32) error {
	return c.do(ctx, `mutation($projectId: UUID!, $f: UUID!, $b: UUID!, $port: Int!) {
  createLoadBalancerRule(projectId: $projectId, loadBalancerFrontendIPId: $f, loadBalancerBackendId: $b, frontendPort: $port) { code err }
}`, "createLoadBalancerRule", map[string]any{"f": frontendID, "b": backendID, "port": port}, nil, nil)
}

func (c *Client) DeleteRule(ctx context.Context, id string) error {
	return c.do(ctx, `mutation($projectId: UUID!, $id: UUID!) { deleteLoadBalancerRule(id: $id, projectId: $projectId) { code err } }`,
		"deleteLoadBalancerRule", map[string]any{"id": id}, nil, nil)
}
