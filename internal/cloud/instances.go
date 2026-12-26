package cloud

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	cloudprovider "k8s.io/cloud-provider"
	cloudproviderapi "k8s.io/cloud-provider/api"

	"github.com/wx-one/cloud-provider-wx-one/internal/wxapi"
)

const (
	providerPrefix = ProviderName + "://"
	statusDeleted  = "DELETED"
	statusStopped  = "STOPPED"
)

// The node controllers ask per node: for all of them on every status update
// (--node-status-update-frequency) and for those that are not ready on every
// round (--node-monitor-period). One list answers all of them, and the longer
// a node is not ready (a stopped VM), the older the list may be. A node missing
// in it is looked up again before it counts as gone.
const (
	// StatusUpdateFrequency and MonitorPeriod are the defaults of the flags.
	StatusUpdateFrequency = time.Hour
	MonitorPeriod         = time.Minute

	listMaxAge  = 50 * time.Second // less than a round
	listMinWait = 10 * time.Second
)

// notReadyMaxAge is how old the list may be for a node that has not been
// ready for that long.
func notReadyMaxAge(since time.Duration) time.Duration {
	switch {
	case since < 3*time.Minute:
		return listMaxAge
	case since < 10*time.Minute:
		return 2 * time.Minute
	case since < 30*time.Minute:
		return 5 * time.Minute
	}
	return 15 * time.Minute
}

// notReady: when the controller began to ask about a node, and last did. It
// only asks while the node is not ready, on every round.
type notReady struct{ first, last time.Time }

type instances struct {
	api wxapi.API

	mu    sync.Mutex
	list  []wxapi.Instance
	at    time.Time
	err   error // of the last request, at errAt
	errAt time.Time
	down  map[string]notReady // by node name and UID
	now   func() time.Time    // tests
}

func (i *instances) clock() time.Time {
	if i.now != nil {
		return i.now()
	}
	return time.Now()
}

// downMaxAge notes that the controller asks about a node that is not ready
// and returns how old the list may be for it.
func (i *instances) downMaxAge(node *v1.Node) time.Duration {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.clock()
	if i.down == nil {
		i.down = map[string]notReady{}
	}
	for k, d := range i.down {
		// not asked about for some rounds: ready again, or removed
		if now.Sub(d.last) > 3*MonitorPeriod {
			delete(i.down, k)
		}
	}
	k := node.Name + "/" + string(node.UID)
	d, ok := i.down[k]
	if !ok {
		d.first = now
	}
	d.last = now
	i.down[k] = d
	return notReadyMaxAge(now.Sub(d.first))
}

// all returns the project's instances, at most maxAge old.
func (i *instances) all(ctx context.Context, maxAge time.Duration) ([]wxapi.Instance, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.clock()
	if !i.at.IsZero() && now.Sub(i.at) < maxAge {
		return i.list, nil
	}
	// a failed request is not repeated for every node either
	if i.err != nil && now.Sub(i.errAt) < listMinWait {
		return nil, i.err
	}
	list, err := i.api.Instances(ctx)
	i.err, i.errAt = err, now
	if err != nil {
		return nil, err
	}
	// this controller runs on an instance itself: an empty project is the
	// wrong project or the wrong API key, not a cluster without nodes
	if len(list) == 0 {
		return nil, errors.New("the project has no instances at all; check WX_ONE_PROJECT_ID and the API key")
	}
	i.list, i.at = list, now
	return list, nil
}

var _ cloudprovider.InstancesV2 = (*instances)(nil)

// find returns the instance of a node, or nil when it is certainly gone:
// the controller then removes the node. So everything unclear is an error.
func (i *instances) find(ctx context.Context, node *v1.Node, maxAge time.Duration) (*wxapi.Instance, error) {
	if id := node.Spec.ProviderID; id != "" && !strings.HasPrefix(id, providerPrefix) {
		return nil, fmt.Errorf("node %s: provider ID %q is not from WX-ONE", node.Name, id)
	}
	all, err := i.all(ctx, maxAge)
	if err != nil {
		return nil, err
	}
	if in, err := match(node, all); in != nil || err != nil {
		return in, err
	}
	if all, err = i.all(ctx, listMinWait); err != nil {
		return nil, err
	}
	return match(node, all)
}

