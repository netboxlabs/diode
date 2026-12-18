package reconciler_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// scenarioScript reads one scenario's script from the POC folder.
func scenarioScript(t *testing.T, name string) string {
	t.Helper()
	src, err := os.ReadFile("../../poc/bloblang-transform/scenarios/" + name)
	require.NoError(t, err)
	return string(src)
}

// INT-710: NetBox Discovery already holds the customer's firewalls, with a
// tenant and no nbl_matching_id. Panorama sends no tenant, so no matcher binds
// its devices to them and NetBox gets duplicates. The rule gives Discovery's
// Palo Alto devices nbl_matching_id = serial, the value Panorama sends, so
// Panorama's custom-field matcher finds them.
func TestPOC_PanoramaMatchingIDFromDiscovery(t *testing.T) {
	script := scenarioScript(t, "panorama-matching-id.blobl")
	const fw = `"name": "pafw1", "serial": "007954000918414", "status": "active",
		"site": {"name": "Panorama"}, "tenant": {"name": "Acme"}, "role": {"name": "Firewall"},
		"device_type": {"model": "PA-VM", "manufacturer": {"name": "Palo Alto Networks"}}`
	runScriptExamples(t, script, []exampleCase{
		{
			name:     "a Palo Alto device from Discovery gets its serial as nbl_matching_id",
			producer: "device-discovery",
			in:       []string{`{"device": {` + fw + `}}`},
			want:     []string{`{"device": {` + fw + `, "custom_fields": {"nbl_matching_id": {"text": "007954000918414"}}}}`},
		},
		{
			name:     "another vendor's device from Discovery is left alone",
			producer: "device-discovery",
			in:       []string{`{"device": {"name": "core-1", "serial": "FOC123", "device_type": {"model": "C9300", "manufacturer": {"name": "Cisco"}}}}`},
			want:     []string{`{"device": {"name": "core-1", "serial": "FOC123", "device_type": {"model": "C9300", "manufacturer": {"name": "Cisco"}}}}`},
		},
		{
			name:     "a Palo Alto device from another source is left alone",
			producer: "worker-cli-nbl-paloalto-panorama",
			in:       []string{`{"device": {` + fw + `}}`},
			want:     []string{`{"device": {` + fw + `}}`},
		},
	})
}

// A customer's inventory system, feeding NetBox through the Diode SDK, names
// a store site by its number without leading zeros plus a country ("1.us" /
// "1234.ca"); Mist sends "0001" / "1234". The rule renames every Mist site to
// the inventory name, so Mist data lands on the sites already in NetBox.
// Nested references carry no country, so the country comes from a table keyed
// by the Mist site id (nbl_matching_id), default "us".
func TestPOC_MistStoreSitesToInventoryNames(t *testing.T) {
	script := scenarioScript(t, "mist-store-site-names.blobl")
	const producer = "worker-cli-nbl-juniper-mist"
	const liveDemo = `"custom_fields": {"nbl_matching_id": {"text": "978c48e6-6ef6-11e6-8bbf-02e208b2d34f"}}`
	const toronto = `"custom_fields": {"nbl_matching_id": {"text": "aa106a80-c1d8-46a2-b08f-a6aa029011a3"}}`
	const phoenix = `"custom_fields": {"nbl_matching_id": {"text": "46fc665e-9706-4296-8fe2-78f42f2e67e4"}}`
	runScriptExamples(t, script, []exampleCase{
		{
			name:     "a store site drops its leading zeros and gets its country",
			producer: producer,
			in:       []string{`{"site": {"name": "0001", "slug": "0001", "time_zone": "America/Chicago", ` + liveDemo + `}}`},
			want:     []string{`{"site": {"name": "1.us", "slug": "1-us", "time_zone": "America/Chicago", ` + liveDemo + `}}`},
		},
		{
			name:     "a Canadian store referenced from an interface's device",
			producer: producer,
			in: []string{`{"interface": {"name": "ge-0/0/0", "type": "1000base-t",
				"device": {"name": "TOR-SW1", "site": {"name": "1234", "slug": "1234", ` + toronto + `}}}}`},
			want: []string{`{"interface": {"name": "ge-0/0/0", "type": "1000base-t",
				"device": {"name": "TOR-SW1", "site": {"name": "1234.ca", "slug": "1234-ca", ` + toronto + `}}}}`},
		},
		{
			name:     "a site's VLAN group follows the new site name",
			producer: producer,
			in:       []string{`{"vlan_group": {"name": "0042 VLANs", "slug": "0042-vlans", "scope_site": {"name": "0042", "slug": "0042", ` + phoenix + `}}}`},
			want:     []string{`{"vlan_group": {"name": "42.us VLANs", "slug": "42-us-vlans", "scope_site": {"name": "42.us", "slug": "42-us", ` + phoenix + `}}}`},
		},
		{
			name:     "a site that is not a store number keeps its name",
			producer: producer,
			in:       []string{`{"site": {"name": "mississauga-hub", "slug": "mississauga-hub"}}`},
			want:     []string{`{"site": {"name": "mississauga-hub", "slug": "mississauga-hub"}}`},
		},
		{
			name:     "another producer's site keeps its name",
			producer: "inventory",
			in:       []string{`{"site": {"name": "0001", "slug": "0001"}}`},
			want:     []string{`{"site": {"name": "0001", "slug": "0001"}}`},
		},
	})
}

