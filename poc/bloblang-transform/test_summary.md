# POC: a Bloblang transform step in the Diode reconciler

POC, not for merge. Three controller-integration policies are replaced by one Bloblang file that
the reconciler runs on every ingested entity:

| Policy today | Integration | Replaced by (in `transform.blobl`) |
|---|---|---|
| `SITE_FROM_HOSTNAME_REGEX` | nbl-paloalto-panorama | regex on the device name, rewrite every site reference, add the Site entity |
| `network_site_mapping` + `defaults.site` | nbl-cisco-meraki | lookup table + default, rewrite every site and `scope_site` |
| `NODE_OBJECT_TYPE` | nbl-kubernetes | Device → VirtualMachine, Interface → VMInterface, IP reassignment, VM roles, drop hardware |

| Field | Value |
|---|---|
| Mode | cassette playback, e2e harness (`run_e2e_tests.py`, driver `worker-cli`) |
| diode | branch `bloblang-transform-poc` (`14cc9cd`), from diode-pro's pinned diode-server `7dcd6ba` |
| diode-pro | branch `bloblang-transform-poc` (`59e7f79`), from `develop` `bcfcadb` |
| controller-integrations | `develop` `d1b29006`, unchanged |
| Run | 2026-12-17/18, local Docker stacks, one fresh stack per run |
| Result | Kubernetes: NetBox identical to VM mode (after one rediff). Panorama: identical to the regex policy plus one unused site. Meraki: mapping works; 4 devices merge in the default site. |

## How it works

- `RECONCILER_TRANSFORM_FILE` names the script. The reconciler compiles it at startup and fails to
  start on a compile error. Unset means no transform.
- The transform runs in `handleStreamMessage`, right after the ingest request is decoded from Redis
  and before the ingestion log is written. Dedup hash, matching, diff and deviations all see the
  transformed entity.
- Each entity goes to the script as protobuf JSON with proto field names (`{"device": {...}}`). The
  result is one entity, an array of entities, or `deleted()`. It is decoded back strictly: an
  unknown field keeps the original entity.
- `@producer_app_name` is the request's producer (here `worker-cli-<integration>`).
- A runtime error logs the request id and entity index, and keeps the entity unchanged.
- Engine: `github.com/redpanda-data/benthos/v4/public/bloblang` v4.83.0 (MIT core), via
  `service.Message.BloblangMutate` for metadata and mutation semantics.

Files:

- [`transform.blobl`](transform.blobl) — the script, all three examples.
- `diode-server/reconciler/transform.go` — the engine (≈100 lines).
- `diode-server/reconciler/transform_test.go` — engine tests.
- `diode-server/reconciler/transform_examples_test.go` — the three examples, through the whole file.
- diode-pro `server/go.mod` (replace) and `docker/docker-compose.yaml` (env + mount).

## The transformations

The whole user-visible surface is this one file, [`transform.blobl`](transform.blobl). Its blocks follow,
copied verbatim; the file holds them in the order Meraki, Panorama, Kubernetes, pipeline.

File header:

```coffee
# Diode reconciler transform: one Bloblang script for every ingested entity.
#
# The reconciler runs this script on each entity of each ingest request, right
# after reading the request from Redis and before the ingestion log is written.
# `this` is one entity as protobuf JSON with proto field names, wrapped by its
# type: {"device": {...}}, {"ip_address": {...}}, ... The result (root) is:
#   - an entity of any type: it replaces the input,
#   - an array of entities: they all replace the input,
#   - deleted(): the entity is dropped.
# @producer_app_name holds the producer app name of the request.
#
# Each block below replaces one controller-integration policy setting.
```

### Panorama — replaces `SITE_FROM_HOSTNAME_REGEX`

