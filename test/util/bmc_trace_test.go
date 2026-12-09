package util

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedfishTraceRedactsCredentialsAndSessionData(t *testing.T) {
	const (
		password = "test-password"
		token    = "test-session-token"
	)
	request := RedfishRequest{
		Method:     "POST",
		Username:   "admin",
		Password:   password,
		XAuthToken: token,
		Body:       `{"UserName":"admin","Password":"` + password + `","Nested":{"SessionToken":"` + token + `"}}`,
	}

	command := strings.Join(redfishTraceCommand(request, "http://bmc.example/redfish/v1/SessionService/Sessions"), " ")
	require.NotContains(t, command, password)
	require.NotContains(t, command, token)
	require.Contains(t, command, redactedTraceValue)

	response := redactTraceText("X-Auth-Token: "+token+"\nAuthorization: Bearer "+token, password, token)
	require.NotContains(t, response, token)
	require.Contains(t, response, redactedTraceValue)
}

func TestIPMITraceRedactsPassword(t *testing.T) {
	command := strings.Join(ipmiTraceCommand(IPMIRequest{
		ServiceHost: "bmc.example",
		Username:    "admin",
		Password:    "test-password",
		Args:        []string{"power", "status"},
	}), " ")
	require.NotContains(t, command, "test-password")
	require.Contains(t, command, "-P "+redactedTraceValue)
	require.Contains(t, command, "power status")
}

func TestAppendBMCTraceWritesJSONL(t *testing.T) {
	t.Setenv("E2E_ARTIFACT_DIR", t.TempDir())
	require.NoError(t, appendBMCTrace(
		"redfish",
		"default",
		[]string{"curl", "-X", "GET", "http://bmc.example/redfish/v1/Systems/1"},
		"{\"PowerState\":\"On\"}",
		"",
		nil,
	))
	require.NoError(t, appendBMCTrace(
		"ipmi",
		"default",
		[]string{"ipmitool", "power", "status"},
		"Chassis Power is on",
		"",
		nil,
	))

	for _, protocol := range []string{"redfish", "ipmi"} {
		path := filepath.Join(os.Getenv("E2E_ARTIFACT_DIR"), "bmc-traces", protocol+".jsonl")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		require.Len(t, lines, 1)
		var entry bmcTraceEntry
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &entry))
		require.Equal(t, protocol, entry.Protocol)
		require.Equal(t, "default", entry.Namespace)
		require.NotEmpty(t, entry.Command)
		require.NotEmpty(t, entry.Stdout)
		require.NotZero(t, entry.Timestamp)
	}
}
