# Run 5 — Meraki transformed (no network_site_mapping / defaults.site, Bloblang transform)

NetBox: http://127.0.0.1:32782/netbox

## Sites (4)

| name | slug | status | tags |
|---|---|---|---|
| EMEA | emea | active | Branch, SFO, ThousandEyes, cisco, discovered, meraki, meraki-537758 |
| US-East | us-east | active | Branch, PowerSaving, Retail, SFO, cisco, discovered, meraki, meraki-537758 |
| US-West | us-west | active | Campus, Catalyst, SFO, SJC-DC, cisco, discovered, meraki, meraki-537758 |
| Unmapped-Networks | unmapped-networks | active | AWS, AssuranceDemo, Branch, Catalyst, CloudFabric, CloudInfra, Datacenter, EVPN, Hybrid, IPv6, Interconnects, MultiWAN, RTP-DC, Retail, SFO, SIGipsec, SJC-DC, SecureConnect, Splunk, Teleworker, ThousandEyes, WLC, cisco, discovered, meraki, meraki-537758 |

## Devices (101)

| name | site | device type | role | cluster |
|---|---|---|---|---|
| ACCESS-1-AP-1 | Unmapped-Networks | CW9162I | Wireless AP |  |
| ACCESS-1-AP-2 | Unmapped-Networks | CW9162I | Wireless AP |  |
| ACCESS-2-AP-1 | Unmapped-Networks | CW9162I | Wireless AP |  |
| ACCESS-2-AP-2 | Unmapped-Networks | CW9162I | Wireless AP |  |
| AWS-vMX-XL | Unmapped-Networks | VMX-XL | Firewall |  |
| Access-1 | Unmapped-Networks | MS390-24P | Switch |  |
| Access-2 | Unmapped-Networks | MS390-24UX | Switch |  |
| Allen-SDWAN-Interconnect-MX85 | Unmapped-Networks | MX85 | Firewall |  |
| Assurance AP | Unmapped-Networks | MR36 | Wireless AP |  |
| Assurance C8121-G2-MX | Unmapped-Networks | C8121-G2 | Firewall |  |
| Assurance Switch | Unmapped-Networks | MS130-8P | Switch |  |
| BORDER-SPINE-1 | Unmapped-Networks | C9500-16X | Switch |  |
| BORDER-SPINE-2 | Unmapped-Networks | C9500-16X | Switch |  |
| BRANCH-CHI-MDF1.1-MX68CW | US-East | MX68CW-NA | Firewall |  |
| BRANCH-DALLAS-MX84 | Unmapped-Networks | MX84 | Firewall |  |
| BRANCH-LON-1.14-MR44 | EMEA | MR44 | Wireless AP |  |
| BRANCH-LON-1.15-MR46 | EMEA | MR46 | Wireless AP |  |
| BRANCH-LON-1.16-MR36H | EMEA | MR36H | Wireless AP |  |
| BRANCH-LON-1.17-CW9176D1 | EMEA | CW9176D1 | Wireless AP |  |
| BRANCH-LON-1.18-CW9172I | EMEA | CW9172I | Wireless AP |  |
| BRANCH-LON-1.19-CW9178I | EMEA | CW9178I | Wireless AP |  |
| BRANCH-LON-MDF1.1-C9200L-24P-4X | EMEA | C9200L-24P-4X | Switch |  |
| BRANCH-LON-MDF1.1-MX105 | EMEA | MX105 | Firewall |  |
| BRANCH-LON-MDF1.3-C9300-24T | EMEA | C9300-24T | Switch |  |
| BRANCH-SJC-MDF1.1-Z4C | Unmapped-Networks | Z4C | Firewall |  |
| Border-Spine | Unmapped-Networks | C9300X-12Y | Switch |  |
| C8455-G2-MX | Unmapped-Networks | C8455-G2 | Firewall |  |
| C9350-48HX | Unmapped-Networks | C9350-48HX | Switch |  |
| CAMPUS-AUS-MDF1.1-MX105 | Unmapped-Networks | MX105 | Firewall |  |
| CAMPUS-SFO-3.14-MR28 | US-West | MR28 | Wireless AP |  |
| CAMPUS-SFO-3.6-CW9166D1 | US-West | CW9166D1 | Wireless AP |  |
| CAMPUS-SFO-7.1-CW9178I | US-West | CW9178I | Wireless AP |  |
| CAMPUS-SFO-7.2-CW9176D1 | US-West | CW9176D1 | Wireless AP |  |
| CAMPUS-SFO-7.3-CW9176I | US-West | CW9176I | Wireless AP |  |
| CAMPUS-SFO-7.5-CW9172H | US-West | CW9172H | Wireless AP |  |
| CAMPUS-SFO-7.6-CW9179F | US-West | CW9179F | Wireless AP |  |
| CAMPUS-SFO-7.7-CW9179F | US-West | CW9179F | Wireless AP |  |
| CAMPUS-SFO-ADP-IDF1.1-CW9172I | US-West | CW9172I | Wireless AP |  |
| CAMPUS-SFO-ADP-IDF1.2-CW9172I | US-West | CW9172I | Wireless AP |  |
| CAMPUS-SFO-ADP-IDF4.1-MR36 | US-West | MR36 | Wireless AP |  |
| CAMPUS-SFO-IDF1.1.2-C9300-24 | US-West | C9300-24T | Switch |  |
| CAMPUS-SFO-IDF1.1.3-C9300-24 | US-West | C9300-24T | Switch |  |
| CAMPUS-SFO-IDF1.1.4-MS225-24P | US-West | MS225-24P | Switch |  |
| CAMPUS-SFO-IDF2.1.1-C9200L-24P-4G | US-West | C9200L-24P-4G | Switch |  |
| CAMPUS-SFO-IDF3.1.1-C9300-24UX | US-West | C9300-24UX | Switch |  |
| CAMPUS-SFO-IDF3.1.2-C9300-24P | US-West | C9300-24P | Switch |  |
| CAMPUS-SFO-IDF4.1.1-C9200-24P | US-West | C9200-24P | Switch |  |
| CAMPUS-SFO-IDF4.1.1-MS150-24P-SW1 | US-West | MS150-24P-4X | Switch |  |
| CAMPUS-SFO-IDF4.1.1-MS150-24P-SW2 | US-West | MS150-24P-4X | Switch |  |
| CAMPUS-SFO-IDF4.1.2-C9200-48P | US-West | C9200-48P | Switch |  |
| CAMPUS-SFO-IDF4.1.2-MS150-24MP | US-West | MS150-24MP-4X | Switch |  |
| CAMPUS-SFO-IDF4.1.3-C9200-24P | US-West | C9200-24P | Switch |  |
| CAMPUS-SFO-IDF4.1.4-C9300X-24HX | US-West | C9300X-24HX | Switch |  |
| CAMPUS-SFO-IDF5.1.1-MS150-48LP | US-West | MS150-48LP-4X | Switch |  |
| CAMPUS-SFO-MDF1.1-C9300X-12Y-CORE1 | US-West | C9300X-12Y | Switch |  |
| CAMPUS-SFO-MDF1.1-C9300X-12Y-CORE2 | US-West | C9300X-12Y | Switch |  |
| CAMPUS-SFO-MDF1.1-MX250-Primary | US-West | MX250 | Firewall |  |
| CAMPUS-SFO-MDF1.1-MX250-WarmSpare | US-West | MX250 | Firewall |  |
| CAMPUS-SFO-MDF1.2-MX85-ADP | US-West | MX85 | Firewall |  |
| DATACENTER-CA-vMX-M | Unmapped-Networks | VMX-M | Firewall |  |
| DC-NA-MDF1.1-IOT-GW-MR33 | Unmapped-Networks | MR33 | Wireless AP |  |
| DC-NA-R1-CORE-MS350-24 | Unmapped-Networks | MS350-24 | Switch |  |
| DC-NA-R1-MX100-P | Unmapped-Networks | MX100 | Firewall |  |
| DC-NA-R1-MX100-WS | Unmapped-Networks | MX100 | Firewall |  |
| DC-NA-R1.2-MS225-24P | Unmapped-Networks | MS225-24P | Switch |  |
| DC-NA-VPNC-R1-MX85 | Unmapped-Networks | MX85 | Firewall |  |
| DC-SA-R1-MX95 | Unmapped-Networks | MX95 | Firewall |  |
| DCSA-1.1-CW9162I | Unmapped-Networks | CW9162I-B | Wireless AP |  |
| DCSA-1.2-CW9162I | Unmapped-Networks | CW9162I-B | Wireless AP |  |
| DCSA-1.3-CW9162I | Unmapped-Networks | CW9162I-MR | Wireless AP |  |
| IE-9320-16P8U4X | US-West | IE-9320-16P8U4X | Switch |  |
| IE3500-8P3S | US-West | IE-3500-8P3S | Switch |  |
| John Smith Z4 | Unmapped-Networks | Z4 | Firewall |  |
| LP-DCSA-C9200-48P | Unmapped-Networks | C9200-48P | Switch |  |
| LP-DCSA-C9300-24P | Unmapped-Networks | C9300-24P | Switch |  |
| LP-DCSA-C9300-24U-Migrated | Unmapped-Networks | C9300-24U | Switch |  |
| Leaf-1 | Unmapped-Networks | C9300X-12Y | Switch |  |
| Leaf-2 | Unmapped-Networks | C9300X-12Y | Switch |  |
| MX68 | US-West | MX68 | Firewall |  |
| Maribel Perry Z4 | Unmapped-Networks | Z4 | Firewall |  |
| Outdoor CW9163E | US-West | CW9163E | Wireless AP |  |
| Q5FL-RJ6N-K9T9 | US-East | C9200L-24P-4G | Switch |  |
| Q5UL-2HAR-7FDF | US-East | C9200L-24P-4G | Switch |  |
| RETAIL-NY-MDF1.1-C8111-G2-MX | US-East | C8111-G2 | Firewall |  |
| RETAIL-NY-MDF1.1-MS225-48LP | US-East | MS225-48LP | Switch |  |
| RETAIL-SYD-1.1-MS130R-8P | Unmapped-Networks | MS130R-8P | Switch |  |
| RETAIL-SYD-MDF1.1-MX75 | Unmapped-Networks | MX75 | Firewall |  |
| RETAIL-TOR-MDF1.1-MS130-12X | US-East | MS130-12X | Switch |  |
| RETAIL-TOR-MDF1.1-MX67C | US-East | MX67C-NA | Firewall |  |
| SC Branch-Seattle-MX85 | Unmapped-Networks | MX85 | Firewall |  |
| SC LA | Unmapped-Networks | CPSC-HUB | Firewall |  |
| SC Palo Alto | Unmapped-Networks | CPSC-HUB | Firewall |  |
| SJC-C9200L-1 | US-West | C9200L-24P-4G | Switch |  |
| SJC-C9200L-2 | US-West | C9200L-24PXG-4X | Switch |  |
| SJC-C9500-1 | US-West | C9500-48Y4C | Switch |  |
| SJC-C9500-2 | US-West | C9500-48Y4C | Switch |  |
| SJC-MS390-1 | US-West | MS390-24P | Switch |  |
| SJC-MS390-2 | US-West | MS390-24P | Switch |  |
| SJC-MX85 | US-West | MX85 | Firewall |  |
| SYD-MR78 | Unmapped-Networks | MR78 | Wireless AP |  |
| Yolanda Delceambre Z4 | Unmapped-Networks | Z4 | Firewall |  |