```coffee
# --- Palo Alto Panorama: SITE_FROM_HOSTNAME_REGEX ----------------------------
#
# A firewall whose hostname matches lands in the site named by the `site`
# group, on the device itself and on every reference to it (interfaces, IP
# addresses, ...). A device that does not match keeps the integration's
# default site. The policy can only use the group as-is; here one more method
# call could reshape it, for example ("Site-" + $site).

map panorama_site {
  let site = if this.type() == "object" && this.name.type() == "string" && this.site.type() == "object" {
    this.name.re_find_object("^pafw(?P<site>[0-9]+)$").site
  } else { null }
  root = this
  root.site.name = if $site != null { $site }
}

# Walks every object of an entity and applies panorama_site to each of them.
map panorama_sites {
  root = match {
    this.type() == "object" => this.map_each(kv -> kv.value.apply("panorama_sites")).apply("panorama_site")
    this.type() == "array" => this.map_each(v -> v.apply("panorama_sites"))
    _ => this
  }
}

# The policy also builds the Site entity of each site a firewall lands in.
map with_panorama_site_entity {
  root = if this.device.site.name.type() == "string" && this.device.name.re_match("^pafw[0-9]+$") {
    [this, {"site": {"name": this.device.site.name, "status": "active", "tags": this.device.tags.or([])}}]
  } else {
    this
  }
}
```

### Meraki — replaces `network_site_mapping` + `defaults.site`

```coffee
# --- Cisco Meraki: network_site_mapping + defaults.site ---------------------
#
# Without the policy each Meraki network is a site of its own name. A mapped
# network lands in its mapped site, every other one in the default site,
# wherever a site appears: the Site entity, a device's site, a VLAN group's
# scope_site, ... Only Meraki's requests get the default: nothing in a bare
# site reference says which source it came from, so the producer app name
# scopes it.

map meraki_site_for_network {
  root = {
    "London": "EMEA",
    "San Francisco": "US-West",
    "San Francisco - Adaptive Policy": "US-West",
    "San Francisco - Outdoor": "US-West",
    "San Jose": "US-West",
    "New York": "US-East",
    "Chicago": "US-East",
    "Toronto": "US-East",
  }.get(this).or("Unmapped-Networks")
}

map meraki_site {
  let name = this.name.apply("meraki_site_for_network")
  root = this
  root.name = $name
  root.slug = $name.lowercase().re_replace_all("[^a-z0-9]+", "-").trim("-")
}

# Walks every object of an entity and renames each site it finds.
map meraki_sites {
  root = match {
    this.type() == "object" => this.map_each(kv -> if ["site", "scope_site"].contains(kv.key) && kv.value.name.type() == "string" {
      kv.value.apply("meraki_site")
    } else {
      kv.value.apply("meraki_sites")
    })
    this.type() == "array" => this.map_each(v -> v.apply("meraki_sites"))
    _ => this
  }
}
```

### Kubernetes — replaces `NODE_OBJECT_TYPE`

These are the helper maps. Which entity becomes which is decided by the first five cases of the
pipeline's `match`, below.

```coffee
# --- Kubernetes: NODE_OBJECT_TYPE ---------------------------------------------
#
# The integration runs in device mode; here its nodes become virtual machines.
# A node is a device of type "Kubernetes Node". The node, its interface and the
# IP address on it turn into their VM forms, node roles become VM roles, and
# the node manufacturer and device type are dropped.

# A node device, as a virtual machine: no device type, no site.
map k8s_vm {
  root = this.without("device_type", "site")
  root.role.vm_role = if this.role.vm_role != null { true }
}

# A node's interface, as a VM interface.
map k8s_vm_interface {
  root = this.without("device", "type").assign({"virtual_machine": this.device.apply("k8s_vm")})
}
```

### The pipeline — runs the three blocks on each entity

```coffee
# --- The pipeline ------------------------------------------------------------

let meraki = if @producer_app_name.or("").contains("cisco-meraki") { this.apply("meraki_sites") } else { this }
let e = $meraki.apply("panorama_sites")
let node = "Kubernetes Node"

root = match {
  $e.device.device_type.model == $node => {"virtual_machine": $e.device.apply("k8s_vm")}
  $e.interface.device.device_type.model == $node => {"vm_interface": $e.interface.apply("k8s_vm_interface")}
  $e.ip_address.assigned_object_interface.device.device_type.model == $node => {
    "ip_address": $e.ip_address.without("assigned_object_interface").assign({
      "assigned_object_vm_interface": $e.ip_address.assigned_object_interface.apply("k8s_vm_interface")
    })
  }
  $e.device_role.name.or("").has_prefix("Kubernetes ") => $e.assign({"device_role": {"vm_role": true}})
  $e.manufacturer.name == "Kubernetes" || $e.device_type.model == $node => deleted()
  _ => $e.apply("with_panorama_site_entity")
}
```

