package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
)

// The deny rules file is generated, not typed: a list derived from a few cloud
// ASNs runs to hundreds of networks, and a fleet of tenant hosts to thousands.
// The limits bound what one deploy can make the proxy hold and compile: the
// compiled form holds at most twice MaxDenyRulesNetworks address ranges,
// however the rules and hosts combine (see compileDenyRules).
const (
	MaxDenyRulesDocumentSize = 10 << 20
	MaxDenyRulesHosts        = 100_000
	MaxDenyRulesNetworks     = 100_000
)

// DenyRule refuses its networks on its hosts, or on every host the service
// serves when Hosts is nil. It is one entry of the document --deny-rules-file
// names; the CLI reads and parses the file and sends the rules over the RPC,
// so the file only has to exist while the deploy runs.
type DenyRule struct {
	Hosts    []string `json:"hosts,omitempty"`
	Networks []string `json:"networks"`
}

// ReadDenyRulesFile reads and validates a deny rules document from disk.
func ReadDenyRulesFile(path string) ([]DenyRule, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("deny-rules-file: %w", err)
	}
	defer file.Close()

	return parseDenyRules(file, "deny-rules-file "+path)
}

// ParseDenyRulesDocument reads and validates a deny rules document:
//
//	{"rules": [{"hosts": ["shop.example"], "networks": ["203.0.113.0/24"]}]}
//
// It is strict on purpose. A misspelt "hosts" that was ignored, or a hosts list
// emptied by a bug upstream, would widen a rule to every host the service
// serves, so unknown keys, a null and an empty hosts list are all errors.
func ParseDenyRulesDocument(r io.Reader) ([]DenyRule, error) {
	return parseDenyRules(r, "deny-rules-file")
}

// Private

// hostDenyRules is the compiled form of a service's deny rules, built once at
// deploy and swapped in with the rest of the service's options, so matching
// takes no lock.
type hostDenyRules struct {
	// everyHost holds the networks of rules that name no hosts; nil when none.
	everyHost *networkSet
	// byHost maps a normalized host name to the sets of the rules naming it:
	// usually one, their union when the host is named by several and the
	// union budget allows, else one per rule. Hosts named by the same rules
	// share one slice.
	byHost map[string][]*networkSet

	ruleCount, hostCount, networkCount int
}

// denies reports whether a request from addr to host is refused. The zero
// Addr matches nothing, as with --deny-ip.
func (r *hostDenyRules) denies(addr netip.Addr, host string) bool {
	if r == nil || !addr.IsValid() {
		return false
	}

	if r.everyHost.contains(addr) {
		return true
	}

	if len(r.byHost) == 0 {
		return false
	}

	for _, set := range r.byHost[denyRequestHost(host)] {
		if set.contains(addr) {
			return true
		}
	}

	return false
}

// sizes reports how many hosts and networks the rules name; zero for none.
func (r *hostDenyRules) sizes() (hosts, networks int) {
	if r == nil {
		return 0, 0
	}

	return r.hostCount, r.networkCount
}

// denyRequestHost brings a request's Host header to the form rule hosts are
// stored in: port removed first, then trimmed, lowercased and without its
// trailing dot, so "SHOP.example.:443" meets "shop.example".
func denyRequestHost(host string) string {
	// SplitHostPort only when there is a port to split: its missing-port error
	// allocates, and most requests reach a TLS listener's default port bare.
	if strings.IndexByte(host, ':') >= 0 {
		if hostname, _, err := net.SplitHostPort(host); err == nil {
			host = hostname
		}
	}

	return normalizeRedirectHost(host)
}

func parseDenyRules(r io.Reader, source string) ([]DenyRule, error) {
	rules, err := decodeDenyRules(r)
	if err == nil {
		_, err = compileDenyRules(rules)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %s", ErrServiceOptionsInvalid, source, err)
	}

	return rules, nil
}

func decodeDenyRules(r io.Reader) ([]DenyRule, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxDenyRulesDocumentSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxDenyRulesDocumentSize {
		return nil, errors.New("the document is larger than 10 MB")
	}

	decoder := json.NewDecoder(bytes.NewReader(data))

	document, err := decodeJSONObject(decoder)
	if errors.Is(err, errNotJSONObject) {
		return nil, errors.New(`not a valid JSON document; expected {"rules": [...]}`)
	}
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the document")
	}

	if err := rejectUnknownKeys(document, "rules"); err != nil {
		return nil, err
	}

	raw, ok := document["rules"]
	if !ok {
		return nil, errors.New(`"rules" is required; write {"rules": []} for none`)
	}

	var entries []json.RawMessage
	if isJSONNull(raw) || json.Unmarshal(raw, &entries) != nil {
		return nil, errors.New(`"rules" must be a list`)
	}

	rules := make([]DenyRule, 0, len(entries))
	for i, entry := range entries {
		rule, err := decodeDenyRule(entry)
		if err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", i, err)
		}
		rules = append(rules, rule)
	}

	return rules, nil
}

