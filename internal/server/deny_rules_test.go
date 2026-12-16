package server

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testDenyRulesDocument = `{
  "rules": [
    { "hosts": ["shop.example", "www.shop.example"], "networks": ["203.0.113.0/24", "2001:db8:1::/48"] },
    { "networks": ["198.51.100.7"] }
  ]
}`

func TestParseDenyRulesDocument_ReadsRules(t *testing.T) {
	rules, err := ParseDenyRulesDocument(strings.NewReader(testDenyRulesDocument))
	require.NoError(t, err)

	assert.Equal(t, []DenyRule{
		{Hosts: []string{"shop.example", "www.shop.example"}, Networks: []string{"203.0.113.0/24", "2001:db8:1::/48"}},
		{Networks: []string{"198.51.100.7"}},
	}, rules)
}

func TestParseDenyRulesDocument_EmptyRulesMeansNone(t *testing.T) {
	rules, err := ParseDenyRulesDocument(strings.NewReader(`{"rules": []}`))
	require.NoError(t, err)
	assert.Empty(t, rules)
}

func TestParseDenyRulesDocument_Errors(t *testing.T) {
	tests := []struct {
		name     string
		document string
		expected string
	}{
		{"not JSON", `rules: []`, "not a valid JSON document"},
		{"not an object", `[]`, "not a valid JSON document"},
		{"truncated", `{"rules": []`, "not a valid JSON document"},
		{"a key without a value", `{"rules": }`, "not a valid JSON document"},
		{"a key that is not a string", `{"rules": [], 7: []}`, "not a valid JSON document"},
		{"a truncated rule", `{"rules": [{"networks": ["203.0.113.0/24"]]}`, "not a valid JSON document"},
		{"no rules key", `{}`, `"rules" is required`},
		{"null rules", `{"rules": null}`, `"rules" must be a list`},
		{"rules not a list", `{"rules": {}}`, `"rules" must be a list`},
		{"an unknown top-level key", `{"rules": [], "rule": []}`, `unknown key "rule"`},
		{"trailing data", `{"rules": []} {"rules": []}`, "trailing data"},
		{"a duplicate top-level key", `{"rules": [{"networks": ["203.0.113.0/24"]}], "rules": []}`, `duplicate key "rules"`},
		{"a duplicate key in a rule", `{"rules": [{"networks": ["203.0.113.0/24"], "networks": ["198.51.100.7"]}]}`, `rules[0]: duplicate key "networks"`},
		{"a duplicate hosts key", `{"rules": [{"hosts": ["shop.example"], "networks": ["203.0.113.0/24"], "hosts": ["blog.example"]}]}`, `rules[0]: duplicate key "hosts"`},
		{"a rule that is not an object", `{"rules": ["203.0.113.0/24"]}`, "rules[0]: must be an object"},
		{"an unknown key in a rule", `{"rules": [{"networks": ["203.0.113.0/24"]}, {"host": ["shop.example"], "networks": ["203.0.113.0/24"]}]}`, `rules[1]: unknown key "host"`},
		{"no networks", `{"rules": [{"hosts": ["shop.example"]}]}`, "rules[0]: networks is required"},
		{"null networks", `{"rules": [{"networks": null}]}`, "rules[0]: networks must be a list of strings"},
		{"empty networks", `{"rules": [{"networks": []}]}`, "rules[0]: networks cannot be empty"},
		{"a network that is not a string", `{"rules": [{"networks": [24]}]}`, "rules[0]: networks must be a list of strings"},
		{"empty hosts", `{"rules": [{"hosts": [], "networks": ["203.0.113.0/24"]}]}`, "rules[0]: hosts cannot be empty"},
		{"null hosts", `{"rules": [{"hosts": null, "networks": ["203.0.113.0/24"]}]}`, "rules[0]: hosts must be a list of strings"},
		{"hosts not a list", `{"rules": [{"hosts": "shop.example", "networks": ["203.0.113.0/24"]}]}`, "rules[0]: hosts must be a list of strings"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDenyRulesDocument(strings.NewReader(tt.document))

			require.ErrorIs(t, err, ErrServiceOptionsInvalid)
			assert.ErrorContains(t, err, tt.expected)
		})
	}
}

func TestParseDenyRulesDocument_RejectsADocumentOverTheSizeLimit(t *testing.T) {
	document := `{"rules": []}` + strings.Repeat(" ", MaxDenyRulesDocumentSize)

	_, err := ParseDenyRulesDocument(strings.NewReader(document))

	require.ErrorIs(t, err, ErrServiceOptionsInvalid)
	assert.ErrorContains(t, err, "larger than 10 MB")
}

