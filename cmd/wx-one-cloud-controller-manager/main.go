// The WX-ONE cloud controller manager.
package main

import (
	"os"

	"k8s.io/apimachinery/pkg/util/wait"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider/app"
	"k8s.io/cloud-provider/app/config"
	"k8s.io/cloud-provider/names"
	"k8s.io/cloud-provider/options"
	"k8s.io/component-base/cli"
	cliflag "k8s.io/component-base/cli/flag"
	_ "k8s.io/component-base/metrics/prometheus/clientgo"
	_ "k8s.io/component-base/metrics/prometheus/version"
	"k8s.io/klog/v2"

	"github.com/wx-one/cloud-provider-wx-one/internal/cloud"
)

func main() {
	opts, err := options.NewCloudControllerManagerOptions()
	if err != nil {
		klog.Fatalf("options: %v", err)
	}
	opts.KubeCloudShared.CloudProvider.Name = cloud.ProviderName
	opts.KubeCloudShared.NodeMonitorPeriod.Duration = cloud.MonitorPeriod
	// up to 20 % more, so that clusters started together drift apart
	opts.NodeStatusUpdateFrequency.Duration = wait.Jitter(cloud.StatusUpdateFrequency, 0.2)
	command := app.NewCloudControllerManagerCommand(opts, initializer, app.DefaultInitFuncConstructors,
		names.CCMControllerAliases(), cliflag.NamedFlagSets{}, wait.NeverStop)
	os.Exit(cli.Run(command))
}

func initializer(cfg *config.CompletedConfig) cloudprovider.Interface {
	c := cfg.ComponentConfig.KubeCloudShared.CloudProvider
	provider, err := cloudprovider.InitCloudProvider(c.Name, c.CloudConfigFile)
	if err != nil {
		klog.Fatalf("cloud provider: %v", err)
	}
	if provider == nil {
		klog.Fatalf("cloud provider %q is unknown", c.Name)
	}
	return provider
}