## Go tests

All tests drive the ingestion processor from outside: a compressed ingest request goes into a
miniredis stream; the test checks the entities that reach `BulkCreateIngestionLogs`.

```
$ cd diode-server && GOTOOLCHAIN=go1.26.10 go test ./...
ok (all packages)
$ go test ./reconciler/ -run 'TestTransform|TestPOC' -v
--- PASS: TestPOC_PanoramaSiteFromHostname (3 cases)
--- PASS: TestPOC_MerakiNetworkSiteMapping (4 cases)
--- PASS: TestPOC_KubernetesNodesAsVirtualMachines (5 cases)
--- PASS: TestTransform_ScriptRewritesEntityFields
--- PASS: TestTransform_UnconfiguredLeavesEntitiesUnchanged
--- PASS: TestTransform_ScriptThatDoesNotCompileFailsProcessorConstruction
--- PASS: TestTransform_DeletedRootDropsTheEntity
--- PASS: TestTransform_ArrayRootFansOutIntoSeveralEntities
--- PASS: TestTransform_ScriptCanChangeTheEntityType
--- PASS: TestTransform_ProducerAppNameIsReadableAsMetadata
--- PASS: TestTransform_RuntimeErrorKeepsTheOriginalEntity
--- PASS: TestTransform_OutputWithUnknownFieldKeepsTheOriginalEntity
```

diode-pro builds and `go test -short ./...` passes against the replaced diode-server.
`golangci-lint` (repo config) reports nothing in the changed files.

Kubernetes expected values come from nbl-kubernetes' goldens for one kind capture
(`output_golden_live_capture_kind.yaml` in, `output_golden_vm_mode.yaml` out).

Bite checks (break one thing, see the right test fail, restore):

| Break | Fails |
|---|---|
| Panorama regex `^pafw` → `^pafwX` | 2 Panorama cases |
| Meraki `"London": "EMEA"` → `"EMEA-X"` | the mapped-device case |
| delete the Kubernetes `vm_role` line | the node → VM case |
| engine decodes with `DiscardUnknown: true` | the unknown-field case |

## End-to-end runs

Each run: fresh stack from the two local worktrees (`--local-diode`, `--local-diode-pro`), bootstrap,
cassette data run, apply all deviations through the UI, then API listings and screenshots on the
kept stack, then teardown. The harness checks NetBox's object counts against **the integration's own
output**. With the transform on, NetBox holds the *transformed* objects, so that check reports a
difference by design in runs 2, 4 and 5; each is explained below.

### Run 1 — Panorama baseline: `SITE_FROM_HOSTNAME_REGEX='^pafw(?P<site>\d+)$'`, no transform

Harness: PASS. 72 data-run deviations applied, none failed. Listing: [run1](evidence/run1-panorama-baseline.md).

| Sites | Devices |
|---|---|
| `1`, `2` (status active, Panorama tags) | `pafw1` in `1`, `pafw2` in `2` |

![sites](./evidence/screenshots/run1-panorama-baseline-sites.png)
![devices](./evidence/screenshots/run1-panorama-baseline-devices.png)
![deviations](./evidence/screenshots/run1-panorama-baseline-deviations.png)

### Run 2 — Panorama transformed: no regex, `RECONCILER_TRANSFORM_FILE=/etc/diode/transform.blobl`

Harness: count check fails on `site: expected 1, found 3`; everything else matches, 73 deviations
applied, none failed, no transform errors in the reconciler log. Listing: [run2](evidence/run2-panorama-transformed.md).

