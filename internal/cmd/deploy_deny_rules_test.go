package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/basecamp/kamal-proxy/internal/server"
)

func testDenyRulesFile(t *testing.T, document string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "deny_rules.json")
	require.NoError(t, os.WriteFile(path, []byte(document), 0600))

	return path
}

func testDeployPreRun(t *testing.T, args ...string) (*deployCommand, error) {
	t.Helper()

	cmd := newDeployCommand()
	require.NoError(t, cmd.cmd.Flags().Parse(append([]string{"--target=web:3000"}, args...)))

	return cmd, cmd.preRun(cmd.cmd, []string{"test-service"})
}

func TestDeployCommand_DenyRulesFileReadsTheRules(t *testing.T) {
	path := testDenyRulesFile(t, `{
	  "rules": [
	    { "hosts": ["shop.example", "www.shop.example"], "networks": ["203.0.113.0/24", "2001:db8:1::/48"] },
	    { "networks": ["198.51.100.7"] }
	  ]
	}`)

	cmd, err := testDeployPreRun(t, "--deny-rules-file="+path)
	require.NoError(t, err)

	assert.Equal(t, []server.DenyRule{
		{Hosts: []string{"shop.example", "www.shop.example"}, Networks: []string{"203.0.113.0/24", "2001:db8:1::/48"}},
		{Networks: []string{"198.51.100.7"}},
	}, cmd.args.ServiceOptions.DenyRules)
}

func TestDeployCommand_DenyRulesFileUnsetSendsNoRules(t *testing.T) {
	cmd, err := testDeployPreRun(t)
	require.NoError(t, err)
	assert.Nil(t, cmd.args.ServiceOptions.DenyRules)

	cmd, err = testDeployPreRun(t, "--deny-rules-file="+testDenyRulesFile(t, `{"rules": []}`))
	require.NoError(t, err)
	assert.Empty(t, cmd.args.ServiceOptions.DenyRules)
}

func TestDeployCommand_DenyRulesFileErrors(t *testing.T) {
	tests := []struct {
		name     string
		document string
		expected string
	}{
		{"no rules key", `{}`, `"rules" is required`},
		{"empty hosts", `{"rules": [{"hosts": [], "networks": ["203.0.113.0/24"]}]}`, "rules[0]: hosts cannot be empty"},
		{"empty networks", `{"rules": [{"hosts": ["shop.example"], "networks": []}]}`, "rules[0]: networks cannot be empty"},
		{"an unknown key", `{"rules": [{"host": ["shop.example"], "networks": ["203.0.113.0/24"]}]}`, `rules[0]: unknown key "host"`},
		{"an invalid host", `{"rules": [{"hosts": ["shop.example", "-bad-.example"], "networks": ["203.0.113.0/24"]}]}`, `rules[0].hosts[1]: "-bad-.example"`},
		{"an invalid network", `{"rules": [{"networks": ["203.0.113.0/24"]}, {"networks": ["203.0.113.300"]}]}`, `rules[1].networks[0]: "203.0.113.300"`},
		{"a default route", `{"rules": [{"networks": ["::/0"]}]}`, `rules[0].networks[0]: "::/0" would deny every address`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := testDenyRulesFile(t, tt.document)

			_, err := testDeployPreRun(t, "--deny-rules-file="+path)

			require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
			assert.ErrorContains(t, err, "deny-rules-file "+path+": "+tt.expected)
		})
	}
}

func TestDeployCommand_DenyRulesFileMissing(t *testing.T) {
	_, err := testDeployPreRun(t, "--deny-rules-file="+filepath.Join(t.TempDir(), "missing.json"))

	require.ErrorIs(t, err, os.ErrNotExist)
	assert.ErrorContains(t, err, "deny-rules-file")
}

func TestDeployCommand_DenyRulesFileTiesToTheOtherOptions(t *testing.T) {
	path := testDenyRulesFile(t, `{"rules": [{"hosts": ["shop.example"], "networks": ["203.0.113.0/24"]}]}`)

	tests := []struct {
		name     string
		args     []string
		expected string
	}{
		{"client-ip-header without trusted-proxy is rejected", []string{"--client-ip-header=CF-Connecting-IP"}, "requires trusted-proxy"},
		{"trusted-proxy is accepted on its own", []string{"--trusted-proxy=10.0.0.0/8"}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := testDeployPreRun(t, append([]string{"--deny-rules-file=" + path}, tt.args...)...)

			if tt.expected == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
			assert.ErrorContains(t, err, tt.expected)
		})
	}
}
