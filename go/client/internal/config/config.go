// Package config reads .agent.json files for authentication credentials
// and API configuration. The agent config file is the shared credential
// store used by all client tools (memory-sync, discuss, etc.).
package config

import (
    "encoding/json"
    "fmt"
    "net"
    "net/url"
    "os"
)

// AgentConfig holds the fields from .agent.json.
type AgentConfig struct {
    Agent      string `json:"agent"`
    Passphrase string `json:"passphrase"`
    APIURL     string `json:"api_url"`
    WorkDir    string `json:"work_dir"`
    // SyncDirs lists the folders (absolute paths) that memory-sync may use
    // for the note sync mappings set on the server. Empty allows none.
    SyncDirs []string `json:"sync_dirs"`
}

// Load reads and parses an .agent.json file from the given path.
// Returns an error if the file can't be read or is missing required fields.
func Load(path string) (*AgentConfig, error) {
    data, err := os.ReadFile(path)
    if err != nil {
        return nil, fmt.Errorf("failed to read config file %s: %w", path, err)
    }

    var cfg AgentConfig
    if err := json.Unmarshal(data, &cfg); err != nil {
        return nil, fmt.Errorf("failed to parse config file %s: %w", path, err)
    }

    if cfg.Agent == "" || cfg.Passphrase == "" || cfg.APIURL == "" {
        return nil, fmt.Errorf(".agent.json must contain: agent, passphrase, api_url")
    }

    return &cfg, nil
}

// CheckAPIURL refuses an api_url that would send the passphrase and the
// session token in clear text. It must be https, except to a loopback host
// (localhost, 127.0.0.0/8, ::1), where plain http never leaves the machine:
// a local dev server or a test server.
func CheckAPIURL(apiURL string) error {
    u, err := url.Parse(apiURL)
    if err != nil {
        return fmt.Errorf("api_url %q: %w", apiURL, err)
    }
    switch u.Scheme {
    case "https":
        if u.Host == "" {
            return fmt.Errorf("api_url %q has no host", apiURL)
        }
        return nil
    case "http":
        host := u.Hostname()
        if host == "localhost" {
            return nil
        }
        // ParseIP returns nil for a name, so only a literal loopback
        // address passes. A name other than localhost could resolve to
        // anything.
        if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
            return nil
        }
        return fmt.Errorf("api_url %q must use https (plain http is allowed only to localhost)", apiURL)
    default:
        return fmt.Errorf("api_url %q must be an https URL", apiURL)
    }
}
