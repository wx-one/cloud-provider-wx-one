package cloud

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cloud-provider/api"

	"github.com/wx-one/cloud-provider-wx-one/internal/wxapi"
)

// fake behaves like the inventory where it matters: a floating IP in use
// cannot be deleted, a VIP takes 8 ports, everything has an id.
type fake struct {
	lists       int
	n           int
	vms         []wxapi.Instance
	unsupported []string
	ips         []wxapi.FloatingIP
	lbs         []wxapi.LoadBalancer
	state       string
	fail        map[string]error
	calls       []string
}

func (f *fake) call(name string) error {
	f.calls = append(f.calls, name)
	return f.fail[name]
}
func (f *fake) id(p string) string { f.n++; return fmt.Sprintf("%s%d", p, f.n) }

func (f *fake) Instances(context.Context) ([]wxapi.Instance, error) {
	f.lists++
	return f.vms, f.fail["Instances"]
}
func (f *fake) UnsupportedVMs(context.Context) ([]string, error) { return f.unsupported, nil }
func (f *fake) FloatingIPs(context.Context) ([]wxapi.FloatingIP, error) {
	return slices.Clone(f.ips), nil
}
func (f *fake) CreateFloatingIP(_ context.Context, v6 bool) (*wxapi.FloatingIP, error) {
	if err := f.call("CreateFloatingIP"); err != nil {
		return nil, err
	}
	id := f.id("ip")
	ip := wxapi.FloatingIP{ID: id, IP: "203.0.113." + id[2:], IPVersion: "IPv4"}
	if v6 {
		ip.IP, ip.IPVersion = "2001:db8::"+id[2:], "IPv6"
	}
	f.ips = append(f.ips, ip)
	return &ip, nil
}
func (f *fake) DeleteFloatingIP(_ context.Context, id string, v6 bool) error {
	if err := f.call("DeleteFloatingIP"); err != nil {
		return err
	}
	for _, lb := range f.lbs {
		for _, fe := range lb.FrontendIPs {
			if fe.FloatingIPID == id {
				return errors.New("floating IP in use")
			}
		}
	}
	k := slices.IndexFunc(f.ips, func(i wxapi.FloatingIP) bool { return i.ID == id })
	if k < 0 {
		return &wxapi.Error{Code: "NOT_FOUND"}
	}
	if v6 != (f.ips[k].IPVersion == "IPv6") {
		return errors.New("wrong family")
	}
	f.ips = slices.Delete(f.ips, k, k+1)
	return nil
}
func (f *fake) LoadBalancers(context.Context) ([]wxapi.LoadBalancer, error) {
	out := slices.Clone(f.lbs)
	for i := range out {
		out[i].FrontendIPs = slices.Clone(out[i].FrontendIPs)
		out[i].Rules = slices.Clone(out[i].Rules)
		out[i].Backends = slices.Clone(out[i].Backends)
		for k := range out[i].FrontendIPs {
			out[i].FrontendIPs[k].Status = &struct{ State, Error string }{State: f.state}
		}
		for k, b := range out[i].Backends {
			if b.HealthCheck != nil {
				h := *b.HealthCheck
				out[i].Backends[k].HealthCheck = &h
			}
		}
	}
	return out, f.fail["LoadBalancers"]
}
func (f *fake) CreateLoadBalancer(_ context.Context, name, d string) (*wxapi.LoadBalancer, error) {
	if err := f.call("CreateLoadBalancer"); err != nil {
		return nil, err
	}
	f.lbs = append(f.lbs, wxapi.LoadBalancer{ID: f.id("lb"), Name: name, Description: d})
	return &f.lbs[len(f.lbs)-1], nil
}
func (f *fake) DeleteLoadBalancer(_ context.Context, id string) error {
	if err := f.call("DeleteLoadBalancer"); err != nil {
		return err
	}
	f.lbs = slices.DeleteFunc(f.lbs, func(l wxapi.LoadBalancer) bool { return l.ID == id })
	return nil
}
func (f *fake) lb(id string) *wxapi.LoadBalancer {
	for i := range f.lbs {
		if f.lbs[i].ID == id {
			return &f.lbs[i]
		}
	}
	panic(id)
}
func (f *fake) backend(id string) *wxapi.Backend {
	for i := range f.lbs {
		for k := range f.lbs[i].Backends {
			if f.lbs[i].Backends[k].ID == id {
				return &f.lbs[i].Backends[k]
			}
		}
	}
	panic(id)
}
func (f *fake) CreateFrontend(_ context.Context, lb, name, ip string) error {
	if err := f.call("CreateFrontend"); err != nil {
		return err
	}
	k := slices.IndexFunc(f.ips, func(i wxapi.FloatingIP) bool { return i.ID == ip })
	l := f.lb(lb)
	l.FrontendIPs = append(l.FrontendIPs, wxapi.Frontend{ID: f.id("fe"), Name: name, FloatingIPID: ip, IP: f.ips[k].IP, IPVersion: f.ips[k].IPVersion})
	return nil
}
func (f *fake) DeleteFrontend(_ context.Context, id string) error {
	if err := f.call("DeleteFrontend"); err != nil {
		return err
	}
	for i := range f.lbs {
		f.lbs[i].FrontendIPs = slices.DeleteFunc(f.lbs[i].FrontendIPs, func(x wxapi.Frontend) bool { return x.ID == id })
		f.lbs[i].Rules = slices.DeleteFunc(f.lbs[i].Rules, func(x wxapi.Rule) bool { return x.FrontendIPID == id })
	}
	return nil
}
func (f *fake) CreateBackend(ctx context.Context, lb, name string, vms []string) error {
	if err := f.call("CreateBackend"); err != nil {
		return err
	}
	l, id := f.lb(lb), f.id("be")
	l.Backends = append(l.Backends, wxapi.Backend{ID: id, Name: name})
	f.add(id, vms)
	return nil
}
func (f *fake) add(id string, vms []string) {
	b := f.backend(id)
	for _, v := range vms {
		b.Members = append(b.Members, struct{ VMID string }{v})
	}
}
func (f *fake) CreateHealthCheck(_ context.Context, id string, h wxapi.HealthCheck) error {
	h.ID = f.id("hc")
	f.backend(id).HealthCheck = &h
	return f.call("CreateHealthCheck")
}
func (f *fake) UpdateHealthCheck(_ context.Context, id string, h wxapi.HealthCheck) error {
	for i := range f.lbs {
		for k, b := range f.lbs[i].Backends {
			if b.HealthCheck != nil && b.HealthCheck.ID == id {
				h.ID = id
				f.lbs[i].Backends[k].HealthCheck = &h
			}
		}
	}
	return f.call("UpdateHealthCheck")
}
func (f *fake) AddVMs(_ context.Context, id string, vms []string) error {
	f.add(id, vms)
	return f.call("AddVMs")
}
func (f *fake) RemoveVMs(_ context.Context, id string, vms []string) error {
	b := f.backend(id)
	b.Members = slices.DeleteFunc(slices.Clone(b.Members), func(m struct{ VMID string }) bool { return slices.Contains(vms, m.VMID) })
	return f.call("RemoveVMs")
}
func (f *fake) CreateRule(_ context.Context, fe, be string, port int32) error {
	if err := f.call("CreateRule"); err != nil {
		return err
	}
	for i := range f.lbs {
		if slices.ContainsFunc(f.lbs[i].FrontendIPs, func(x wxapi.Frontend) bool { return x.ID == fe }) {
			n := 0
			for _, r := range f.lbs[i].Rules {
				if r.FrontendIPID == fe {
					n++
				}
			}
			if n >= 8 {
				return errors.New("A VIP serves at most 8 ports")
			}
			f.lbs[i].Rules = append(f.lbs[i].Rules, wxapi.Rule{ID: f.id("r"), FrontendIPID: fe, Backend: be, FrontendPort: port})
		}
	}
	return nil
}
func (f *fake) DeleteRule(_ context.Context, id string) error {
	for i := range f.lbs {
		f.lbs[i].Rules = slices.DeleteFunc(f.lbs[i].Rules, func(x wxapi.Rule) bool { return x.ID == id })
	}
	return f.call("DeleteRule")
}

