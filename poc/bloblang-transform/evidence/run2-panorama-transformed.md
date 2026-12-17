# Run 2 — Panorama transformed (no SITE_FROM_HOSTNAME_REGEX, Bloblang transform)

NetBox: http://127.0.0.1:32774/netbox

## Sites (3)

| name | slug | status | tags |
|---|---|---|---|
| 1 | 1 | active | discovered, paloalto, panorama, panorama-Panorama |
| 2 | 2 | active | discovered, paloalto, panorama, panorama-Panorama |
| Panorama | panorama | active | discovered, paloalto, panorama, panorama-Panorama |

## Devices (2)

| name | site | device type | role | cluster |
|---|---|---|---|---|
| pafw1 | 1 | PA-VM | Firewall |  |
| pafw2 | 2 | PA-VM | Firewall |  |

## Virtual machines (0)


## Clusters (0)


## Device roles (1)

| name | vm_role |
|---|---|
| Firewall | False |

## Manufacturers (1)

| name |
|---|
| Palo Alto Networks |

## Device types (1)

| model | manufacturer |
|---|---|
| PA-VM | Palo Alto Networks |

## Interfaces (30)

| device | name | type |
|---|---|---|
| pafw1 | ae1 | lag |
| pafw1 | ethernet1/1 | virtual |
| pafw1 | ethernet1/1.100 | virtual |
| pafw1 | ethernet1/2 | virtual |
| pafw1 | ethernet1/2.200 | virtual |
| pafw1 | ethernet1/3 | virtual |
| pafw1 | ethernet1/4 | virtual |
| pafw1 | ethernet1/5 | virtual |
| pafw1 | loopback | virtual |
| pafw1 | loopback.1 | virtual |
| pafw1 | management | virtual |
| pafw1 | tunnel | virtual |
| pafw1 | tunnel.1 | virtual |
| pafw1 | vlan | virtual |
| pafw1 | vlan.10 | virtual |
| pafw2 | ae1 | lag |
| pafw2 | ethernet1/1 | virtual |
| pafw2 | ethernet1/1.100 | virtual |
| pafw2 | ethernet1/2 | virtual |
| pafw2 | ethernet1/2.200 | virtual |
| pafw2 | ethernet1/3 | virtual |
| pafw2 | ethernet1/4 | virtual |
| pafw2 | ethernet1/5 | virtual |
| pafw2 | loopback | virtual |
| pafw2 | loopback.1 | virtual |
| pafw2 | management | virtual |
| pafw2 | tunnel | virtual |
| pafw2 | tunnel.1 | virtual |
| pafw2 | vlan | virtual |
| pafw2 | vlan.10 | virtual |

## VM interfaces (0)


## IP addresses (9)

| address | assigned to |
|---|---|
| 10.10.10.151/24 | dcim.interface pafw2 / management |
| 10.10.10.152/24 | dcim.interface pafw1 / management |
| 192.168.255.135/24 | dcim.interface pafw1 / ethernet1/5 |
| 198.51.100.1/32 | dcim.interface pafw1 / loopback.1 |
| 198.51.100.1/32 | dcim.interface pafw2 / loopback.1 |
| 198.51.100.17/28 | dcim.interface pafw1 / vlan.10 |
| 198.51.100.17/28 | dcim.interface pafw2 / vlan.10 |
| 198.51.100.33/28 | dcim.interface pafw1 / ethernet1/1.100 |
| 198.51.100.33/28 | dcim.interface pafw2 / ethernet1/1.100 |

## VLAN groups (2)

| name | scope type | scope |
|---|---|---|
| firewall-serial: 007954000918414 |  |  |
| firewall-serial: 007954000918418 |  |  |
