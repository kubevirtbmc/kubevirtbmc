package util

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const redactedTraceValue = "<REDACTED>"

var bmcTraceMutex sync.Mutex

type bmcTraceEntry struct {
	Timestamp string   `json:"timestamp"`
	Protocol  string   `json:"protocol"`
	Namespace string   `json:"namespace"`
	Command   []string `json:"command"`
	Stdout    string   `json:"stdout,omitempty"`
	Stderr    string   `json:"stderr,omitempty"`
	Error     string   `json:"error,omitempty"`
}

func redactTraceText(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, redactedTraceValue)
		}
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(line[:colon]))
		switch name {
		case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-auth-token":
			lines[i] = line[:colon] + ": " + redactedTraceValue
		}
	}
	return strings.Join(lines, "\n")
}

func redactTraceJSONBody(body string, secrets ...string) string {
	var value any
	if err := json.Unmarshal([]byte(body), &value); err != nil {
		return redactTraceText(body, secrets...)
	}
	redactTraceJSONValue(value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return redactTraceText(body, secrets...)
	}
	return redactTraceText(string(encoded), secrets...)
}

func redactTraceJSONValue(value any) {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			normalized := strings.ToLower(key)
			if strings.Contains(normalized, "password") || strings.Contains(normalized, "token") ||
				strings.Contains(normalized, "secret") || normalized == "authorization" {
				value[key] = redactedTraceValue
				continue
			}
			redactTraceJSONValue(child)
		}
	case []any:
		for _, child := range value {
			redactTraceJSONValue(child)
		}
	}
}

func redfishTraceCommand(r RedfishRequest, url string) []string {
	command := []string{"curl", "--connect-timeout", "5", "--max-time", "15", "-i", "-L", "-X", r.Method}
	if r.XAuthToken != "" {
		command = append(command, "-H", "X-Auth-Token: "+redactedTraceValue)
	} else if r.Username != "" && r.Password != "" {
		command = append(command, "-u", r.Username+":"+redactedTraceValue)
	}
	if r.Body != "" {
		command = append(command, "-H", "Content-Type: application/json", "-d", redactTraceJSONBody(r.Body, r.Password, r.XAuthToken))
	}
	return append(command, url)
}

func ipmiTraceCommand(r IPMIRequest) []string {
	command := BuildIPMICommand(r)
	for i, arg := range command {
		if arg == "-P" && i+1 < len(command) {
			command[i+1] = redactedTraceValue
			break
		}
	}
	return command
}

func bmcTraceRoot() string {
	if root := os.Getenv("E2E_ARTIFACT_DIR"); root != "" {
		return root
	}
	// Go tests run in the package directory, so anchor the default to the
	// repository root rather than the caller's working directory.
	_, filename, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(filename), "..", "..", "artifacts")
}

func appendBMCTrace(protocol, namespace string, command []string, stdout, stderr string, callErr error, secrets ...string) error {
	entry := bmcTraceEntry{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Protocol:  protocol,
		Namespace: namespace,
		Command:   command,
		Stdout:    redactTraceText(stdout, secrets...),
		Stderr:    redactTraceText(stderr, secrets...),
	}
	if callErr != nil {
		entry.Error = redactTraceText(callErr.Error(), secrets...)
	}

	path := filepath.Join(bmcTraceRoot(), "bmc-traces", protocol+".jsonl")
	bmcTraceMutex.Lock()
	defer bmcTraceMutex.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create BMC trace directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open BMC trace: %w", err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(entry); err != nil {
		_ = file.Close()
		return fmt.Errorf("write BMC trace: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close BMC trace: %w", err)
	}
	return nil
}
