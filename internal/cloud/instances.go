package cloud

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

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

type instances struct{ api wxapi.API }

var _ cloudprovider.InstancesV2 = (*instances)(nil)

// find returns the instance of a node, or nil when it is certainly gone:
// the controller then removes the node. So everything unclear is an error.
func (i *instances) find(ctx context.Context, node *v1.Node) (*wxapi.Instance, error) {
	if id := node.Spec.ProviderID; id != "" && !strings.HasPrefix(id, providerPrefix) {
		return nil, fmt.Errorf("node %s: provider ID %q is not from WX-ONE", node.Name, id)
	}
	all, err := i.api.Instances(ctx)
	if err != nil {
		return nil, err
	}
	// this controller runs on an instance itself: an empty project is the
	// wrong project or the wrong API key, not a cluster without nodes
	if len(all) == 0 {
		return nil, errors.New("the project has no instances at all; check WX_ONE_PROJECT_ID and the API key")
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
	in, err := i.find(ctx, node)
	return in != nil, err
}

func (i *instances) InstanceShutdown(ctx context.Context, node *v1.Node) (bool, error) {
	in, err := i.find(ctx, node)
	if err != nil {
		return false, err
	}
	return in != nil && in.Status == statusStopped, nil
}

func (i *instances) InstanceMetadata(ctx context.Context, node *v1.Node) (*cloudprovider.InstanceMetadata, error) {
	in, err := i.find(ctx, node)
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
