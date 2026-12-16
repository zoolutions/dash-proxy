package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/basecamp/kamal-proxy/internal/server"
)

func TestDeployCommand_DenySourceFlags(t *testing.T) {
	cmd, err := testDeployPreRun(t, "--deny-source=/internal/proxy/deny", "--deny-interval=1m")
	require.NoError(t, err)

	assert.Equal(t, "/internal/proxy/deny", cmd.args.ServiceOptions.DenySource)
	assert.Equal(t, time.Minute, cmd.args.ServiceOptions.DenyInterval)
}

func TestDeployCommand_DenySourceErrors(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		errorMsg string
	}{
		{"interval below the minimum", []string{"--deny-source=/deny", "--deny-interval=5s"}, "deny-interval must be at least 10s"},
		{"interval without a source", []string{"--deny-interval=1m"}, "deny-interval requires deny-source"},
		{"a source that is neither a path nor a URL", []string{"--deny-source=deny.json"}, "deny-source must be a path or an http(s) URL"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := testDeployPreRun(t, tt.args...)
			require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
			assert.ErrorContains(t, err, tt.errorMsg)
		})
	}
}