## Virtual machines (0)


## Clusters (0)


## Device roles (3)

| name | vm_role |
|---|---|
| Firewall | True |
| Switch | True |
| Wireless AP | True |

## Manufacturers (1)

| name |
|---|
| Cisco |

## Device types (63)

| model | manufacturer |
|---|---|
| C8111-G2 | Cisco |
| C8121-G2 | Cisco |
| C8455-G2 | Cisco |
| C9200-24P | Cisco |
| C9200-48P | Cisco |
| C9200L-24P-4G | Cisco |
| C9200L-24P-4X | Cisco |
| C9200L-24PXG-4X | Cisco |
| C9300-24P | Cisco |
| C9300-24T | Cisco |
| C9300-24U | Cisco |
| C9300-24UX | Cisco |
| C9300X-12Y | Cisco |
| C9300X-24HX | Cisco |
| C9350-48HX | Cisco |
| C9500-16X | Cisco |
| C9500-48Y4C | Cisco |
| CPSC-HUB | Cisco |
| CW9162I | Cisco |
| CW9162I-B | Cisco |
| CW9162I-MR | Cisco |
| CW9163E | Cisco |
| CW9166D1 | Cisco |
| CW9172H | Cisco |
| CW9172I | Cisco |
| CW9176D1 | Cisco |
| CW9176I | Cisco |
| CW9178I | Cisco |
| CW9179F | Cisco |
| IE-3500-8P3S | Cisco |
| IE-9320-16P8U4X | Cisco |
| MR28 | Cisco |
| MR33 | Cisco |
| MR36 | Cisco |
| MR36H | Cisco |
| MR44 | Cisco |
| MR46 | Cisco |
| MR78 | Cisco |
| MS130-12X | Cisco |
| MS130-8P | Cisco |
| MS130R-8P | Cisco |
| MS150-24MP-4X | Cisco |
| MS150-24P-4X | Cisco |
| MS150-48LP-4X | Cisco |
| MS225-24P | Cisco |
| MS225-48LP | Cisco |
| MS350-24 | Cisco |
| MS390-24P | Cisco |
| MS390-24UX | Cisco |
| MX100 | Cisco |
| MX105 | Cisco |
| MX250 | Cisco |
| MX67C-NA | Cisco |
| MX68 | Cisco |
| MX68CW-NA | Cisco |
| MX75 | Cisco |
| MX84 | Cisco |
| MX85 | Cisco |
| MX95 | Cisco |
| VMX-M | Cisco |
| VMX-XL | Cisco |
| Z4 | Cisco |
| Z4C | Cisco |

