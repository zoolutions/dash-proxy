package cmd

import (
	"bytes"
	"encoding/gob"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/basecamp/kamal-proxy/internal/server"
)

func TestDeployCommand_CompressionFlags(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		expected      server.CompressionOptions
		expectedError string
	}{
		{
			name:     "no flags leaves compression off",
			args:     []string{"--target=web:3000"},
			expected: server.CompressionOptions{},
		},
		{
			name: "encodings keep the order they were given",
			args: []string{"--target=web:3000", "--compress=zstd,br,gzip"},
			expected: server.CompressionOptions{
				Encodings: []string{"zstd", "br", "gzip"},
			},
		},
		{
			name: "repeating the flag accumulates",
			args: []string{"--target=web:3000", "--compress=gzip", "--compress=br"},
			expected: server.CompressionOptions{
				Encodings: []string{"gzip", "br"},
			},
		},
		{
			name: "minimum length and content types",
			args: []string{"--target=web:3000", "--compress=gzip", "--compress-min-length=2048",
				"--compress-content-type=text/*,application/json"},
			expected: server.CompressionOptions{
				Encodings:    []string{"gzip"},
				MinLength:    2048,
				ContentTypes: []string{"text/*", "application/json"},
			},
		},
		{
			name: "jitter left at its default stays zero, which means the default",
			args: []string{"--target=web:3000", "--compress=gzip"},
			expected: server.CompressionOptions{
				Encodings: []string{"gzip"},
			},
		},
		{
			name: "jitter set",
			args: []string{"--target=web:3000", "--compress=gzip", "--compress-jitter=64"},
			expected: server.CompressionOptions{
				Encodings: []string{"gzip"},
				Jitter:    64,
			},
		},
		{
			name: "jitter zero switches padding off",
			args: []string{"--target=web:3000", "--compress=gzip", "--compress-jitter=0"},
			expected: server.CompressionOptions{
				Encodings: []string{"gzip"},
				Jitter:    server.CompressionJitterDisabled,
			},
		},
		{
			name: "disable on auth",
			args: []string{"--target=web:3000", "--compress=gzip", "--compress-disable-on-auth"},
			expected: server.CompressionOptions{
				Encodings:     []string{"gzip"},
				DisableOnAuth: true,
			},
		},
		{
			name:          "negative jitter",
			args:          []string{"--target=web:3000", "--compress=gzip", "--compress-jitter=-1"},
			expectedError: "compress-jitter cannot be negative",
		},
		{
			name:          "jitter over the maximum",
			args:          []string{"--target=web:3000", "--compress=gzip", "--compress-jitter=4096"},
			expectedError: "compress-jitter cannot exceed",
		},
		{
			name:          "jitter without compression",
			args:          []string{"--target=web:3000", "--compress-jitter=16"},
			expectedError: "compress-jitter requires compress",
		},
		{
			name:          "disable on auth without compression",
			args:          []string{"--target=web:3000", "--compress-disable-on-auth"},
			expectedError: "compress-disable-on-auth requires compress",
		},
		{
			name:          "unsupported encoding",
			args:          []string{"--target=web:3000", "--compress=deflate"},
			expectedError: `compress must be one of gzip, br, zstd, got "deflate"`,
		},
		{
			name:          "minimum length without compression",
			args:          []string{"--target=web:3000", "--compress-min-length=2048"},
			expectedError: "compress-min-length requires compress",
		},
		{
			name:          "content types without compression",
			args:          []string{"--target=web:3000", "--compress-content-type=text/html"},
			expectedError: "compress-content-type requires compress",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newDeployCommand()
			require.NoError(t, cmd.cmd.Flags().Parse(tt.args))

			err := cmd.preRun(cmd.cmd, []string{"test-service"})

			if tt.expectedError != "" {
				require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
				require.ErrorContains(t, err, tt.expectedError)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, cmd.args.ServiceOptions.Compression)
		})
	}
}

// Deploy arguments cross the RPC socket as gob, which drops zero values: the
// "padding off" setting has to be something other than zero to survive the trip.
func TestDeployCommand_CompressionGuardSurvivesTheRPCEncoding(t *testing.T) {
	cmd := newDeployCommand()
	require.NoError(t, cmd.cmd.Flags().Parse([]string{"--target=web:3000", "--compress=gzip", "--compress-jitter=0", "--compress-disable-on-auth"}))
	require.NoError(t, cmd.preRun(cmd.cmd, []string{"test-service"}))

	var encoded bytes.Buffer
	require.NoError(t, gob.NewEncoder(&encoded).Encode(cmd.args))

	var decoded server.DeployArgs
	require.NoError(t, gob.NewDecoder(&encoded).Decode(&decoded))

	assert.Equal(t, server.CompressionJitterDisabled, decoded.ServiceOptions.Compression.Jitter)
	assert.True(t, decoded.ServiceOptions.Compression.DisableOnAuth)
}