// INT-675 (#757): CCC_SITE_NAME_FROM_AREA_PATH names a building site after its
// area path, so buildings of one name in different areas stay apart. Without
// it the integration names the site after the building, but still nests the
// areas as the site's region chain. The rule rebuilds the path from that
// chain; site references that carry no region get it from a table keyed by
// the Catalyst Center site ID. Inputs and expected values are the package's
// own output for live capture 3, with the option off and on.
func TestPOC_CatalystCenterAreaPathSiteNames(t *testing.T) {
	script := scenarioScript(t, "catalyst-center-area-path.blobl")
	const producer = "worker-cli-nbl-cisco-catalyst-center"
	const tags = `[{"name": "catalyst-center"}, {"name": "catalyst-center-https://sandboxdnac.cisco.com"}, {"name": "cisco"}, {"name": "discovered"}]`
	const bln2CF = `"custom_fields": {"catalyst_id": {"text": "ca32be85-f841-4740-82a5-3e394ae04847"}, "nbl_matching_id": {"text": "ca32be85-f841-4740-82a5-3e394ae04847"}}`
	const bln2Rest = `"latitude": 52.504674, "longitude": 13.329777, "physical_address": "Kurfürstendamm 22, 10719 Berlin, Germany",
		"region": {"name": "Berlin", "parent": {"name": "Germany", "slug": "germany", "tags": ` + tags + `}, "slug": "berlin", "tags": ` + tags + `}, "tags": ` + tags
	const bln7CF = `"custom_fields": {"catalyst_id": {"text": "5a4ef736-6963-4fb5-9544-5d367527066b"}, "nbl_matching_id": {"text": "5a4ef736-6963-4fb5-9544-5d367527066b"}}`
	iface := func(site string) string {
		return `{"interface": {"device": {"device_type": {"manufacturer": {"name": "Cisco"}, "model": "C6880-X-LE"}, "name": "berlab6880-3.berlab.de",
			"role": {"name": "Distribution"}, "serial": "SAL1909A6E7", "site": {` + bln7CF + `, ` + site + `}},
			"duplex": "auto", "enabled": false, "mtu": "1500", "name": "TenGigabitEthernet5/10", "primary_mac_address": {"mac_address": "F4:4E:05:15:66:80"},
			"speed": "10000000", "tags": ` + tags + `, "type": "10gbase-t"}}`
	}
	runScriptExamples(t, script, []exampleCase{
		{
			name:     "a building site is named after its region chain",
			producer: producer,
			in:       []string{`{"site": {` + bln2CF + `, "name": "BLN2", "slug": "bln2", ` + bln2Rest + `}}`},
			want:     []string{`{"site": {` + bln2CF + `, "name": "Germany/Berlin/BLN2", "slug": "germany-berlin-bln2", ` + bln2Rest + `}}`},
		},
		{
			name:     "a site reference with no region is named from the site-ID table",
			producer: producer,
			in:       []string{iface(`"name": "BLN7", "slug": "bln7"`)},
			want:     []string{iface(`"name": "Germany/Berlin/BLN7", "slug": "germany-berlin-bln7"`)},
		},
		{
			name:     "another producer's site keeps its name",
			producer: "worker-cli-nbl-cisco-meraki",
			in:       []string{`{"site": {` + bln2CF + `, "name": "BLN2", "slug": "bln2", ` + bln2Rest + `}}`},
			want:     []string{`{"site": {` + bln2CF + `, "name": "BLN2", "slug": "bln2", ` + bln2Rest + `}}`},
		},
	})
}
