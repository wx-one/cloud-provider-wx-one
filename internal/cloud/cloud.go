// Package cloud is the WX-ONE cloud provider for Kubernetes: nodes are
// WX-ONE instances, Services of type LoadBalancer are WX-ONE load balancers.
package cloud

import (
	"fmt"
	"io"
	"os"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
	cloudprovider "k8s.io/cloud-provider"

	"github.com/wx-one/cloud-provider-wx-one/internal/wxapi"
)

// ProviderName is the --cloud-provider name and the scheme of provider IDs,
// the same as the Cluster API provider writes: wxone://<instance id>.
const ProviderName = "wxone"

type Cloud struct {
	instances *instances
	lb        *loadBalancers
}

func init() {
	cloudprovider.RegisterCloudProvider(ProviderName, func(io.Reader) (cloudprovider.Interface, error) {
		env := map[string]string{}
		for _, k := range []string{"WX_ONE_HOST", "WX_ONE_USERNAME", "WX_ONE_PASSWORD", "WX_ONE_PROJECT_ID"} {
			if env[k] = os.Getenv(k); env[k] == "" {
				return nil, fmt.Errorf("%s is not set", k)
			}
		}
		return New(wxapi.New(env["WX_ONE_HOST"], env["WX_ONE_USERNAME"], env["WX_ONE_PASSWORD"], env["WX_ONE_PROJECT_ID"])), nil
	})
}

// New returns the provider on top of an API client.
func New(api wxapi.API) *Cloud {
	in := &instances{api: api}
	return &Cloud{instances: in, lb: &loadBalancers{api: api, instances: in}}
}

func (c *Cloud) Initialize(b cloudprovider.ControllerClientBuilder, stop <-chan struct{}) {
	client := b.ClientOrDie("wx-one-cloud-controller")
	events := record.NewBroadcaster()
	events.StartRecordingToSink(&corev1.EventSinkImpl{Interface: client.CoreV1().Events("")})
	c.lb.events = events.NewRecorder(scheme.Scheme, v1.EventSource{Component: "wx-one-cloud-controller"})
	go func() {
		<-stop
		events.Shutdown()
	}()
}

func (c *Cloud) LoadBalancer() (cloudprovider.LoadBalancer, bool) { return c.lb, true }
func (c *Cloud) InstancesV2() (cloudprovider.InstancesV2, bool)   { return c.instances, true }
func (c *Cloud) Instances() (cloudprovider.Instances, bool)       { return nil, false }
func (c *Cloud) Zones() (cloudprovider.Zones, bool)               { return nil, false }
func (c *Cloud) Clusters() (cloudprovider.Clusters, bool)         { return nil, false }
func (c *Cloud) Routes() (cloudprovider.Routes, bool)             { return nil, false }
func (c *Cloud) ProviderName() string                             { return ProviderName }
func (c *Cloud) HasClusterID() bool                               { return true }
