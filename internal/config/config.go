// Package config contains the process settings: ports, directories and the
// few environment switches the server reads at startup.
package config

import (
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Port                int
	Host                string
	ConfigPath          string
	MetadataPath        string
	RouterBasePath      string
	ClientPath          string
	ClientProxyURL      string
	ClientProxyBasePath string
	ClientStaticPath    string
	Source              string
	JWTSecret           string
	Auth                Auth
	// MaxFailedEpisodeChecks is MAX_FAILED_EPISODE_CHECKS (Server.js:119):
	// failed episode checks before a podcast's auto-download is switched off;
	// 0 never switches it off.
	MaxFailedEpisodeChecks int
	// PodcastFeedTimeout is PODCAST_DOWNLOAD_TIMEOUT (Server.js:118) in
	// milliseconds, bounding RSS feed fetches; defaults to 60s.
	PodcastFeedTimeout time.Duration
}

// Auth is the token lifetime and login rate-limit environment. The zero value
// means "not loaded"; DefaultAuth is what an empty environment gives.
type Auth struct {
	AccessTTL, RefreshTTL, RefreshGrace time.Duration
	RateMax                             int // 0 disables the limit
	RateWindow                          time.Duration
	RateMessage                         string
}

// DefaultAuth is the upstream default of every Auth setting.
func DefaultAuth() Auth {
	return Auth{AccessTTL: time.Hour, RefreshTTL: 30 * 24 * time.Hour, RefreshGrace: 10 * time.Minute, RateMax: 40, RateWindow: 10 * time.Minute, RateMessage: "Too many authentication requests"}
}

// authFromEnv reads ACCESS_TOKEN_EXPIRY, REFRESH_TOKEN_EXPIRY,
// REFRESH_TOKEN_GRACE_PERIOD (seconds) and RATE_LIMIT_AUTH_MAX, _WINDOW (ms),
// _MESSAGE; an unset, invalid or (but for RATE_LIMIT_AUTH_MAX) non-positive value
// keeps the default.
func authFromEnv() Auth {
	a := DefaultAuth()
	a.AccessTTL = envSeconds("ACCESS_TOKEN_EXPIRY", a.AccessTTL)
	a.RefreshTTL = envSeconds("REFRESH_TOKEN_EXPIRY", a.RefreshTTL)
	a.RefreshGrace = envSeconds("REFRESH_TOKEN_GRACE_PERIOD", a.RefreshGrace)
	a.RateMax = envInt("RATE_LIMIT_AUTH_MAX", a.RateMax, true)
	a.RateWindow = time.Duration(envInt("RATE_LIMIT_AUTH_WINDOW", int(a.RateWindow/time.Millisecond), false)) * time.Millisecond
	if value := os.Getenv("RATE_LIMIT_AUTH_MESSAGE"); value != "" {
		a.RateMessage = value
	}
	return a
}

func envSeconds(name string, fallback time.Duration) time.Duration {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return fallback
	}
	return time.Duration(value) * time.Second
}

func envInt(name string, fallback int, allowZero bool) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value < 0 || (value == 0 && !allowZero) {
		return fallback
	}
	return value
}

