# Run 3 — Kubernetes baseline (NODE_OBJECT_TYPE=virtual_machine, no transform)

NetBox: http://127.0.0.1:32777/netbox

## Sites (0)


## Devices (0)


## Virtual machines (3)

| name | cluster | role | site | status |
|---|---|---|---|---|
| nbl-k8s-probe-control-plane | nbl-k8s-probe | Kubernetes Control Plane |  | active |
| nbl-k8s-probe-worker | nbl-k8s-probe | Kubernetes Node |  | active |
| nbl-k8s-probe-worker2 | nbl-k8s-probe | Kubernetes Node |  | active |

## Clusters (1)

| name | type | group |
|---|---|---|
| nbl-k8s-probe | Kubernetes | Kubernetes |

## Device roles (2)

| name | vm_role |
|---|---|
| Kubernetes Control Plane | True |
| Kubernetes Node | True |

## Manufacturers (0)


## Device types (0)


## Interfaces (0)


## VM interfaces (3)

| virtual machine | name |
|---|---|
| nbl-k8s-probe-control-plane | kubernetes |
| nbl-k8s-probe-worker | kubernetes |
| nbl-k8s-probe-worker2 | kubernetes |

## IP addresses (4)

| address | assigned to |
|---|---|
| 172.18.0.2/32 | virtualization.vminterface nbl-k8s-probe-worker2 / kubernetes |
| 172.18.0.3/32 | virtualization.vminterface nbl-k8s-probe-control-plane / kubernetes |
| 172.18.0.4/32 | virtualization.vminterface nbl-k8s-probe-worker / kubernetes |
| 203.0.113.50/32 |  |

## VLAN groups (0)

