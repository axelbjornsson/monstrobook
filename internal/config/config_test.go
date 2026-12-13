package config

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadRouterBasePathAndPort(t *testing.T) {
	tests := []struct {
		name, base, port string
		setBase          bool
		wantBase         string
		wantPort         int
		wantErr          bool
	}{
		{name: "upstream default", port: "", wantBase: "/audiobookshelf", wantPort: 3333},
		{name: "explicit empty", base: "", setBase: true, port: "", wantBase: "", wantPort: 3333},
		{name: "nested path", base: " /media/abs ", setBase: true, port: "4444", wantBase: "/media/abs", wantPort: 4444},
		{name: "remove one trailing slash", base: "media/abs///", setBase: true, port: "1234", wantBase: "/media/abs//", wantPort: 1234},
		{name: "multiple root slashes", base: "///", setBase: true, port: "3333", wantBase: "//", wantPort: 3333},
		{name: "invalid port", base: "", setBase: true, port: "nope", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PORT", tc.port)
			if tc.setBase {
				t.Setenv("ROUTER_BASE_PATH", tc.base)
			} else {
				// t.Setenv registers the restore; Unsetenv then makes it absent.
				t.Setenv("ROUTER_BASE_PATH", "")
				if err := os.Unsetenv("ROUTER_BASE_PATH"); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := LoadArgs(nil)
			if tc.wantErr {
				if err == nil {
					t.Fatal("Load() error = nil, want invalid-port error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.RouterBasePath != tc.wantBase || cfg.Port != tc.wantPort {
				t.Fatalf("Load() base=%q port=%d, want base=%q port=%d", cfg.RouterBasePath, cfg.Port, tc.wantBase, tc.wantPort)
			}
		})
	}
}

// Expected values are hand-derived from normalizeBasePath in server/Server.js:55-63
// (trim, "" and "/" mean none, add one leading slash, drop one trailing slash).
func TestNormalizeBasePath(t *testing.T) {
	for input, want := range map[string]string{
		"": "", "/": "", "   ": "", "media///": "/media//",
		" /nested/path/// ": "/nested/path//", "already/": "/already",
	} {
		if got := normalizeBasePath(input); got != want {
			t.Errorf("normalizeBasePath(%q)=%q, want %q", input, got, want)
		}
	}
}

func TestLoadArgsOverridesEnvironment(t *testing.T) {
	t.Setenv("CONFIG_PATH", "/env/config")
	t.Setenv("METADATA_PATH", "/env/metadata")
	t.Setenv("PORT", "3333")
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("SOURCE", "env-source")
	cfg, err := LoadArgs([]string{"-c", "/cli/config", "--metadata=/cli/metadata", "-p", "4555", "--host", "0.0.0.0", "-s", "cli-source"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigPath != "/cli/config" || cfg.MetadataPath != "/cli/metadata" || cfg.Port != 4555 || cfg.Host != "0.0.0.0" || cfg.Source != "cli-source" {
		t.Fatalf("unexpected CLI config: %#v", cfg)
	}
}

func TestConfigStringRedactsJWTSecret(t *testing.T) {
	const secret = "super-secret-jwt-key-value"
	cfg := Config{Port: 3333, Host: "127.0.0.1", JWTSecret: secret}
	for _, formatted := range []string{fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg)} {
		if strings.Contains(formatted, secret) {
			t.Fatalf("formatted Config leaked JWTSecret: %s", formatted)
		}
		if !strings.Contains(formatted, "JWTSecret:[REDACTED]") {
			t.Fatalf("expected [REDACTED] in %s", formatted)
		}
	}

	empty := Config{Port: 3333}
	if s := fmt.Sprintf("%+v", empty); strings.Contains(s, "[REDACTED]") {
		t.Fatalf("empty JWTSecret should not be marked redacted: %s", s)
	}
}

func TestLoadPodcastFeedTimeout(t *testing.T) {
	tests := []struct {
		name string
		val  string
		want time.Duration
	}{
		{name: "default", val: "", want: 60 * time.Second},
		{name: "custom ms", val: "90000", want: 90 * time.Second},
		{name: "zero falls back", val: "0", want: 60 * time.Second},
		{name: "negative falls back", val: "-100", want: 60 * time.Second},
		{name: "invalid falls back", val: "nope", want: 60 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PODCAST_DOWNLOAD_TIMEOUT", tc.val)
			cfg, err := LoadArgs(nil)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.PodcastFeedTimeout != tc.want {
				t.Fatalf("PodcastFeedTimeout = %v, want %v", cfg.PodcastFeedTimeout, tc.want)
			}
		})
	}
}

func TestAuthFromEnv(t *testing.T) {
	defaults := DefaultAuth()
	clearAuthEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"ACCESS_TOKEN_EXPIRY",
			"REFRESH_TOKEN_EXPIRY",
			"REFRESH_TOKEN_GRACE_PERIOD",
			"RATE_LIMIT_AUTH_MAX",
			"RATE_LIMIT_AUTH_WINDOW",
			"RATE_LIMIT_AUTH_MESSAGE",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("defaults", func(t *testing.T) {
		clearAuthEnv(t)
		if got := authFromEnv(); got != defaults {
			t.Fatalf("authFromEnv() = %+v, want %+v", got, defaults)
		}
	})

	t.Run("negative zero and invalid TTLs fall back to defaults", func(t *testing.T) {
		for _, bad := range []string{"-60", "0", "abc"} {
			clearAuthEnv(t)
			t.Setenv("ACCESS_TOKEN_EXPIRY", bad)
			t.Setenv("REFRESH_TOKEN_EXPIRY", bad)
			t.Setenv("REFRESH_TOKEN_GRACE_PERIOD", bad)
			got := authFromEnv()
			if got.AccessTTL != defaults.AccessTTL || got.RefreshTTL != defaults.RefreshTTL || got.RefreshGrace != defaults.RefreshGrace {
				t.Fatalf("bad=%q: got %+v, want default TTLs %+v", bad, got, defaults)
			}
		}
	})

	t.Run("valid overrides", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("ACCESS_TOKEN_EXPIRY", "120")
		t.Setenv("REFRESH_TOKEN_EXPIRY", "3600")
		t.Setenv("REFRESH_TOKEN_GRACE_PERIOD", "30")
		t.Setenv("RATE_LIMIT_AUTH_MAX", "0")
		t.Setenv("RATE_LIMIT_AUTH_WINDOW", "5000")
		t.Setenv("RATE_LIMIT_AUTH_MESSAGE", "slow down")
		got := authFromEnv()
		want := Auth{
			AccessTTL:    120 * time.Second,
			RefreshTTL:   3600 * time.Second,
			RefreshGrace: 30 * time.Second,
			RateMax:      0,
			RateWindow:   5 * time.Second,
			RateMessage:  "slow down",
		}
		if got != want {
			t.Fatalf("authFromEnv() = %+v, want %+v", got, want)
		}
	})
}

func TestClientProxyURL(t *testing.T) {
	t.Run("valid with and without router base path", func(t *testing.T) {
		t.Setenv("ABS_GO_CLIENT_PROXY_URL", " http://localhost:3000 ")
		t.Setenv("ROUTER_BASE_PATH", "")
		if err := os.Unsetenv("ROUTER_BASE_PATH"); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadArgs(nil)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ClientProxyURL != "http://localhost:3000" || cfg.ClientProxyBasePath != "" {
			t.Fatalf("got url=%q base=%q", cfg.ClientProxyURL, cfg.ClientProxyBasePath)
		}

		t.Setenv("ABS_GO_CLIENT_PROXY_URL", "https://ui.example.com")
		t.Setenv("ROUTER_BASE_PATH", "/abs")
		cfg, err = LoadArgs(nil)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ClientProxyURL != "https://ui.example.com" || cfg.ClientProxyBasePath != "/abs" {
			t.Fatalf("got url=%q base=%q", cfg.ClientProxyURL, cfg.ClientProxyBasePath)
		}
	})

	for _, invalid := range []string{"ftp://localhost:3000", "http://", "not-a-url", "://bad"} {
		t.Run("invalid_"+invalid, func(t *testing.T) {
			t.Setenv("ABS_GO_CLIENT_PROXY_URL", invalid)
			if _, err := LoadArgs(nil); err == nil {
				t.Fatalf("LoadArgs() accepted invalid ABS_GO_CLIENT_PROXY_URL %q", invalid)
			}
		})
	}
}