// LoadArgs applies the command line options supported by index.js over the
// corresponding environment defaults. The short and long option forms are
// accepted for compatibility with the production launcher.
func LoadArgs(args []string) (Config, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return Config{}, fmt.Errorf("get working directory: %w", err)
	}
	portDefault := 3333
	if raw := strings.TrimSpace(os.Getenv("PORT")); raw != "" {
		portDefault, err = strconv.Atoi(raw)
		if err != nil || portDefault < 1 || portDefault > 65535 {
			return Config{}, fmt.Errorf("invalid PORT %q", raw)
		}
	}
	configPathDefault := envOr("CONFIG_PATH", filepath.Join(cwd, "config"))
	metadataPathDefault := envOr("METADATA_PATH", filepath.Join(cwd, "metadata"))
	hostDefault := strings.TrimSpace(os.Getenv("HOST"))
	sourceDefault := envOr("SOURCE", "debian")
	var configPath, metadataPath, host, source string
	var port int
	fs := flag.NewFlagSet("audiobookshelf-go", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&configPath, "config", configPathDefault, "configuration directory")
	fs.StringVar(&configPath, "c", configPathDefault, "configuration directory")
	fs.StringVar(&metadataPath, "metadata", metadataPathDefault, "metadata directory")
	fs.StringVar(&metadataPath, "m", metadataPathDefault, "metadata directory")
	fs.IntVar(&port, "port", portDefault, "HTTP port")
	fs.IntVar(&port, "p", portDefault, "HTTP port")
	fs.StringVar(&host, "host", hostDefault, "HTTP bind host")
	fs.StringVar(&host, "h", hostDefault, "HTTP bind host")
	fs.StringVar(&source, "source", sourceDefault, "runtime source label")
	fs.StringVar(&source, "s", sourceDefault, "runtime source label")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() != 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if port < 1 || port > 65535 {
		return Config{}, fmt.Errorf("invalid port %d", port)
	}
	configPath, err = filepath.Abs(filepath.Clean(configPath))
	if err != nil {
		return Config{}, fmt.Errorf("resolve CONFIG_PATH: %w", err)
	}
	metadataPath, err = filepath.Abs(filepath.Clean(metadataPath))
	if err != nil {
		return Config{}, fmt.Errorf("resolve METADATA_PATH: %w", err)
	}
	basePath, basePathSet := os.LookupEnv("ROUTER_BASE_PATH")
	if !basePathSet {
		basePath = "/audiobookshelf"
	}
	base := normalizeBasePath(basePath)
	clientProxyBase := ""
	if basePathSet {
		clientProxyBase = base
	}
	clientProxyURL := strings.TrimSpace(os.Getenv("ABS_GO_CLIENT_PROXY_URL"))
	if clientProxyURL != "" {
		u, parseErr := url.Parse(clientProxyURL)
		if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("invalid ABS_GO_CLIENT_PROXY_URL %q", clientProxyURL)
		}
	}
	clientPath, clientPathSet := os.LookupEnv("ABS_GO_CLIENT_PATH")
	if !clientPathSet || strings.TrimSpace(clientPath) == "" {
		clientPath = filepath.Join(cwd, "client", "dist")
		if _, statErr := os.Stat(clientPath); statErr != nil {
			clientPath = filepath.Join(cwd, "..", "client", "dist")
		}
	}
	clientPath, err = filepath.Abs(filepath.Clean(clientPath))
	if err != nil {
		return Config{}, fmt.Errorf("resolve ABS_GO_CLIENT_PATH: %w", err)
	}
	clientStaticPath := ""
	if reactDir := strings.TrimSpace(os.Getenv("REACT_CLIENT_PATH")); reactDir != "" {
		candidate := filepath.Join(reactDir, ".next", "static")
		if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
			clientStaticPath = candidate
		}
	}
	return Config{
		Port: port, Host: strings.TrimSpace(host),
		ConfigPath: configPath, MetadataPath: metadataPath,
		RouterBasePath: base, ClientPath: clientPath,
		ClientProxyURL: clientProxyURL, ClientProxyBasePath: clientProxyBase,
		ClientStaticPath: clientStaticPath,
		Source:           source,
		JWTSecret:        os.Getenv("JWT_SECRET_KEY"), Auth: authFromEnv(),
		MaxFailedEpisodeChecks: envInt("MAX_FAILED_EPISODE_CHECKS", 24, true),
		PodcastFeedTimeout:     time.Duration(envInt("PODCAST_DOWNLOAD_TIMEOUT", 60_000, false)) * time.Millisecond,
	}, nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func normalizeBasePath(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value == "/" {
		return ""
	}
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	return strings.TrimSuffix(value, "/")
}

// Dirs are the folders under MetadataPath. Their names are the TS server's
// (rollback reads them), so they are contract; every package that touches one
// asks here, so backup, restore and the writers cannot disagree.
type Dirs struct {
	Items      string // items/<id>: item metadata and covers
	Authors    string // authors/<id>.<ext>: author images
	Cache      string // purgeable caches
	CoverCache string // cache/covers: resized item covers
	ImageCache string // cache/images: resized author images
	ItemCache  string // cache/items/<id>: per-item cache
	Streams    string // streams/<sessionID>: HLS output
	Backups    string // default backup folder
	Logs       string // daily, scan and crash logs
}

// Dirs resolves the layout under MetadataPath.
func (c Config) Dirs() Dirs {
	m := c.MetadataPath
	cache := filepath.Join(m, "cache")
	return Dirs{
		Items: filepath.Join(m, "items"), Authors: filepath.Join(m, "authors"), Cache: cache,
		CoverCache: filepath.Join(cache, "covers"), ImageCache: filepath.Join(cache, "images"), ItemCache: filepath.Join(cache, "items"),
		Streams: filepath.Join(m, "streams"), Backups: filepath.Join(m, "backups"), Logs: filepath.Join(m, "logs"),
	}
}

// String formats Config with JWTSecret redacted so %v and %+v cannot leak it.
func (c Config) String() string {
	type plain Config
	p := plain(c)
	if p.JWTSecret != "" {
		p.JWTSecret = "[REDACTED]"
	}
	return fmt.Sprintf("%+v", p)
}
