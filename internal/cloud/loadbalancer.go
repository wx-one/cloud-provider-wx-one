package cloud

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider/api"
	"k8s.io/klog/v2"

	"github.com/wx-one/cloud-provider-wx-one/internal/wxapi"
)

const (
	// AnnotationRetainIP keeps the IPs this controller has allocated when the
	// Service goes. Only "true" keeps them.
	AnnotationRetainIP = "loadbalancer.wx-one.eu/retain-ip"
	// AnnotationIPs names floating IPs of the project to use, one per
	// family, comma separated. Such an IP is never deleted here.
	AnnotationIPs = "loadbalancer.wx-one.eu/floating-ips"

	// the names of the frontends say whose their floating IP is
	frontendAllocated = "k8s-allocated"
	frontendProvided  = "k8s-provided"
	backendName       = "k8s-nodes"

	maxPorts = 8  // per VIP
	maxNodes = 64 // per VIP

	retryAfter   = 5 * time.Second
	releaseTries = 3
)

var releasePause = 2 * time.Second

type loadBalancers struct {
	api       wxapi.API
	instances *instances
	events    record.EventRecorder

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

var _ cloudprovider.LoadBalancer = (*loadBalancers)(nil)

// lock: a sync of the nodes and one of the Service may meet at one load
// balancer.
func (l *loadBalancers) lock(svc *v1.Service) func() {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*sync.Mutex{}
	}
	m := l.locks[string(svc.UID)]
	if m == nil {
		m = &sync.Mutex{}
		l.locks[string(svc.UID)] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// marker is what makes a load balancer ours: it is in the description, with
// the UID of the Service. Without it nothing is changed or deleted.
func marker(svc *v1.Service) string { return "kubernetes-service-uid=" + string(svc.UID) }

func (l *loadBalancers) find(ctx context.Context, svc *v1.Service) (*wxapi.LoadBalancer, error) {
	if svc.UID == "" {
		return nil, errors.New("the Service has no UID")
	}
	all, err := l.api.LoadBalancers(ctx)
	if err != nil {
		return nil, err
	}
	var found *wxapi.LoadBalancer
	for i := range all {
		if slices.Contains(strings.Fields(all[i].Description), marker(svc)) {
			if found != nil {
				return nil, fmt.Errorf("two load balancers for this Service: %s and %s", found.ID, all[i].ID)
			}
			found = &all[i]
		}
	}
	return found, nil
}

func (l *loadBalancers) warn(svc *v1.Service, reason, format string, args ...any) {
	klog.Warningf("service %s/%s: "+format, append([]any{svc.Namespace, svc.Name}, args...)...)
	if l.events != nil {
		l.events.Eventf(svc, v1.EventTypeWarning, reason, format, args...)
	}
}

func (l *loadBalancers) GetLoadBalancerName(_ context.Context, clusterName string, svc *v1.Service) string {
	return "k8s-" + clusterName + "-" + svc.Namespace + "-" + svc.Name
}

func (l *loadBalancers) GetLoadBalancer(ctx context.Context, _ string, svc *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	lb, err := l.find(ctx, svc)
	if err != nil || lb == nil {
		return nil, false, err
	}
	return statusOf(svc, lb), true, nil
}

func statusOf(svc *v1.Service, lb *wxapi.LoadBalancer) *v1.LoadBalancerStatus {
	st := &v1.LoadBalancerStatus{}
	for _, fam := range families(svc) {
		for _, f := range lb.FrontendIPs {
			if f.IPVersion == string(fam) && f.IP != "" {
				// the packets arrive at the node with this IP as destination
				mode := v1.LoadBalancerIPModeVIP
				st.Ingress = append(st.Ingress, v1.LoadBalancerIngress{IP: f.IP, IPMode: &mode})
			}
		}
	}
	return st
}

func families(svc *v1.Service) []v1.IPFamily {
	if len(svc.Spec.IPFamilies) == 0 {
		return []v1.IPFamily{v1.IPv4Protocol}
	}
	return svc.Spec.IPFamilies
}

func ports(svc *v1.Service) ([]int32, error) {
	var out []int32
	for _, p := range svc.Spec.Ports {
		if p.Protocol != "" && p.Protocol != v1.ProtocolTCP {
			return nil, fmt.Errorf("port %d: the load balancer carries TCP only, not %s", p.Port, p.Protocol)
		}
		out = append(out, p.Port)
	}
	if len(out) == 0 || len(out) > maxPorts {
		return nil, fmt.Errorf("%d ports: the load balancer serves 1 to %d", len(out), maxPorts)
	}
	slices.Sort(out)
	return out, nil
}

// checkOf: a TCP connect to the first port, on the IP of the load balancer.
// With externalTrafficPolicy Local a node without a pod of the Service drops
// it, and so leaves the rotation.
func checkOf(ports []int32) wxapi.HealthCheck {
	return wxapi.HealthCheck{Protocol: "tcp", Port: ports[0], IntervalMs: 1000, TimeoutMs: 800, Rise: 2, Fall: 3}
}

// wantedIPs: the floating IPs the Service names, per family.
func wantedIPs(svc *v1.Service) (map[v1.IPFamily]string, error) {
	out := map[v1.IPFamily]string{}
	for _, s := range strings.Split(svc.Annotations[AnnotationIPs]+","+svc.Spec.LoadBalancerIP, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		ip := bare(s)
		if ip == "" {
			return nil, fmt.Errorf("%q is not an IP address", s)
		}
		fam := v1.IPv4Protocol
		if strings.Contains(ip, ":") {
			fam = v1.IPv6Protocol
		}
		if out[fam] != "" && out[fam] != ip {
			return nil, fmt.Errorf("two %s addresses: %s and %s", fam, out[fam], ip)
		}
		if !slices.Contains(families(svc), fam) {
			return nil, fmt.Errorf("%s: the Service has no %s (spec.ipFamilies)", ip, fam)
		}
		out[fam] = ip
	}
	return out, nil
}

// vms: the instances behind the nodes that can be a backend, sorted.
func (l *loadBalancers) vms(ctx context.Context, svc *v1.Service, nodes []*v1.Node) ([]string, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	all, err := l.api.Instances(ctx)
	if err != nil {
		return nil, err
	}
	no, err := l.api.UnsupportedVMs(ctx)
	if err != nil {
		return nil, err
	}
	var out, left []string
	for _, n := range nodes {
		in, err := match(n, all)
		if err != nil {
			return nil, err
		}
		if in == nil || slices.Contains(no, in.ID) {
			left = append(left, n.Name)
			continue
		}
		out = append(out, in.ID)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(left) > 0 {
		l.warn(svc, "NodesNotUsable", "nodes left out, their host cannot serve load balancers: %s", strings.Join(left, ", "))
	}
	if len(out) == 0 {
		return nil, errors.New("none of the nodes can be behind a load balancer")
	}
	if len(out) > maxNodes {
		l.warn(svc, "TooManyNodes", "%d nodes, the load balancer uses the first %d", len(out), maxNodes)
		out = out[:maxNodes]
	}
	return out, nil
}

func (l *loadBalancers) EnsureLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	defer l.lock(svc)()

	want, err := ports(svc)
	if err != nil {
		return nil, err
	}
	ips, err := wantedIPs(svc)
	if err != nil {
		return nil, err
	}
	vms, err := l.vms(ctx, svc, nodes)
	if err != nil {
		return nil, err
	}
	lb, err := l.find(ctx, svc)
	if err != nil {
		return nil, err
	}
	if lb == nil {
		if len(vms) == 0 {
			return nil, errors.New("no nodes for the load balancer yet")
		}
		name := l.GetLoadBalancerName(ctx, clusterName, svc)
		if _, err = l.api.CreateLoadBalancer(ctx, name, "Managed by Kubernetes, do not change. "+marker(svc)); err != nil {
			return nil, err
		}
		if lb, err = l.reload(ctx, svc); err != nil {
			return nil, err
		}
	}

	// every step looks at what is there, so a run that broke off is
	// continued by the next one
	if len(lb.Backends) == 0 {
		if err := l.api.CreateBackend(ctx, lb.ID, backendName, vms); err != nil {
			return nil, err
		}
		if lb, err = l.reload(ctx, svc); err != nil {
			return nil, err
		}
	}
	if len(lb.Backends) != 1 {
		return nil, fmt.Errorf("load balancer %s has %d backends, not one: it was changed by hand", lb.ID, len(lb.Backends))
	}
	backend := lb.Backends[0]
	if err := l.syncMembers(ctx, &backend, vms); err != nil {
		return nil, err
	}
	check := checkOf(want)
	if have := backend.HealthCheck; have == nil {
		err = l.api.CreateHealthCheck(ctx, backend.ID, check)
	} else {
		id := have.ID
		have.ID = ""
		if *have != check {
			err = l.api.UpdateHealthCheck(ctx, id, check)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := l.syncFrontends(ctx, svc, lb, ips); err != nil {
		return nil, err
	}
	if lb, err = l.reload(ctx, svc); err != nil {
		return nil, err
	}
	if err := l.syncRules(ctx, lb, backend.ID, want); err != nil {
		return nil, err
	}
	if lb, err = l.reload(ctx, svc); err != nil {
		return nil, err
	}
	for _, f := range lb.FrontendIPs {
		if f.Status != nil && f.Status.State == "FAILED" {
			return nil, fmt.Errorf("load balancer %s: %s failed: %s", lb.ID, f.IP, f.Status.Error)
		}
		if f.Status == nil || f.Status.State != "ACTIVE" {
			return nil, api.NewRetryError(fmt.Sprintf("load balancer %s: %s is being set up", lb.ID, f.IP), retryAfter)
		}
	}
	return statusOf(svc, lb), nil
}

func (l *loadBalancers) reload(ctx context.Context, svc *v1.Service) (*wxapi.LoadBalancer, error) {
	lb, err := l.find(ctx, svc)
	if err == nil && lb == nil {
		err = errors.New("the load balancer is gone while it was being set up")
	}
	return lb, err
}

func (l *loadBalancers) syncMembers(ctx context.Context, b *wxapi.Backend, vms []string) error {
	var add, drop []string
	have := make([]string, 0, len(b.Members))
	for _, m := range b.Members {
		have = append(have, m.VMID)
		if !slices.Contains(vms, m.VMID) {
			drop = append(drop, m.VMID)
		}
	}
	for _, id := range vms {
		if !slices.Contains(have, id) {
			add = append(add, id)
		}
	}
	// the new ones first, so there is always somebody to answer
	if len(add) > 0 {
		if err := l.api.AddVMs(ctx, b.ID, add); err != nil {
			return err
		}
	}
	if len(drop) > 0 {
		return l.api.RemoveVMs(ctx, b.ID, drop)
	}
	return nil
}

func (l *loadBalancers) syncFrontends(ctx context.Context, svc *v1.Service, lb *wxapi.LoadBalancer, ips map[v1.IPFamily]string) error {
	have := map[v1.IPFamily]bool{}
	for _, f := range lb.FrontendIPs {
		fam := v1.IPFamily(f.IPVersion)
		ip := ips[fam]
		// without a named IP the one it has stays, whoever brought it
		if slices.Contains(families(svc), fam) && !have[fam] && (ip == "" || bare(f.IP) == ip) {
			have[fam] = true
			continue
		}
		if err := l.dropFrontend(ctx, svc, f); err != nil {
			return err
		}
	}
	for _, fam := range families(svc) {
		if have[fam] {
			continue
		}
		if ip := ips[fam]; ip != "" {
			list, err := l.api.FloatingIPs(ctx)
			if err != nil {
				return err
			}
			k := slices.IndexFunc(list, func(f wxapi.FloatingIP) bool { return bare(f.IP) == ip })
			if k < 0 {
				return fmt.Errorf("%s is not a floating IP of this project", ip)
			}
			if err := l.api.CreateFrontend(ctx, lb.ID, frontendProvided, list[k].ID); err != nil {
				return err
			}
			continue
		}
		v6 := fam == v1.IPv6Protocol
		ip, err := l.api.CreateFloatingIP(ctx, v6)
		if err != nil {
			return err
		}
		if err := l.api.CreateFrontend(ctx, lb.ID, frontendAllocated, ip.ID); err != nil {
			// nobody would find this IP again. The context may be the reason
			// for the failure, so not with it.
			back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if e := l.api.DeleteFloatingIP(back, ip.ID, v6); e != nil {
				l.warn(svc, "FloatingIPLeft", "floating IP %s is unused and could not be deleted: %v", ip.IP, e)
			}
			return err
		}
	}
	return nil
}

func retain(svc *v1.Service) bool {
	keep, err := strconv.ParseBool(svc.Annotations[AnnotationRetainIP])
	return err == nil && keep
}

// dropFrontend takes a VIP away, and its IP if it was allocated here and is
// not to be kept. The IP is released after the frontend: a load balancer
// holds it until then.
func (l *loadBalancers) dropFrontend(ctx context.Context, svc *v1.Service, f wxapi.Frontend) error {
	if err := l.api.DeleteFrontend(ctx, f.ID); err != nil && !wxapi.IsNotFound(err) {
		return err
	}
	return l.release(ctx, svc, f)
}

func (l *loadBalancers) release(ctx context.Context, svc *v1.Service, f wxapi.Frontend) error {
	if f.Name != frontendAllocated || f.FloatingIPID == "" || retain(svc) {
		return nil
	}
	// with the frontend gone nothing points to this IP any more, so the next
	// run would not find it: try a few times, then say so
	var err error
	for try := 0; try < releaseTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(releasePause):
			}
		}
		err = l.api.DeleteFloatingIP(ctx, f.FloatingIPID, f.IPVersion == string(v1.IPv6Protocol))
		if err == nil || wxapi.IsNotFound(err) {
			return nil
		}
	}
	l.warn(svc, "FloatingIPLeft", "floating IP %s is unused and could not be deleted, delete it by hand: %v", f.IP, err)
	return nil
}

func (l *loadBalancers) syncRules(ctx context.Context, lb *wxapi.LoadBalancer, backendID string, want []int32) error {
	for _, f := range lb.FrontendIPs {
		have := map[int32]bool{}
		// the old ports first: a VIP has room for 8
		for _, r := range lb.Rules {
			if r.FrontendIPID != f.ID {
				continue
			}
			if slices.Contains(want, r.FrontendPort) && r.Backend == backendID {
				have[r.FrontendPort] = true
			} else if err := l.api.DeleteRule(ctx, r.ID); err != nil && !wxapi.IsNotFound(err) {
				return err
			}
		}
		for _, p := range want {
			if !have[p] {
				if err := l.api.CreateRule(ctx, f.ID, backendID, p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (l *loadBalancers) UpdateLoadBalancer(ctx context.Context, _ string, svc *v1.Service, nodes []*v1.Node) error {
	defer l.lock(svc)()

	lb, err := l.find(ctx, svc)
	if err != nil {
		return err
	}
	if lb == nil || len(lb.Backends) != 1 {
		return errors.New("the load balancer is not complete yet")
	}
	vms, err := l.vms(ctx, svc, nodes)
	if err != nil {
		return err
	}
	return l.syncMembers(ctx, &lb.Backends[0], vms)
}

// EnsureLoadBalancerDeleted removes frontend by frontend, each with its IP,
// and the load balancer last: when this breaks off in between, the next run
// still finds the frontends that are left.
func (l *loadBalancers) EnsureLoadBalancerDeleted(ctx context.Context, _ string, svc *v1.Service) error {
	defer l.lock(svc)()

	lb, err := l.find(ctx, svc)
	if err != nil || lb == nil {
		return err
	}
	for _, f := range lb.FrontendIPs {
		if err := l.dropFrontend(ctx, svc, f); err != nil {
			return err
		}
	}
	if err := l.api.DeleteLoadBalancer(ctx, lb.ID); err != nil && !wxapi.IsNotFound(err) {
		return err
	}
	return nil
}
