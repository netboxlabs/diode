package reconciler_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
)

// The POC script: one file holding every example rule. Each example below
// runs its entities through the whole file, so the rules also prove they
// leave each other's entities alone.
const pocScript = "../../poc/bloblang-transform/transform.blobl"

func pocScriptSource(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(pocScript)
	require.NoError(t, err)
	return string(src)
}

// entities decodes protobuf-JSON entities, the form the script reads and
// writes.
func entities(t *testing.T, jsons ...string) []*diodepb.Entity {
	t.Helper()
	out := make([]*diodepb.Entity, len(jsons))
	for i, j := range jsons {
		out[i] = &diodepb.Entity{}
		require.NoError(t, protojson.Unmarshal([]byte(j), out[i]), j)
	}
	return out
}

type exampleCase struct {
	name     string
	producer string
	in       []string
	want     []string
}

func runExamples(t *testing.T, cases []exampleCase) {
	t.Helper()
	runScriptExamples(t, pocScriptSource(t), cases)
}

// runScriptExamples runs each case's entities through script.
func runScriptExamples(t *testing.T, script string, cases []exampleCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ingestThrough(t, script, request(tc.producer, entities(t, tc.in...)...))

			requireEntities(t, entities(t, tc.want...), got)
		})
	}
}

// Panorama's SITE_FROM_HOSTNAME_REGEX with ^pafw(?P<site>\d+)$: the
// integration runs without it, so every firewall arrives in the default site
// (the Panorama's own name). The script moves a matching firewall into the
// site its hostname names, on the device and on every reference to it, and
// adds the Site entity the policy would have built (status active, the
// device's tags). A device that does not match keeps the default site, as
// with the policy.
func TestPOC_PanoramaSiteFromHostname(t *testing.T) {
	const producer = "worker-cli-nbl-paloalto-panorama"
	runExamples(t, []exampleCase{
		{
			name:     "matching firewall moves to its hostname's site, with a Site entity",
			producer: producer,
			in: []string{`{"device": {"name": "pafw1", "serial": "007951000123", "status": "active",
				"site": {"name": "Panorama", "status": "active", "tags": [{"name": "panorama"}]},
				"device_type": {"model": "PA-VM", "manufacturer": {"name": "Palo Alto Networks"}},
				"role": {"name": "Firewall"}, "tags": [{"name": "panorama"}]}}`},
			want: []string{
				`{"device": {"name": "pafw1", "serial": "007951000123", "status": "active",
				"site": {"name": "1", "status": "active", "tags": [{"name": "panorama"}]},
				"device_type": {"model": "PA-VM", "manufacturer": {"name": "Palo Alto Networks"}},
				"role": {"name": "Firewall"}, "tags": [{"name": "panorama"}]}}`,
				`{"site": {"name": "1", "status": "active", "tags": [{"name": "panorama"}]}}`,
			},
		},
		{
			name:     "an IP address's interface's device moves too",
			producer: producer,
			in: []string{`{"ip_address": {"address": "10.0.0.1/24", "assigned_object_interface": {
				"name": "ethernet1/1", "type": "1000base-t",
				"device": {"name": "pafw2", "serial": "007951000456", "site": {"name": "Panorama"},
					"device_type": {"model": "PA-VM", "manufacturer": {"name": "Palo Alto Networks"}},
					"role": {"name": "Firewall"}}}}}`},
			want: []string{`{"ip_address": {"address": "10.0.0.1/24", "assigned_object_interface": {
				"name": "ethernet1/1", "type": "1000base-t",
				"device": {"name": "pafw2", "serial": "007951000456", "site": {"name": "2"},
					"device_type": {"model": "PA-VM", "manufacturer": {"name": "Palo Alto Networks"}},
					"role": {"name": "Firewall"}}}}}`},
		},
		{
			name:     "a device that does not match keeps the default site",
			producer: producer,
			in: []string{`{"device": {"name": "Panorama", "site": {"name": "Panorama"},
				"device_type": {"model": "Panorama", "manufacturer": {"name": "Palo Alto Networks"}}}}`},
			want: []string{`{"device": {"name": "Panorama", "site": {"name": "Panorama"},
				"device_type": {"model": "Panorama", "manufacturer": {"name": "Palo Alto Networks"}}}}`},
		},
	})
}