func decodeDenyRule(raw json.RawMessage) (DenyRule, error) {
	fields, err := decodeJSONObject(json.NewDecoder(bytes.NewReader(raw)))
	if errors.Is(err, errNotJSONObject) {
		return DenyRule{}, errors.New(`must be an object with "networks" and optional "hosts"`)
	}
	if err != nil {
		return DenyRule{}, err
	}

	if err := rejectUnknownKeys(fields, "hosts", "networks"); err != nil {
		return DenyRule{}, err
	}

	var rule DenyRule

	networks, ok := fields["networks"]
	if !ok {
		return DenyRule{}, errors.New("networks is required")
	}
	if rule.Networks, ok = decodeStringList(networks); !ok {
		return DenyRule{}, errors.New("networks must be a list of strings")
	}
	if len(rule.Networks) == 0 {
		return DenyRule{}, errors.New("networks cannot be empty")
	}

	// Absent means every host. Present, it must name some: an emptied list
	// must never widen the rule.
	if hosts, present := fields["hosts"]; present {
		if rule.Hosts, ok = decodeStringList(hosts); !ok {
			return DenyRule{}, errors.New("hosts must be a list of strings")
		}
		if len(rule.Hosts) == 0 {
			return DenyRule{}, errors.New("hosts cannot be empty; leave the key out to cover every host")
		}
	}

	return rule, nil
}

var errNotJSONObject = errors.New("not a JSON object")

// decodeJSONObject reads one object into its members, refusing a key that
// appears twice. encoding/json keeps the last of them, so a second "rules"
// would silently replace the first, and its block with it.
func decodeJSONObject(decoder *json.Decoder) (map[string]json.RawMessage, error) {
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errNotJSONObject
	}

	fields := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, errNotJSONObject
		}

		// Inside an object the decoder only yields string keys here.
		key, _ := token.(string)
		if _, duplicate := fields[key]; duplicate {
			return nil, fmt.Errorf("duplicate key %q", key)
		}

		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errNotJSONObject
		}
		fields[key] = value
	}

	if _, err := decoder.Token(); err != nil {
		return nil, errNotJSONObject
	}

	return fields, nil
}

// rejectUnknownKeys compares keys exactly. encoding/json would match struct
// fields case-insensitively; a map keeps "Hosts" from passing for "hosts".
func rejectUnknownKeys(fields map[string]json.RawMessage, known ...string) error {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !slices.Contains(known, key) {
			return fmt.Errorf("unknown key %q", key)
		}
	}

	return nil
}