func node(name, id string) *v1.Node {
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if id != "" {
		n.Spec.ProviderID = "wxone://" + id
	}
	return n
}

func service(ports ...int32) *v1.Service {
	s := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "uid-1", Annotations: map[string]string{}}}
	for _, p := range ports {
		s.Spec.Ports = append(s.Spec.Ports, v1.ServicePort{Port: p, Protocol: v1.ProtocolTCP})
	}
	return s
}

func setup() (*fake, *Cloud, []*v1.Node) {
	releasePause = 0
	f := &fake{state: "ACTIVE", fail: map[string]error{}, vms: []wxapi.Instance{
		{ID: "vm-a", Name: "n1", Status: "RUNNING", AvailabilityZone: "wx_dus_1", FlavorID: "f", Addresses: []string{"10.0.0.5"}},
		{ID: "vm-b", Name: "n2", Status: "RUNNING"}, {ID: "vm-c", Name: "n3", Status: "STOPPED"},
	}}
	return f, New(f), []*v1.Node{node("n1", "vm-a"), node("n2", "vm-b")}
}

func ensure(t *testing.T, c *Cloud, s *v1.Service, n []*v1.Node) *v1.LoadBalancerStatus {
	t.Helper()
	st, err := c.lb.EnsureLoadBalancer(context.Background(), "c1", s, n)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func members(f *fake) string {
	var out []string
	for _, m := range f.lbs[0].Backends[0].Members {
		out = append(out, m.VMID)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func rulePorts(f *fake) string {
	var out []string
	for _, r := range f.lbs[0].Rules {
		out = append(out, fmt.Sprint(r.FrontendPort))
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func TestLifecycle(t *testing.T) {
	f, c, nodes := setup()
	s := service(443, 80)
	st := ensure(t, c, s, nodes)
	if len(st.Ingress) != 1 || st.Ingress[0].IP != f.ips[0].IP || *st.Ingress[0].IPMode != v1.LoadBalancerIPModeVIP {
		t.Fatalf("status %+v", st)
	}
	if members(f) != "vm-a,vm-b" || rulePorts(f) != "443,80" || f.lbs[0].Backends[0].HealthCheck.Port != 80 {
		t.Fatalf("%s %s %+v", members(f), rulePorts(f), f.lbs[0])
	}
	f.calls = nil
	ensure(t, c, s, nodes)
	if len(f.calls) != 0 {
		t.Fatalf("a second run changes something: %v", f.calls)
	}

	// 8 new ports next to 2 old ones: the old ones have to go first
	s2 := service(1, 2, 3, 4, 5, 6, 7, 8)
	ensure(t, c, s2, nodes)
	if rulePorts(f) != "1,2,3,4,5,6,7,8" || f.lbs[0].Backends[0].HealthCheck.Port != 1 {
		t.Fatal(rulePorts(f))
	}

	if err := c.lb.UpdateLoadBalancer(context.Background(), "c1", s, []*v1.Node{node("n2", "vm-b"), node("n3", "vm-c")}); err != nil {
		t.Fatal(err)
	}
	if members(f) != "vm-b,vm-c" {
		t.Fatal(members(f))
	}

	if err := c.lb.EnsureLoadBalancerDeleted(context.Background(), "c1", s); err != nil {
		t.Fatal(err)
	}
	if len(f.lbs) != 0 || len(f.ips) != 0 {
		t.Fatalf("left: %+v %+v", f.lbs, f.ips)
	}
	if err := c.lb.EnsureLoadBalancerDeleted(context.Background(), "c1", s); err != nil {
		t.Fatal("deleting twice:", err)
	}
}

func TestRetainAndProvidedIPs(t *testing.T) {
	for _, tc := range []struct {
		annotation, value string
		left              int
	}{{AnnotationRetainIP, "true", 1}, {AnnotationRetainIP, "false", 0}, {AnnotationRetainIP, "yes please", 0}, {AnnotationIPs, "198.51.100.7", 1}} {
		f, c, nodes := setup()
		if tc.annotation == AnnotationIPs {
			f.ips = []wxapi.FloatingIP{{ID: "mine", IP: "198.51.100.7", IPVersion: "IPv4"}}
		}
		s := service(80)
		s.Annotations[tc.annotation] = tc.value
		ensure(t, c, s, nodes)
		if len(f.ips) != 1 {
			t.Fatalf("%s: %d IPs", tc.value, len(f.ips))
		}
		if err := c.lb.EnsureLoadBalancerDeleted(context.Background(), "c1", s); err != nil {
			t.Fatal(err)
		}
		if len(f.ips) != tc.left || len(f.lbs) != 0 {
			t.Fatalf("%s=%s: %d IPs left, want %d", tc.annotation, tc.value, len(f.ips), tc.left)
		}
	}
	f, c, nodes := setup()
	s := service(80)
	s.Annotations[AnnotationIPs] = "198.51.100.8"
	if _, err := c.lb.EnsureLoadBalancer(context.Background(), "c1", s, nodes); err == nil || len(f.ips) != 0 {
		t.Fatal("an IP of somebody else was taken")
	}
}

func TestDualStack(t *testing.T) {
	f, c, nodes := setup()
	s := service(80)
	s.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol}
	st := ensure(t, c, s, nodes)
	if len(st.Ingress) != 2 || !strings.Contains(st.Ingress[0].IP, ":") || rulePorts(f) != "80,80" {
		t.Fatalf("%+v", st)
	}
	// no IPv6 in the Service (a cluster without dual stack): the IPv6 goes
	s.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	if st = ensure(t, c, s, nodes); len(st.Ingress) != 1 || len(f.ips) != 1 {
		t.Fatalf("%+v %+v", st, f.ips)
	}
}

func TestBrokenOffRunsContinue(t *testing.T) {
	for _, step := range []string{"CreateLoadBalancer", "CreateBackend", "CreateHealthCheck", "CreateFloatingIP", "CreateFrontend", "CreateRule"} {
		f, c, nodes := setup()
		f.fail[step] = errors.New("down")
		if _, err := c.lb.EnsureLoadBalancer(context.Background(), "c1", service(80), nodes); err == nil {
			t.Fatal(step, "no error")
		}
		delete(f.fail, step)
		ensure(t, c, service(80), nodes)
		if len(f.lbs) != 1 || len(f.ips) != 1 || len(f.lbs[0].Backends) != 1 || rulePorts(f) != "80" {
			t.Fatalf("%s: %+v %+v", step, f.lbs, f.ips)
		}
	}
}

func TestNotReadyIsRetried(t *testing.T) {
	f, c, nodes := setup()
	f.state = "APPLYING"
	_, err := c.lb.EnsureLoadBalancer(context.Background(), "c1", service(80), nodes)
	var retry *api.RetryError
	if !errors.As(err, &retry) {
		t.Fatal(err)
	}
}

func TestOnlyOwnLoadBalancers(t *testing.T) {
	f, c, nodes := setup()
	f.lbs = []wxapi.LoadBalancer{{ID: "theirs", Name: "k8s-c1-shop-web", Description: "kubernetes-service-uid=uid-12"}}
	ensure(t, c, service(80), nodes)
	if err := c.lb.EnsureLoadBalancerDeleted(context.Background(), "c1", service(80)); err != nil {
		t.Fatal(err)
	}
	if len(f.lbs) != 1 || f.lbs[0].ID != "theirs" {
		t.Fatalf("%+v", f.lbs)
	}
}

func TestRefusals(t *testing.T) {
	f, c, nodes := setup()
	udp := service(53)
	udp.Spec.Ports[0].Protocol = v1.ProtocolUDP
	for _, s := range []*v1.Service{udp, service(1, 2, 3, 4, 5, 6, 7, 8, 9)} {
		if _, err := c.lb.EnsureLoadBalancer(context.Background(), "c1", s, nodes); err == nil {
			t.Fatal("taken")
		}
	}
	f.unsupported = []string{"vm-a"}
	ensure(t, c, service(80), nodes)
	if members(f) != "vm-b" {
		t.Fatal(members(f))
	}
}

func TestNodes(t *testing.T) {
	f, c, _ := setup()
	ctx := context.Background()
	in := c.instances
	clock := time.Now()
	in.now = func() time.Time { clock = clock.Add(time.Hour); return clock } // every call asks
	m, err := in.InstanceMetadata(ctx, node("n1", ""))
	if err != nil || m.ProviderID != "wxone://vm-a" || m.Zone != "wx-dus-1" || len(m.NodeAddresses) != 2 {
		t.Fatalf("%+v %v", m, err)
	}
	if ok, err := in.InstanceExists(ctx, node("n1", "gone")); ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := in.InstanceExists(ctx, node("other-name", "")); err == nil {
		t.Fatal("a node that never had an instance taken as gone")
	}
	if off, _ := in.InstanceShutdown(ctx, node("n3", "vm-c")); !off {
		t.Fatal("stopped VM not seen")
	}
	// unclear is never "gone": the node would be deleted
	f.fail["Instances"] = errors.New("forbidden")
	if _, err := in.InstanceExists(ctx, node("n1", "vm-a")); err == nil {
		t.Fatal("API error taken as gone")
	}
	delete(f.fail, "Instances")
	f.vms = nil
	if _, err := in.InstanceExists(ctx, node("n1", "vm-a")); err == nil {
		t.Fatal("empty project taken as gone")
	}
	f.vms = []wxapi.Instance{{ID: "1", Name: "n1", Addresses: []string{"10.0.0.1"}}, {ID: "2", Name: "n1", Addresses: []string{"10.0.0.2"}}}
	n := node("n1", "")
	if _, err := in.InstanceExists(ctx, n); err == nil {
		t.Fatal("two instances of one name")
	}
	n.Annotations = map[string]string{"alpha.kubernetes.io/provided-node-ip": "10.0.0.2"}
	if m, err := in.InstanceMetadata(ctx, n); err != nil || m.ProviderID != "wxone://2" {
		t.Fatal(m, err)
	}
}

// Managed clusters keep RKE2's own node controller: its provider IDs are
// rke2://<name>, only the load balancers are ours.
func TestMatchNodeOfAnotherProvider(t *testing.T) {
	node := &v1.Node{}
	node.Name, node.Spec.ProviderID = "w1", "rke2://w1"
	node.Status.Addresses = []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "10.0.0.5"}}
	for name, tc := range map[string]struct {
		all  []wxapi.Instance
		want string
	}{
		"name and address":      {[]wxapi.Instance{{ID: "a", Name: "w1", Addresses: []string{"10.0.0.5"}}}, "a"},
		"another VM's name":     {[]wxapi.Instance{{ID: "a", Name: "w1", Addresses: []string{"10.0.0.9"}}}, ""},
		"two of the name":       {[]wxapi.Instance{{ID: "a", Name: "w1", Addresses: []string{"10.0.0.9"}}, {ID: "b", Name: "w1", Addresses: []string{"10.0.0.5"}}}, "b"},
		"deleted":               {[]wxapi.Instance{{ID: "a", Name: "w1", Status: statusDeleted, Addresses: []string{"10.0.0.5"}}}, ""},
		"address of another VM": {[]wxapi.Instance{{ID: "a", Name: "db", Addresses: []string{"10.0.0.5"}}}, ""},
	} {
		got, err := match(node, tc.all)
		if err != nil || (got == nil) != (tc.want == "") || (got != nil && got.ID != tc.want) {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	// the node controllers never act on such a node
	if _, err := (&instances{}).InstanceExists(t.Context(), node); err == nil {
		t.Error("InstanceExists answered for a node of another provider")
	}
}

// The API is asked once per round, not per node.
func TestOneListPerRound(t *testing.T) {
	f, c, _ := setup()
	ctx := context.Background()
	in := c.instances
	clock := time.Now()
	in.now = func() time.Time { return clock }
	round := func() {
		for range 50 {
			for _, n := range []*v1.Node{node("n1", "vm-a"), node("n3", "vm-c")} {
				if ok, err := in.InstanceExists(ctx, n); !ok || err != nil {
					t.Fatal(ok, err)
				}
				if _, err := in.InstanceShutdown(ctx, n); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	round()
	clock = clock.Add(5 * time.Second)
	round()
	if f.lists != 1 {
		t.Fatalf("%d lists for one round", f.lists)
	}
	// a new VM is found without waiting for the next round
	f.vms = append(f.vms, wxapi.Instance{ID: "vm-d", Name: "n4", Status: "RUNNING"})
	clock = clock.Add(10 * time.Second)
	if m, err := in.InstanceMetadata(ctx, node("n4", "")); err != nil || m.ProviderID != "wxone://vm-d" || f.lists != 2 {
		t.Fatal(m, err, f.lists)
	}
	// many nodes nobody knows share one look-up as well
	for range 50 {
		if ok, err := in.InstanceExists(ctx, node("x", "gone")); ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if f.lists != 2 {
		t.Fatalf("%d lists", f.lists)
	}
	clock = clock.Add(time.Minute)
	round()
	if f.lists != 3 {
		t.Fatalf("%d lists after the next round", f.lists)
	}
}

// A stopped VM is asked about less and less, and at once when its node was
// ready in between.
func TestNotReadyBackoff(t *testing.T) {
	f, c, _ := setup()
	ctx := context.Background()
	in := c.instances
	clock := time.Now()
	in.now = func() time.Time { return clock }
	n := node("n3", "vm-c")
	rounds := func(minutes int) int {
		before := f.lists
		for range minutes {
			if ok, err := in.InstanceExists(ctx, n); !ok || err != nil {
				t.Fatal(ok, err)
			}
			if off, err := in.InstanceShutdown(ctx, n); !off || err != nil {
				t.Fatal(off, err)
			}
			clock = clock.Add(MonitorPeriod)
		}
		return f.lists - before
	}
	if got := rounds(3); got != 3 {
		t.Fatalf("%d lists in the first 3 minutes", got)
	}
	if got := rounds(57); got > 11 {
		t.Fatalf("%d lists in the rest of the hour", got)
	}
	if got := rounds(24 * 60); got > 24*4 {
		t.Fatalf("%d lists in a day", got)
	}
	// ready for a while, then down again: asked at once
	clock = clock.Add(5 * time.Minute)
	if got := rounds(1); got != 1 {
		t.Fatalf("%d lists when it is down again", got)
	}
	// a failing API is asked once a round, not per node
	f.fail["Instances"] = errors.New("down")
	clock = clock.Add(time.Hour)
	before := f.lists
	for range 50 {
		if _, err := in.InstanceExists(ctx, n); err == nil {
			t.Fatal("no error")
		}
	}
	if f.lists != before+1 {
		t.Fatalf("%d requests to a failing API", f.lists-before)
	}
}