// Meraki's network_site_mapping plus defaults.site: the integration runs
// without them, so every network arrives as a site of its own name. The script
// renames a mapped network's site, and every other Meraki network's site to the
// default, wherever a site appears: the Site entity, a device's site, a VLAN
// group's scope_site. The slug follows the name, as the policy's does
// (INT-108 golden: "Site-1" / "site-1"). Only Meraki's requests get the
// default: a site from another producer keeps its name.
func TestPOC_MerakiNetworkSiteMapping(t *testing.T) {
	const producer = "worker-cli-nbl-cisco-meraki"
	runExamples(t, []exampleCase{
		{
			name:     "a mapped network's device lands in the mapped site",
			producer: producer,
			in: []string{`{"device": {"name": "LON-MX01", "serial": "Q2XX-0001",
				"site": {"name": "London", "slug": "london"},
				"device_type": {"model": "MX68", "manufacturer": {"name": "Cisco"}}}}`},
			want: []string{`{"device": {"name": "LON-MX01", "serial": "Q2XX-0001",
				"site": {"name": "EMEA", "slug": "emea"},
				"device_type": {"model": "MX68", "manufacturer": {"name": "Cisco"}}}}`},
		},
		{
			name:     "an unmapped network's Site entity becomes the default site",
			producer: producer,
			in: []string{`{"site": {"name": "Sydney", "slug": "sydney",
				"tags": [{"name": "meraki"}], "custom_fields": {"meraki_networks": {"json": "[{\"id\": \"L_1\", \"name\": \"Sydney\"}]"}}}}`},
			want: []string{`{"site": {"name": "Unmapped-Networks", "slug": "unmapped-networks",
				"tags": [{"name": "meraki"}], "custom_fields": {"meraki_networks": {"json": "[{\"id\": \"L_1\", \"name\": \"Sydney\"}]"}}}}`},
		},
		{
			name:     "a VLAN group's scope site and an IP's interface's device follow the mapping",
			producer: producer,
			in: []string{
				`{"vlan_group": {"name": "San Francisco VLANs", "scope_site": {"name": "San Francisco", "slug": "san-francisco"}}}`,
				`{"ip_address": {"address": "192.168.128.1/24", "assigned_object_interface": {"name": "wan1",
					"device": {"name": "SF-MX01", "site": {"name": "San Francisco", "slug": "san-francisco"}}}}}`,
			},
			want: []string{
				`{"vlan_group": {"name": "San Francisco VLANs", "scope_site": {"name": "US-West", "slug": "us-west"}}}`,
				`{"ip_address": {"address": "192.168.128.1/24", "assigned_object_interface": {"name": "wan1",
					"device": {"name": "SF-MX01", "site": {"name": "US-West", "slug": "us-west"}}}}}`,
			},
		},
		{
			name:     "another producer's site keeps its name",
			producer: "worker-cli-nbl-vmware-vcenter",
			in:       []string{`{"site": {"name": "Sydney", "slug": "sydney"}}`},
			want:     []string{`{"site": {"name": "Sydney", "slug": "sydney"}}`},
		},
	})
}

// Values below come from nbl-kubernetes' goldens for the same kind capture:
// output_golden_live_capture_kind.yaml (NODE_OBJECT_TYPE=device, the input) and
// output_golden_vm_mode.yaml (NODE_OBJECT_TYPE=virtual_machine, the target).
const (
	k8sTags       = `[{"name": "discovered"}, {"name": "kubernetes"}, {"name": "kubernetes-nbl-k8s-probe"}]`
	k8sCluster    = `{"custom_fields": {"nbl_matching_id": {"text": "f06e8ce1-6ff7-4101-aa1b-a7032e5f50b8"}}, "group": {"name": "Kubernetes", "tags": ` + k8sTags + `}, "name": "nbl-k8s-probe", "status": "active", "tags": ` + k8sTags + `, "type": {"name": "Kubernetes", "tags": ` + k8sTags + `}}`
	k8sNodeFields = `"custom_fields": {"k8s_provider_id": {"text": "kind://docker/nbl-k8s-probe/nbl-k8s-probe-worker2"}, "k8s_system_uuid": {"text": "e2babd74-7ffd-46af-976c-310943c5f9fa"}, "nbl_matching_id": {"text": "e2babd74-7ffd-46af-976c-310943c5f9fa"}}, "name": "nbl-k8s-probe-worker2"`
	k8sDeviceRef  = `{` + k8sNodeFields + `, "device_type": {"manufacturer": {"name": "Kubernetes"}, "model": "Kubernetes Node"}, "role": {"name": "Kubernetes Node"}, "site": {"name": "Kubernetes Lab"}}`
	// The VM-mode golden's nested virtual machine also names its cluster. A
	// device reference carries no cluster, so the rewritten reference has
	// none: NetBox finds the VM by its unique nbl_matching_id custom field.
	k8sVMRef = `{` + k8sNodeFields + `, "role": {"name": "Kubernetes Node"}}`
)

