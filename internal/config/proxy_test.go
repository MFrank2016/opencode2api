package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveProxyFilesRejectsEmptyProxyFileWithoutExplicitProxies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxies.txt")
	if err := os.WriteFile(path, []byte("\n# only a comment\n; another\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ProxyFile: "proxies.txt"}
	err := resolveProxyFiles(filepath.Join(dir, "config.json"), &cfg)
	if err == nil {
		t.Fatal("resolveProxyFiles succeeded, want an error for an empty proxy file")
	}
	if !strings.Contains(err.Error(), "contains no proxies") {
		t.Fatalf("error = %q, want it to mention the empty proxy file", err)
	}
	if len(cfg.effectiveProxies) != 0 {
		t.Fatalf("effective proxies = %v, want none", cfg.effectiveProxies)
	}
}

func TestResolveProxyFilesAllowsEmptyProxyFileWithExplicitProxies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxies.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ProxyFile: path, Proxies: []string{"direct"}}
	if err := resolveProxyFiles(filepath.Join(dir, "config.json"), &cfg); err != nil {
		t.Fatalf("resolveProxyFiles error = %v, want explicit proxies to remain valid", err)
	}
	if len(cfg.effectiveProxies) != 1 || cfg.effectiveProxies[0] != "direct" {
		t.Fatalf("effective proxies = %v, want [direct]", cfg.effectiveProxies)
	}
}

func TestResolveProxyFilesDefaultsToDirectWithoutProxyFileOrProxies(t *testing.T) {
	cfg := Config{}
	if err := resolveProxyFiles("/tmp/config.json", &cfg); err != nil {
		t.Fatalf("resolveProxyFiles error = %v", err)
	}
	if len(cfg.effectiveProxies) != 1 || cfg.effectiveProxies[0] != "direct" {
		t.Fatalf("effective proxies = %v, want [direct]", cfg.effectiveProxies)
	}
}

func TestResolveProxyFilesStillReportsMissingFile(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{ProxyFile: "missing.txt"}
	err := resolveProxyFiles(filepath.Join(dir, "config.json"), &cfg)
	if err == nil || !strings.Contains(err.Error(), "load proxy file") {
		t.Fatalf("error = %v, want a load proxy file error", err)
	}
}

func TestAnonymousActivePoolConfigDefaultsFalse(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "omitted", input: `{}`, want: false},
		{name: "false", input: `{"performance":{"anonymous_active_pool":false}}`, want: false},
		{name: "true", input: `{"performance":{"anonymous_active_pool":true}}`, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			if err := json.Unmarshal([]byte(tc.input), &cfg); err != nil {
				t.Fatal(err)
			}
			if got := cfg.Performance.AnonymousActivePool; got != tc.want {
				t.Fatalf("anonymous_active_pool = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestValidateLogFilePathProtectsExitState(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "config.json")
	cfg := Config{Logging: LoggingConfig{FilePath: base + ".exits.json"}}
	if err := cfg.validateLogFilePath(base); err == nil {
		t.Fatal("validateLogFilePath accepted the anonymous exit state file")
	}
}