func match(node *v1.Node, all []wxapi.Instance) (*wxapi.Instance, error) {
	id, own := strings.CutPrefix(node.Spec.ProviderID, providerPrefix)
	if own {
		for k := range all {
			if strings.EqualFold(all[k].ID, id) && all[k].Status != statusDeleted {
				return &all[k], nil
			}
		}
		return nil, nil
	}
	// a new node, by name, and by address where the name is not unique; or a
	// node of another provider (RKE2's own writes rke2://<name>), where the
	// address always has to agree
	foreign := id != ""
	var named []*wxapi.Instance
	for k := range all {
		if strings.EqualFold(all[k].Name, node.Name) && all[k].Status != statusDeleted {
			named = append(named, &all[k])
		}
	}
	if len(named) > 1 || (foreign && len(named) == 1) {
		ips := nodeIPs(node)
		named = slices.DeleteFunc(named, func(in *wxapi.Instance) bool {
			return !slices.ContainsFunc(in.Addresses, func(a string) bool { return slices.Contains(ips, bare(a)) })
		})
		if len(named) == 0 && foreign {
			return nil, nil
		}
		if len(named) != 1 {
			// not "gone": the node would be deleted
			return nil, fmt.Errorf("node %s: several instances have this name and the address does not tell which", node.Name)
		}
	}
	if len(named) == 0 {
		return nil, nil
	}
	return named[0], nil
}

func bare(a string) string {
	a, _, _ = strings.Cut(a, "/")
	if ip := net.ParseIP(a); ip != nil {
		return ip.String()
	}
	return ""
}

func nodeIPs(node *v1.Node) []string {
	var out []string
	for _, a := range strings.Split(node.Annotations[cloudproviderapi.AnnotationAlphaProvidedIPAddr], ",") {
		if ip := bare(strings.TrimSpace(a)); ip != "" {
			out = append(out, ip)
		}
	}
	for _, a := range node.Status.Addresses {
		if ip := bare(a.Address); a.Type == v1.NodeInternalIP && ip != "" {
			out = append(out, ip)
		}
	}
	return out
}

func (i *instances) InstanceExists(ctx context.Context, node *v1.Node) (bool, error) {
	in, err := i.find(ctx, node, i.downMaxAge(node))
	if in == nil && err == nil && node.Spec.ProviderID == "" {
		// never matched, so its name may just differ from the instance's: not "gone"
		return false, fmt.Errorf("node %s has no provider ID and no instance has its name; the node name must be the instance name", node.Name)
	}
	return in != nil, err
}

func (i *instances) InstanceShutdown(ctx context.Context, node *v1.Node) (bool, error) {
	in, err := i.find(ctx, node, i.downMaxAge(node))
	if err != nil {
		return false, err
	}
	return in != nil && in.Status == statusStopped, nil
}

func (i *instances) InstanceMetadata(ctx context.Context, node *v1.Node) (*cloudprovider.InstanceMetadata, error) {
	in, err := i.find(ctx, node, listMaxAge)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, fmt.Errorf("node %s: no instance of this name in the project", node.Name)
	}
	addresses := []v1.NodeAddress{{Type: v1.NodeHostName, Address: node.Name}}
	add := func(t v1.NodeAddressType, a string) {
		if ip := bare(a); ip != "" {
			addresses = append(addresses, v1.NodeAddress{Type: t, Address: ip})
		}
	}
	for _, a := range in.Addresses {
		add(v1.NodeInternalIP, a)
	}
	for _, f := range in.FloatingIPs {
		add(v1.NodeExternalIP, f.IP)
	}
	return &cloudprovider.InstanceMetadata{
		ProviderID:    providerPrefix + in.ID,
		InstanceType:  in.FlavorID,
		NodeAddresses: addresses,
		// the API writes zones with underscores, everything else with dashes
		Zone: strings.ReplaceAll(in.AvailabilityZone, "_", "-"),
	}, nil
}
