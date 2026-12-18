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
		"site": {"name": "Panorama"}, "tenant": {"name": "Cranberry"}, "role": {"name": "Firewall"},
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

// Walmart: Titan names a store site by its number without leading zeros plus
// a country (Titan "1.us" / "1234.ca"); Mist sends "0001" / "1234". The rule
// renames every Mist site to the Titan name, so Mist data lands on the sites
// Titan already made. Nested references carry no country, so the country comes
// from a table keyed by the Mist site id (nbl_matching_id), default "us".
func TestPOC_WalmartMistSitesToTitanNames(t *testing.T) {
	script := scenarioScript(t, "walmart-titan-sites.blobl")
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
			producer: "titan",
			in:       []string{`{"site": {"name": "0001", "slug": "0001"}}`},
			want:     []string{`{"site": {"name": "0001", "slug": "0001"}}`},
		},
	})
}