// Kubernetes' NODE_OBJECT_TYPE: the integration runs in device mode and the
// script turns its nodes into virtual machines: the node, its interface, the
// IP on it, and its role; the device-only manufacturer and device type go.
// Only Kubernetes nodes (device type "Kubernetes Node") change.
func TestPOC_KubernetesNodesAsVirtualMachines(t *testing.T) {
	const producer = "worker-cli-nbl-kubernetes"
	runExamples(t, []exampleCase{
		{
			name:     "a node device becomes a virtual machine in its cluster, without site or hardware",
			producer: producer,
			in: []string{`{"device": {"cluster": ` + k8sCluster + `, ` + k8sNodeFields + `,
				"device_type": {"manufacturer": {"name": "Kubernetes", "tags": ` + k8sTags + `}, "model": "Kubernetes Node", "tags": ` + k8sTags + `},
				"role": {"name": "Kubernetes Node", "tags": ` + k8sTags + `, "vm_role": false},
				"site": {"name": "Kubernetes Lab", "tags": ` + k8sTags + `}, "status": "active", "tags": ` + k8sTags + `}}`},
			want: []string{`{"virtual_machine": {"cluster": ` + k8sCluster + `, ` + k8sNodeFields + `,
				"role": {"name": "Kubernetes Node", "tags": ` + k8sTags + `, "vm_role": true}, "status": "active", "tags": ` + k8sTags + `}}`},
		},
		{
			name:     "the node's interface becomes a VM interface",
			producer: producer,
			in:       []string{`{"interface": {"device": ` + k8sDeviceRef + `, "name": "kubernetes", "tags": ` + k8sTags + `, "type": "virtual"}}`},
			want:     []string{`{"vm_interface": {"name": "kubernetes", "tags": ` + k8sTags + `, "virtual_machine": ` + k8sVMRef + `}}`},
		},
		{
			name:     "the node's IP address moves to the VM interface",
			producer: producer,
			in: []string{`{"ip_address": {"address": "172.18.0.3/32", "tags": ` + k8sTags + `,
				"assigned_object_interface": {"device": ` + k8sDeviceRef + `, "name": "kubernetes", "type": "virtual"}}}`},
			want: []string{`{"ip_address": {"address": "172.18.0.3/32", "tags": ` + k8sTags + `,
				"assigned_object_vm_interface": {"name": "kubernetes", "virtual_machine": ` + k8sVMRef + `}}}`},
		},
		{
			name:     "node roles become VM roles; the node manufacturer and device type go",
			producer: producer,
			in: []string{
				`{"device_role": {"name": "Kubernetes Control Plane", "tags": ` + k8sTags + `, "vm_role": false}}`,
				`{"manufacturer": {"name": "Kubernetes", "tags": [{"name": "discovered"}, {"name": "kubernetes"}]}}`,
				`{"device_type": {"manufacturer": {"name": "Kubernetes", "tags": [{"name": "discovered"}, {"name": "kubernetes"}]}, "model": "Kubernetes Node", "tags": [{"name": "discovered"}, {"name": "kubernetes"}]}}`,
			},
			want: []string{`{"device_role": {"name": "Kubernetes Control Plane", "tags": ` + k8sTags + `, "vm_role": true}}`},
		},
		{
			name:     "a device that is not a Kubernetes node stays a device",
			producer: producer,
			in:       []string{`{"device": {"name": "tor-1", "device_type": {"model": "DCS-7050", "manufacturer": {"name": "Arista"}}, "site": {"name": "Lab"}}}`},
			want:     []string{`{"device": {"name": "tor-1", "device_type": {"model": "DCS-7050", "manufacturer": {"name": "Arista"}}, "site": {"name": "Lab"}}}`},
		},
	})
}