func decodeStringList(raw json.RawMessage) ([]string, bool) {
	var list []string
	if isJSONNull(raw) || json.Unmarshal(raw, &list) != nil {
		return nil, false
	}

	return list, true
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// compileDenyRules validates the rules and builds their matcher. Its errors
// name the rule and the entry; the caller adds what they are a part of. No
// rules compile to nil, which denies nothing.
func compileDenyRules(rules []DenyRule) (*hostDenyRules, error) {
	if len(rules) == 0 {
		return nil, nil
	}

	if err := checkDenyRulesLimits(rules); err != nil {
		return nil, err
	}

	compiled := &hostDenyRules{ruleCount: len(rules)}
	networks := make([][]netip.Prefix, len(rules))
	var everyHost []netip.Prefix
	// The indexes of the rules naming each host, ascending.
	hostRules := map[string][]int{}

	for i, rule := range rules {
		prefixes, err := parseDenyRuleNetworks(i, rule)
		if err != nil {
			return nil, err
		}
		networks[i] = prefixes
		compiled.networkCount += len(prefixes)

		if rule.Hosts == nil {
			everyHost = append(everyHost, prefixes...)
			continue
		}

		if len(rule.Hosts) == 0 {
			return nil, fmt.Errorf("rules[%d]: hosts cannot be empty; leave the key out to cover every host", i)
		}

		for j, host := range rule.Hosts {
			normalized := normalizeRedirectHost(host)
			if !validDynamicDomain(normalized) {
				return nil, fmt.Errorf("rules[%d].hosts[%d]: %q is not a valid host name (exact names only: no wildcard, address or port)", i, j, host)
			}

			indexes := hostRules[normalized]
			if len(indexes) == 0 || indexes[len(indexes)-1] != i {
				hostRules[normalized] = append(indexes, i)
			}
		}
	}

	if len(everyHost) > 0 {
		compiled.everyHost = newNetworkSet(everyHost)
	}

	compiled.hostCount = len(hostRules)
	if len(hostRules) > 0 {
		compiled.byHost = compileHostSets(hostRules, networks)
	}

	return compiled, nil
}

// compileHostSets gives every host the sets of the rules naming it.
//
// Each rule is compiled once. A host named by a single rule points at that
// rule's set. A host named by several rules gets one set holding their union,
// so its lookup stays a single binary search -- but a union is a copy, and
// hosts naming different combinations of large rules would multiply the
// networks into hundreds of megabytes. So unions draw on a budget of
// MaxDenyRulesNetworks networks; once it is spent, a combination keeps the
// list of its rules' sets and a lookup searches each. A union is charged the
// networks it is built from, not the ranges left after merging: building it
// costs those, whatever they merge into.
//
// The budget goes to the combinations of the most rules first, since a
// fallback costs them the most searches per request. Only the first is sure
// to fit; a host named by tens of thousands of rules after the budget is
// spent pays as many searches.
func compileHostSets(hostRules map[string][]int, networks [][]netip.Prefix) map[string][]*networkSet {
	ruleSets := make([]*networkSet, len(networks))
	ruleSet := func(i int) *networkSet {
		if ruleSets[i] == nil {
			ruleSets[i] = newNetworkSet(networks[i])
		}
		return ruleSets[i]
	}

	// Group hosts by the combination of rules naming them, walked most rules
	// first, then in a fixed order so every proxy in a fleet spends the budget
	// the same way.
	combinations := map[string][]int{}
	for _, indexes := range hostRules {
		combinations[denyRuleSetKey(indexes)] = indexes
	}

	keys := slices.Collect(maps.Keys(combinations))
	slices.SortFunc(keys, func(a, b string) int {
		if c := cmp.Compare(len(combinations[b]), len(combinations[a])); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})

	budget := MaxDenyRulesNetworks
	setsByKey := make(map[string][]*networkSet, len(combinations))

	for _, key := range keys {
		indexes := combinations[key]

		sets := make([]*networkSet, 0, len(indexes))
		for _, i := range indexes {
			sets = append(sets, ruleSet(i))
		}

		if len(sets) > 1 {
			size := 0
			for _, i := range indexes {
				size += len(networks[i])
			}

			if size <= budget {
				prefixes := make([]netip.Prefix, 0, size)
				for _, i := range indexes {
					prefixes = append(prefixes, networks[i]...)
				}

				budget -= size
				sets = []*networkSet{newNetworkSet(prefixes)}
			}
		}

		setsByKey[key] = sets
	}

	byHost := make(map[string][]*networkSet, len(hostRules))
	for host, indexes := range hostRules {
		byHost[host] = setsByKey[denyRuleSetKey(indexes)]
	}

	return byHost
}

func checkDenyRulesLimits(rules []DenyRule) error {
	hosts, networks := 0, 0
	for _, rule := range rules {
		hosts += len(rule.Hosts)
		networks += len(rule.Networks)
	}

	if hosts > MaxDenyRulesHosts {
		return fmt.Errorf("the rules can name at most %d hosts across all rules, got %d", MaxDenyRulesHosts, hosts)
	}
	if networks > MaxDenyRulesNetworks {
		return fmt.Errorf("the rules can hold at most %d networks across all rules, got %d", MaxDenyRulesNetworks, networks)
	}

	return nil
}

func parseDenyRuleNetworks(i int, rule DenyRule) ([]netip.Prefix, error) {
	if len(rule.Networks) == 0 {
		return nil, fmt.Errorf("rules[%d]: networks cannot be empty", i)
	}

	prefixes := make([]netip.Prefix, 0, len(rule.Networks))
	for j, entry := range rule.Networks {
		prefix, err := parseIPPrefix(entry)
		if err != nil {
			return nil, fmt.Errorf("rules[%d].networks[%d]: %s", i, j, err)
		}

		// A default route refuses the whole family: almost certainly a mistake
		// in whatever generated the list, and a total outage if it is not caught.
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("rules[%d].networks[%d]: %q would deny every address", i, j, entry)
		}

		prefixes = append(prefixes, prefix)
	}

	return prefixes, nil
}

// denyRuleSetKey names a combination of rules, so hosts named by exactly the
// same rules share one compiled set.
func denyRuleSetKey(indexes []int) string {
	var key strings.Builder
	for _, i := range indexes {
		key.WriteString(strconv.Itoa(i))
		key.WriteByte(',')
	}

	return key.String()
}