## Interfaces (1985)

(rows omitted: see the count)

## VM interfaces (0)

(rows omitted: see the count)

## IP addresses (183)

(rows omitted: see the count)

## VLAN groups (30)

| name | scope type | scope |
|---|---|---|
| Assurance VLANs | dcim.site | Unmapped-Networks |
| Austin VLANs | dcim.site | Unmapped-Networks |
| Chicago VLANs | dcim.site | US-East |
| Cloud Monitored Wireless VLANs | dcim.site | Unmapped-Networks |
| Dallas VLANs | dcim.site | Unmapped-Networks |
| Datacenter-AWS-vMX-XL VLANs | dcim.site | Unmapped-Networks |
| Datacenter-Allen VLANs | dcim.site | Unmapped-Networks |
| Datacenter-CA VLANs | dcim.site | Unmapped-Networks |
| Datacenter-NA VLANs | dcim.site | Unmapped-Networks |
| Datacenter-NA-Concentrator VLANs | dcim.site | Unmapped-Networks |
| Datacenter-SFO-Concentrator VLANs | dcim.site | Unmapped-Networks |
| London VLANs | dcim.site | EMEA |
| Multi-Sensor Camera VLANs | dcim.site | Unmapped-Networks |
| New York VLANs | dcim.site | US-East |
| SC Branch-Seattle VLANs | dcim.site | Unmapped-Networks |
| San Francisco - Adaptive Policy VLANs | dcim.site | US-West |
| San Francisco - Outdoor VLANs | dcim.site | US-West |
| San Francisco VLANs | dcim.site | US-West |
| San Jose VLANs | dcim.site | US-West |
| Santa Cruz VLANs | dcim.site | Unmapped-Networks |
| Sao Paulo VLANs | dcim.site | Unmapped-Networks |
| Secure Connect VLANs | dcim.site | Unmapped-Networks |
| Secure Connect-Los Angeles VLANs | dcim.site | Unmapped-Networks |
| Secure Connect-Palo Alto VLANs | dcim.site | Unmapped-Networks |
| Sydney VLANs | dcim.site | Unmapped-Networks |
| Teleworker John Smith VLANs | dcim.site | Unmapped-Networks |
| Teleworker Maribel Perry VLANs | dcim.site | Unmapped-Networks |
| Teleworker SJ VLANs | dcim.site | Unmapped-Networks |
| Teleworker Yolanda Delcambre VLANs | dcim.site | Unmapped-Networks |
| Toronto VLANs | dcim.site | US-East |