What the integration sent (from the harness's `data_run_entities.yaml`): every one of 67 site
references names the default site `Panorama`, at six nesting paths:

```
 2 device.site                                          Panorama
 2 device.primary_ip4.assigned_object_interface.device.site Panorama
30 interface.device.site                                Panorama
10 interface.parent.device.site                         Panorama
 9 ip_address.assigned_object_interface.device.site     Panorama
14 mac_address.assigned_object_interface.device.site    Panorama
```

The recursive `panorama_sites` map rewrote all of them. Run 1 vs run 2 listings, full diff:

```diff
-## Sites (2)
+## Sites (3)
+| Panorama | panorama | active | discovered, paloalto, panorama, panorama-Panorama |
```

Devices, device types, roles, manufacturers, interfaces, IPs and VLAN groups are identical (the
listed types; MACs, VLANs and VRFs have the same harness counts). The only difference is the
default site `Panorama`, now empty (see Findings).

![sites](./evidence/screenshots/run2-panorama-transformed-sites.png)
![devices](./evidence/screenshots/run2-panorama-transformed-devices.png)
![deviations](./evidence/screenshots/run2-panorama-transformed-deviations.png)

### Run 3 — Kubernetes baseline: `NODE_OBJECT_TYPE=virtual_machine`, no transform

The cassette fixture pins `NODE_OBJECT_TYPE: "device"` and fixture values beat the shell, so the
fixture was set to `virtual_machine` for this run only and reverted after it (never committed).

Harness: PASS. 18 data-run deviations applied. Listing: [run3](evidence/run3-k8s-baseline.md).
3 VMs in cluster `nbl-k8s-probe`, roles with `vm_role=True`, 3 VM interfaces, the node IPs on them;
no devices, device types, manufacturers or sites.

![vms](./evidence/screenshots/run3-k8s-baseline-vms.png)
![ips](./evidence/screenshots/run3-k8s-baseline-ips.png)
![devices](./evidence/screenshots/run3-k8s-baseline-devices.png)
![deviations](./evidence/screenshots/run3-k8s-baseline-deviations.png)

### Run 4 — Kubernetes transformed: `NODE_OBJECT_TYPE=device` (fixture as committed), transform on

What the integration sent for one node (abridged; tags left out):

```json
{"device": {"name": "nbl-k8s-probe-worker2", "status": "active",
  "cluster": {"name": "nbl-k8s-probe", ...},
  "device_type": {"model": "Kubernetes Node", "manufacturer": {"name": "Kubernetes"}},
  "role": {"name": "Kubernetes Node", "vm_role": false},
  "site": {"name": "Kubernetes Lab"},
  "custom_fields": {"nbl_matching_id": {"text": "f7e0e23f-..."}, ...}}}
{"ip_address": {"address": "172.18.0.2/32", "assigned_object_interface": {"name": "kubernetes", "type": "virtual",
  "device": {"name": "nbl-k8s-probe-worker2", "site": {"name": "Kubernetes Lab"},
    "device_type": {"model": "Kubernetes Node", ...}, "role": {...}, "custom_fields": {...}}}}}
```

1. **Bootstrap.** The harness stopped after the bootstrap phase: `device_type: expected 1, found 0`
   and `manufacturer: expected 1, found 0`. The script drops the `Kubernetes` manufacturer and the
   `Kubernetes Node` device type by design. To go on, the data phase and the deviation apply ran on
   the kept stack through the harness's own `run_data_phase` and `apply_deviations_flow`
   (skill's hybrid workflow; harness code unchanged).
2. **Data run.** 18 deviations: 12 applied, **6 failed** — the 3 VM interfaces and 3 IPs. NetBox:
   `{"virtualization.virtualmachine": {"cluster": ["A virtual machine must be assigned to a site
   and/or cluster."]}}`. These deviations were planned at ingest, before the VMs existed, so their
   plan creates the nested VM. The nested reference has no cluster: a device reference carries none
   (see Findings).

   ![failed before rediff](./evidence/screenshots/run4-k8s-transformed-failed-deviations-before-rediff.png)

3. **Rediff + apply.** After a rediff of the 6, with the VMs now in NetBox, the nested VM matches
   on its unique `nbl_matching_id` custom field. All 6 applied.

Run 3 vs run 4 listings: **identical** (sites, devices, VMs, clusters, roles, manufacturers, device
types, interfaces, VM interfaces, IPs). Listing: [run4](evidence/run4-k8s-transformed.md). The
deviations page shows `VM Interface kubernetes discovered` / `Discovered new VM interface` from
source `worker-cli-nbl-kubernetes`, which sent Interfaces.

![vms](./evidence/screenshots/run4-k8s-transformed-vms.png)
![ips](./evidence/screenshots/run4-k8s-transformed-ips.png)
![devices](./evidence/screenshots/run4-k8s-transformed-devices.png)
![deviations](./evidence/screenshots/run4-k8s-transformed-deviations.png)

### Run 5 — Meraki transformed: no `network_site_mapping` / `defaults.site`, transform on

The harness cannot pass Meraki's policy scope keys, so there is no baseline run. The policy's
behaviour comes from Meraki's own INT-108 test (`output_site_mapping_integration.yaml`: networks
A and B → `Site-1`, slug `site-1`; unmapped C → default `Site-2`). The Go test checks the same renaming (name and slug, on the Site
entity, device sites and VLAN group scope sites) with this run's table.

Script table: London → EMEA; San Francisco (3 networks), San Jose → US-West; New York, Chicago,
Toronto → US-East; every other Meraki network → `Unmapped-Networks`.

Harness: 2,733 data-run deviations applied, none failed, no transform errors. Count check then
fails, by design for sites and not by design for the rest:

| Type | Integration sent | NetBox | Why |
|---|---|---|---|
| site | 30 | 4 | 30 networks → EMEA, US-East, US-West, Unmapped-Networks (intended) |
| device | 105 | 101 | 4 devices merged (below) |
| interface | 2077 | 1985 | interfaces of the merged devices |
| ip_address | 190 | 183 | same |
| wireless_lan | 39 | 38 | same kind of merge |

The 4 merged devices: Austin and Sao Paulo, both unmapped, have devices whose names differ only
in case. In the one default site, NetBox's case-insensitive (name, site) identity makes each pair
one device:

```
access-1 → Access-1 (Austin, Q3EB-UZMD-87TE)  +  ACCESS-1 (Sao Paulo, Q5KA-2CR5-CZRE)
access-2 → Access-2 (Austin, Q3ED-ZVY6-J83A)  +  ACCESS-2 (Sao Paulo, Q5KA-P84L-TGNZ)
leaf-1   → Leaf-1   (Austin, Q5JC-Y84S-RAG2)  +  LEAF-1   (Sao Paulo, Q5TA-BG36-5WDW)
leaf-2   → Leaf-2   (Austin, Q5JC-RTJN-G2JA)  +  LEAF-2   (Sao Paulo, Q5TA-NG8J-QZHV)
```

NetBox keeps `Access-1` with the Austin serial; the Sao Paulo serials are not in NetBox. Listing:
[run5](evidence/run5-meraki-transformed.md).

![sites](./evidence/screenshots/run5-meraki-transformed-sites.png)
![devices in US-West](./evidence/screenshots/run5-meraki-transformed-devices-us-west.png)
![access-1](./evidence/screenshots/run5-meraki-transformed-device-access-1.png)
![active deviations](./evidence/screenshots/run5-meraki-transformed-active-deviations.png)

## More use cases: one script per scenario

Three more scripts, one per user scenario, under [`scenarios/`](scenarios/). The Go tests in
`diode-server/reconciler/scenario_examples_test.go` run each through the ingestion processor. The
stack mounts this whole folder at `/etc/diode/transform/`, so `RECONCILER_TRANSFORM_FILE` picks the
script.

| Script | Replaces | e2e result (baseline run vs transformed run) |
|---|---|---|
| [`panorama-matching-id.blobl`](scenarios/panorama-matching-id.blobl) | deleting duplicates and writing `nbl_matching_id` onto existing devices with an API script (INT-710) | devices first made by NetBox Discovery: 4 devices (duplicates) vs 2, tenant kept, interfaces on the originals |
| [`mist-store-site-names.blobl`](scenarios/mist-store-site-names.blobl) | a script that writes Mist site ids into sites another system created | sites created through the SDK with other names: Mist's copies vs none, Mist devices on the existing sites |
| [`catalyst-center-area-path.blobl`](scenarios/catalyst-center-area-path.blobl) | `CCC_SITE_NAME_FROM_AREA_PATH` (INT-675) | policy on vs policy off + script: NetBox identical, 3,269 listed rows |

```
$ go test ./reconciler/ -run 'TestPOC_(PanoramaMatching|MistStore|CatalystCenter)' -v
--- PASS: TestPOC_PanoramaMatchingIDFromDiscovery (3 cases)
--- PASS: TestPOC_MistStoreSitesToInventoryNames (5 cases)
--- PASS: TestPOC_CatalystCenterAreaPathSiteNames (3 cases)
```

Bite checks: unscoping the Panorama rule fails "a Palo Alto device from another source is left
alone"; a default country of `uk` fails two store-site cases; removing BLN7 from the Catalyst Center
ID table fails the site-reference case.

Findings added by these runs: bare references carry no area path (Catalyst Center needs a site-ID
table, like the Kubernetes cluster gap); names built from a site name outside a site reference
(`0001 WLANs`, `mist-site-0001`) keep the old name; and on a name match Diode writes the source's
`nbl_matching_id` onto the existing object, so later runs match by id. Evidence and customer context
for these runs are kept outside this repository.

## Findings

1. **It works at the pipeline level.** One file, no integration change: Kubernetes device mode +
   script gives the same NetBox objects as VM mode; Panorama without the regex + script gives the
   same devices, interfaces, IPs and sites as the regex policy.
2. **References carry less than entities.** A per-entity transform sees only what a reference
   holds. Kubernetes device references have no cluster, so the rewritten VM references have none;
   their deviations failed until the VMs existed (run 4). Fixes to weigh: references that carry
   identity-relevant fields (cluster), a planner that orders creates parent-first, or a transform
   that sees the whole request.
3. **The harness's count oracle is pre-transform.** It reads the integration's output, so every
   transform that adds, drops or merges objects fails the check (runs 2, 4, 5). A transform-aware
   e2e needs counts taken after the transform (for example from the ingestion logs).
4. **Orphans.** The integration still emits its default Site (`Panorama`). The script cannot tell
   it will end up empty, so NetBox keeps an unused site. The policy never builds it.
5. **Merging sites merges what they hold.** Many networks into one site collides same-name devices
   (case-insensitive) and silently merges them (run 5). The policy's `defaults.site` would put the
   same networks in one site; whether it guards names was not checked. Either way a default that
   merges sites needs a collision rule.
6. **Cross-entity aggregation is out of reach.** The policy builds one Site per mapped site with
   all its networks in `meraki_networks` and the first network's tags. The script renames each
   network's Site entity; Diode then union-merges tags (run 5: `Unmapped-Networks` holds every
   network's tags), and one network's `meraki_networks` value replaces the others (which one was
   not checked).
7. **Defaults need the source.** A bare site reference does not say which integration sent it, so
   the Meraki default is scoped by `@producer_app_name`. Panorama and Kubernetes rules need no
   metadata: entity content is enough.
8. **Rules that leave other entities alone are easy to keep that way.** All three rule sets share
   one file; the Go tests run each example through the whole file, including entities of other
   sources that must stay unchanged.
9. **Toolchain.** benthos ≥ v4.84 needs Go 1.27; the Docker builders are on Go 1.26, so the POC
   pins v4.83.0.

## Reproduce

```bash
# task layout: diode and diode-pro worktrees side by side (diode-pro's go.mod replace and compose mount use ../../diode)
cd controller-integrations/e2e_tests
SITE_FROM_HOSTNAME_REGEX='^pafw(?P<site>\d+)$' poetry run python run_e2e_tests.py \
  --integration nbl-paloalto-panorama --local-diode <diode> --local-diode-pro <diode-pro> --keep-on-exit
RECONCILER_TRANSFORM_FILE=/etc/diode/transform/transform.blobl poetry run python run_e2e_tests.py \
  --integration nbl-paloalto-panorama --local-diode <diode> --local-diode-pro <diode-pro> --keep-on-exit
# same for nbl-kubernetes and nbl-cisco-meraki
```
