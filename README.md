# WX-ONE cloud provider for Kubernetes

- **Nodes** get their instance as provider ID (`wxone://<instance id>`), their
  addresses and their zone. A node whose instance is deleted is removed.
- **Services of type `LoadBalancer`** get a WX-ONE load balancer with a floating
  IP. The nodes are its backends and follow the cluster.

## Install

The kubelets must run with `--cloud-provider=external` (RKE2:
`disable-cloud-controller: true` and `kubelet-arg: cloud-provider=external`).

    kubectl -n kube-system create secret generic wx-one-api \
      --from-literal=username=... --from-literal=password=...
    helm install wx-one-cloud-provider oci://ghcr.io/wx-one/charts/cloud-provider-wx-one -n kube-system \
      --set api.projectId=... --set clusterName=...

In a cluster that runs without `--cloud-provider=external`, add
`--set manageNodes=false`: Services get their load balancers, the nodes are left
alone. On WX-ONE Managed Kubernetes there is nothing to install.

A new node takes the instance of the same name; the name of the node must be the
name of the instance.

## Services

| Annotation | Meaning |
|---|---|
| `loadbalancer.wx-one.eu/retain-ip: "true"` | keep the allocated IP when the Service is deleted |
| `loadbalancer.wx-one.eu/floating-ips: "203.0.113.7"` | use this floating IP of the project (one per IP family, comma separated); it is never deleted |

Without `retain-ip` the load balancer and its IP go with the Service.

IPv6 follows `spec.ipFamilies` of the Service, so only a dual-stack cluster gets it.

The client's address is preserved. The packets reach the node with the IP of the
load balancer as destination, and the node answers the client directly. The CNI
has to do that for the IPs in the Service's status, as Calico and kube-proxy do.

Limits: TCP, 8 ports per Service, 64 nodes. The hosts of the nodes must support
load balancers; nodes on other hosts are left out, with an event at the Service.

## Safety

Only load balancers with the UID of the Service in their description are changed or
deleted. An instance counts as deleted only when the API lists the project's instances
without it; an error or an empty project never removes a node, and neither does a node
name that matches no instance.

## Requests

One request lists the instances for all nodes. It is made about once an hour, when a node
joins, and when a node is not Ready: at once, then less and less often down to every 15
minutes (a stopped instance). So the node of a deleted instance is gone after about 2
minutes, or up to 15 minutes if the instance was stopped long before. A new address of an
instance shows at its node within about an hour.

## Images

`ghcr.io/wx-one/cloud-provider-wx-one:<tag>`, linux/amd64, signed with cosign
(keyless) and with an SBOM at each release.

    cosign verify ghcr.io/wx-one/cloud-provider-wx-one:<tag> \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      --certificate-identity-regexp '^https://github.com/wx-one/cloud-provider-wx-one/.github/workflows/release.yml@refs/tags/v'

## License

Apache-2.0