func TestParseDenyRulesDocument_ReportsAReadError(t *testing.T) {
	_, err := ParseDenyRulesDocument(iotest.ErrReader(errors.New("disk on fire")))

	require.ErrorIs(t, err, ErrServiceOptionsInvalid)
	assert.ErrorContains(t, err, "disk on fire")
}

func TestReadDenyRulesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deny_rules.json")
	require.NoError(t, os.WriteFile(path, []byte(testDenyRulesDocument), 0600))

	rules, err := ReadDenyRulesFile(path)
	require.NoError(t, err)
	assert.Len(t, rules, 2)

	_, err = ReadDenyRulesFile(filepath.Join(t.TempDir(), "missing.json"))
	assert.ErrorContains(t, err, "deny-rules-file")
}

func TestReadDenyRulesFile_NamesTheFileInParseErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deny_rules.json")
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0600))

	_, err := ReadDenyRulesFile(path)

	require.ErrorIs(t, err, ErrServiceOptionsInvalid)
	assert.ErrorContains(t, err, path)
}

func TestCompileDenyRules_Errors(t *testing.T) {
	tests := []struct {
		name     string
		rules    []DenyRule
		expected string
	}{
		{"no networks", []DenyRule{{Hosts: []string{"shop.example"}}}, "rules[0]: networks cannot be empty"},
		{"empty hosts", []DenyRule{{Hosts: []string{}, Networks: []string{"203.0.113.0/24"}}}, "rules[0]: hosts cannot be empty"},
		{"an invalid network", []DenyRule{{Networks: []string{"203.0.113.0/24"}}, {Networks: []string{"203.0.113.0/24", "nonsense"}}}, `rules[1].networks[1]: "nonsense" is not a valid address`},
		{"a zoned address", []DenyRule{{Networks: []string{"fe80::1%eth0"}}}, "rules[0].networks[0]"},
		{"an IPv4-mapped range", []DenyRule{{Networks: []string{"::ffff:203.0.113.0/120"}}}, "rules[0].networks[0]"},
		{"an IPv4 default route", []DenyRule{{Networks: []string{"0.0.0.0/0"}}}, `rules[0].networks[0]: "0.0.0.0/0" would deny every address`},
		{"an IPv6 default route", []DenyRule{{Networks: []string{"::/0"}}}, `rules[0].networks[0]: "::/0" would deny every address`},
		{"an invalid host", []DenyRule{{Hosts: []string{"shop.example", "not a host"}, Networks: []string{"203.0.113.0/24"}}}, `rules[0].hosts[1]: "not a host" is not a valid host name`},
		{"a wildcard host", []DenyRule{{Hosts: []string{"*.shop.example"}, Networks: []string{"203.0.113.0/24"}}}, `rules[0].hosts[0]: "*.shop.example"`},
		{"an address as a host", []DenyRule{{Hosts: []string{"203.0.113.9"}, Networks: []string{"203.0.113.0/24"}}}, `rules[0].hosts[0]`},
		{"a host with a port", []DenyRule{{Hosts: []string{"shop.example:443"}, Networks: []string{"203.0.113.0/24"}}}, `rules[0].hosts[0]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ServiceOptions{DenyRules: tt.rules}.validateDeny()

			require.ErrorIs(t, err, ErrServiceOptionsInvalid)
			assert.ErrorContains(t, err, "deny-rules-file: "+tt.expected)
		})
	}
}

func TestCompileDenyRules_Limits(t *testing.T) {
	t.Run("networks", func(t *testing.T) {
		networks := testDenyNetworks(MaxDenyRulesNetworks/2 + 1)
		err := ServiceOptions{DenyRules: []DenyRule{{Networks: networks}, {Networks: networks}}}.validateDeny()

		require.ErrorIs(t, err, ErrServiceOptionsInvalid)
		assert.ErrorContains(t, err, "at most 100000 networks")
	})

	t.Run("hosts", func(t *testing.T) {
		hosts := testDenyHosts(MaxDenyRulesHosts/2 + 1)
		err := ServiceOptions{DenyRules: []DenyRule{
			{Hosts: hosts, Networks: []string{"203.0.113.0/24"}},
			{Hosts: hosts, Networks: []string{"198.51.100.0/24"}},
		}}.validateDeny()

		require.ErrorIs(t, err, ErrServiceOptionsInvalid)
		assert.ErrorContains(t, err, "at most 100000 hosts")
	})

	t.Run("at the limit", func(t *testing.T) {
		_, err := compileDenyRules([]DenyRule{{Hosts: testDenyHosts(MaxDenyRulesHosts), Networks: testDenyNetworks(MaxDenyRulesNetworks)}})
		require.NoError(t, err)
	})
}

func TestCompileDenyRules_Denies(t *testing.T) {
	rules, err := compileDenyRules([]DenyRule{
		{Hosts: []string{"shop.example", "www.shop.example"}, Networks: []string{"203.0.113.0/24", "2001:db8:1::/48"}},
		{Networks: []string{"198.51.100.7"}},
		{Hosts: []string{"SHOP.Example."}, Networks: []string{"192.0.2.128/25"}},
	})
	require.NoError(t, err)

	tests := []struct {
		name     string
		addr     string
		host     string
		expected bool
	}{
		{"a host's network on that host", "203.0.113.9", "shop.example", true},
		{"a host's network on another host of the rule", "203.0.113.9", "www.shop.example", true},
		{"a host's network on a host without it", "203.0.113.9", "blog.example", false},
		{"an every-host network on a named host", "198.51.100.7", "shop.example", true},
		{"an every-host network on any other host", "198.51.100.7", "blog.example", true},
		{"an every-host network with no host at all", "198.51.100.7", "", true},
		{"an address on no rule", "192.0.2.1", "shop.example", false},
		{"an address on no rule, other host", "192.0.2.1", "blog.example", false},
		{"the host is compared case-insensitively, without its port or trailing dot", "203.0.113.9", "SHOP.example.:443", true},
		{"a port alone", "203.0.113.9", "shop.example:8080", true},
		{"a host named by two rules gets both", "192.0.2.200", "shop.example", true},
		{"the second rule's network only for its host", "192.0.2.200", "www.shop.example", false},
		{"IPv6 inside the host's network", "2001:db8:1:2::9", "shop.example", true},
		{"IPv6 inside the host's network on another host", "2001:db8:1:2::9", "blog.example", false},
		{"IPv4-mapped IPv6 matches the IPv4 rule", "::ffff:203.0.113.9", "shop.example", true},
		{"no wildcard matching", "203.0.113.9", "sub.shop.example", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, rules.denies(netip.MustParseAddr(tt.addr), tt.host))
		})
	}
}

func TestCompileDenyRules_ZeroAddrMatchesNothing(t *testing.T) {
	rules, err := compileDenyRules([]DenyRule{
		{Networks: []string{"0.0.0.0/1", "128.0.0.0/1"}},
		{Hosts: []string{"shop.example"}, Networks: []string{"::/1"}},
	})
	require.NoError(t, err)

	assert.False(t, rules.denies(netip.Addr{}, "shop.example"))
}

func TestCompileDenyRules_EveryHostRulesOnly(t *testing.T) {
	rules, err := compileDenyRules([]DenyRule{{Networks: []string{"198.51.100.7"}}})
	require.NoError(t, err)

	assert.True(t, rules.denies(netip.MustParseAddr("198.51.100.7"), "shop.example"))
	assert.False(t, rules.denies(netip.MustParseAddr("203.0.113.9"), "shop.example"))
}

func TestCompileDenyRules_NoRulesCompilesToNil(t *testing.T) {
	rules, err := compileDenyRules(nil)
	require.NoError(t, err)
	assert.Nil(t, rules)
	assert.False(t, rules.denies(netip.MustParseAddr("203.0.113.9"), "shop.example"))
}

func TestCompileDenyRules_HostsShareOneCompiledSet(t *testing.T) {
	rules, err := compileDenyRules([]DenyRule{
		{Hosts: []string{"a.example", "b.example", "c.example", "c.example"}, Networks: []string{"203.0.113.0/24"}},
		{Hosts: []string{"c.example", "d.example"}, Networks: []string{"198.51.100.0/24"}},
		{Hosts: []string{"e.example"}, Networks: []string{"192.0.2.0/24"}},
		{Hosts: []string{"e.example"}, Networks: []string{"192.0.2.0/24"}},
	})
	require.NoError(t, err)

	require.Len(t, rules.byHost["a.example"], 1)
	assert.Same(t, rules.byHost["a.example"][0], rules.byHost["b.example"][0], "hosts of one rule share its set")

	require.Len(t, rules.byHost["c.example"], 1, "a host of two rules gets their union")
	assert.NotSame(t, rules.byHost["a.example"][0], rules.byHost["c.example"][0])
	assert.True(t, rules.denies(netip.MustParseAddr("203.0.113.1"), "c.example"))
	assert.True(t, rules.denies(netip.MustParseAddr("198.51.100.1"), "c.example"))
	assert.False(t, rules.denies(netip.MustParseAddr("203.0.113.1"), "d.example"))
	assert.Nil(t, rules.everyHost)

	assert.Equal(t, 4, rules.ruleCount)
	assert.Equal(t, 5, rules.hostCount)
	assert.Equal(t, 4, rules.networkCount)
}

// The CLI parses the file and sends the rules over the RPC socket (gob), and
// the server keeps them in the state file (JSON). Both have to carry the
// largest document the limits allow.
func TestDenyRules_LargestDocumentSurvivesRPCAndStateEncoding(t *testing.T) {
	options := defaultServiceOptions
	options.DenyRules = []DenyRule{
		{Hosts: testDenyHosts(MaxDenyRulesHosts), Networks: testDenyNetworks(MaxDenyRulesNetworks / 2)},
		{Networks: testDenyNetworks(MaxDenyRulesNetworks / 2)},
	}
	require.NoError(t, options.Validate())

	var buf bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buf).Encode(DeployArgs{Service: "service1", ServiceOptions: options}))

	var decoded DeployArgs
	require.NoError(t, gob.NewDecoder(&buf).Decode(&decoded))
	assert.Equal(t, options.DenyRules, decoded.ServiceOptions.DenyRules)

	encoded, err := json.Marshal(options)
	require.NoError(t, err)

	var restored ServiceOptions
	require.NoError(t, json.Unmarshal(encoded, &restored))
	assert.Equal(t, options.DenyRules, restored.DenyRules)
}

func testDenyHosts(n int) []string {
	hosts := make([]string, n)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("tenant-%d.example", i)
	}
	return hosts
}

// testDenyNetworks returns n distinct IPv4 /32s from 10.0.0.0/8.
func testDenyNetworks(n int) []string {
	networks := make([]string, n)
	for i := range networks {
		networks[i] = fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff)
	}
	return networks
}

// Hosts naming different combinations of rules must not each get a merged
// copy of every network in their rules: within the document limits that
// multiplies into hundreds of megabytes. What the proxy holds stays bounded
// by the networks the document lists, whatever the combinations.
func TestCompileDenyRules_CombinationsDoNotMultiplyMemory(t *testing.T) {
	const ruleCount, networksPerRule, hostCount, rulesPerHost = 50, 2_000, 1_000, 25

	rng := rand.New(rand.NewPCG(161, 1))
	rules := make([]DenyRule, ruleCount)
	for i := range rules {
		networks := make([]string, networksPerRule)
		for j := range networks {
			// Addresses 256 apart: nothing merges, as in a real ASN export.
			networks[j] = netip.AddrFrom4([4]byte{byte(1 + i), byte(j >> 8), byte(j), 0}).String()
		}
		rules[i].Networks = networks
	}

	named := make(map[string][]int, hostCount)
	for h := range hostCount {
		host := fmt.Sprintf("tenant-%d.example", h)
		for _, i := range rng.Perm(ruleCount)[:rulesPerHost] {
			rules[i].Hosts = append(rules[i].Hosts, host)
			named[host] = append(named[host], i)
		}
	}

	compiled, err := compileDenyRules(rules)
	require.NoError(t, err)

	assert.LessOrEqual(t, testCompiledRanges(compiled), 2*MaxDenyRulesNetworks,
		"compiled ranges must stay within a small multiple of the networks listed")

	listed := 0
	for _, sets := range compiled.byHost {
		if len(sets) > 1 {
			listed++
		}
	}
	assert.Positive(t, listed, "once the union budget is spent, hosts keep their rules' sets")

	// Still the right answer for each host.
	for h := 0; h < hostCount; h += 97 {
		host := fmt.Sprintf("tenant-%d.example", h)
		for i := range ruleCount {
			addr := netip.AddrFrom4([4]byte{byte(1 + i), 0, 7, 0})
			assert.Equal(t, slices.Contains(named[host], i), compiled.denies(addr, host), "%s, rule %d", host, i)
		}
	}
}

// Networks that merge must not let unions slip past the budget: charged by
// the ranges left after merging, a union of 99,000 adjacent addresses costs 1
// while it builds, and holds, a 99,000-entry array.
func TestCompileDenyRules_MergingNetworksDoNotEscapeTheBudget(t *testing.T) {
	adjacent := make([]string, 99_000)
	for j := range adjacent {
		adjacent[j] = netip.AddrFrom4([4]byte{10, byte(j >> 16), byte(j >> 8), byte(j)}).String()
	}

	rules := []DenyRule{{Networks: adjacent}}
	for i := range 450 {
		rules = append(rules, DenyRule{Networks: []string{netip.AddrFrom4([4]byte{192, 0, byte(i >> 8), byte(i)}).String()}})
	}

	// Each host: the big rule plus a distinct pair of small ones.
	hosts := 0
	for a := 1; a < len(rules) && hosts < 1_000; a++ {
		for b := a + 1; b < len(rules) && hosts < 1_000; b++ {
			host := fmt.Sprintf("tenant-%d.example", hosts)
			rules[0].Hosts = append(rules[0].Hosts, host)
			rules[a].Hosts = append(rules[a].Hosts, host)
			rules[b].Hosts = append(rules[b].Hosts, host)
			hosts++
		}
	}

	before := testHeapInUse()
	compiled, err := compileDenyRules(rules)
	require.NoError(t, err)
	retained := testHeapInUse() - before

	// The bound is 2 x 100,000 ranges of at most 32 bytes: 6.4 MB. Before the
	// fix this document retained about 800 MB.
	assert.Less(t, retained, int64(32<<20), "retained %d MB", retained>>20)

	// Charged its 99,002 raw networks, a union fits the budget once: every
	// other host keeps its three rules' sets rather than a fresh union.
	fallbacks := 0
	for _, sets := range compiled.byHost {
		if len(sets) == 3 {
			fallbacks++
		}
	}
	assert.Equal(t, 999, fallbacks)

	assert.True(t, compiled.denies(netip.MustParseAddr("10.1.2.3"), "tenant-999.example"))
	assert.True(t, compiled.denies(netip.MustParseAddr("192.0.0.1"), "tenant-0.example"))
	assert.False(t, compiled.denies(netip.MustParseAddr("192.0.0.1"), "tenant-999.example"))
	runtime.KeepAlive(compiled)
}

// testHeapInUse is the live heap after a full collection.
func testHeapInUse() int64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// testCompiledRanges counts the ranges held across every distinct set.
func testCompiledRanges(rules *hostDenyRules) int {
	seen := map[*networkSet]bool{}
	total := 0
	count := func(set *networkSet) {
		if set != nil && !seen[set] {
			seen[set] = true
			total += len(set.v4) + len(set.v6)
		}
	}

	count(rules.everyHost)
	for _, sets := range rules.byHost {
		for _, set := range sets {
			count(set)
		}
	}

	return total
}

// The union budget goes first to the hosts named by the most rules: they are
// the ones a fallback would cost the most searches per request.
func TestCompileDenyRules_UnionBudgetFavoursTheMostRules(t *testing.T) {
	big := func(first byte) []string {
		networks := make([]string, 45_000)
		for j := range networks {
			networks[j] = netip.AddrFrom4([4]byte{first, byte(j >> 8), byte(j), 0}).String()
		}
		return networks
	}

	rules := []DenyRule{
		{Hosts: []string{"pair.example", "many.example"}, Networks: big(1)},
		{Hosts: []string{"pair.example"}, Networks: big(2)},
	}
	for i := range 19 {
		rules = append(rules, DenyRule{
			Hosts:    []string{"many.example"},
			Networks: []string{netip.AddrFrom4([4]byte{3, 0, byte(i), 0}).String()},
		})
	}

	compiled, err := compileDenyRules(rules)
	require.NoError(t, err)

	assert.Len(t, compiled.byHost["many.example"], 1, "20 rules: one union, one search")
	assert.Len(t, compiled.byHost["pair.example"], 2, "the budget is spent: two searches")

	assert.True(t, compiled.denies(netip.MustParseAddr("3.0.18.0"), "many.example"))
	assert.True(t, compiled.denies(netip.MustParseAddr("1.0.5.0"), "many.example"))
	assert.False(t, compiled.denies(netip.MustParseAddr("2.0.5.0"), "many.example"))
	assert.True(t, compiled.denies(netip.MustParseAddr("2.0.5.0"), "pair.example"))
}
