package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const maxConfigSize = 64 << 20

type Duration time.Duration

func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("duration must be a string such as \"10s\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

type Config struct {
	Listen                 string        `json:"listen,omitempty"`
	Storage                StorageConfig `json:"storage"`
	Cache                  CacheConfig   `json:"cache,omitempty"`
	Sites                  []Site        `json:"sites"`
	ShutdownTimeout        Duration      `json:"shutdownTimeout,omitempty"`
	ReadHeaderTimeout      Duration      `json:"readHeaderTimeout,omitempty"`
	IdleTimeout            Duration      `json:"idleTimeout,omitempty"`
	MaxConcurrentUpstreams int           `json:"maxConcurrentUpstreams,omitempty"`
}

type StorageConfig struct {
	Endpoint           string `json:"endpoint,omitempty"`
	Region             string `json:"region,omitempty"`
	PathStyle          *bool  `json:"pathStyle,omitempty"`
	AccessKeyEnv       string `json:"accessKeyEnv,omitempty"`
	SecretKeyEnv       string `json:"secretKeyEnv,omitempty"`
	CredentialsFile    string `json:"credentialsFile,omitempty"`
	CredentialsProfile string `json:"credentialsProfile,omitempty"`
	CAFile             string `json:"caFile,omitempty"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify,omitempty"`
}

func (s StorageConfig) UsePathStyle() bool {
	return s.PathStyle == nil || *s.PathStyle
}

type CacheConfig struct {
	Dir            string   `json:"dir,omitempty"`
	MaxBytes       int64    `json:"maxBytes,omitempty"`
	MaxObjectBytes int64    `json:"maxObjectBytes,omitempty"`
	TTL            Duration `json:"ttl,omitempty"`
}

type Site struct {
	ID                string                       `json:"id"`
	Hosts             []string                     `json:"hosts"`
	Bucket            string                       `json:"bucket"`
	Prefix            string                       `json:"prefix,omitempty"`
	Index             string                       `json:"index,omitempty"`
	SPAFallback       string                       `json:"spaFallback,omitempty"`
	SPAFallbackAssets bool                         `json:"spaFallbackAssets,omitempty"`
	NotFoundObject    string                       `json:"notFoundObject,omitempty"`
	Headers           map[string]map[string]string `json:"headers,omitempty"`
	Redirects         map[string]string            `json:"redirects,omitempty"`
	CORS              bool                         `json:"cors,omitempty"`
	Auth              *Auth                        `json:"auth,omitempty"`
	Precompressed     bool                         `json:"precompressed,omitempty"`
	CacheTTL          *Duration                    `json:"cacheTtl,omitempty"`
}

type Auth struct {
	Type   string `json:"type"`
	Header string `json:"header,omitempty"`
}

type Snapshot struct {
	Config   Config
	exact    map[string]*Site
	wildcard map[string]*Site
}

func Load(ctx context.Context, src string, client *http.Client) (*Snapshot, error) {
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		if client == nil {
			client = &http.Client{Timeout: 15 * time.Second}
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if reqErr != nil {
			return nil, fmt.Errorf("config request: %w", reqErr)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return nil, fmt.Errorf("fetch config: %w", doErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("fetch config: status %d", resp.StatusCode)
		}
		data, err := readLimited(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		return Parse(data)
	}

	info, err := os.Stat(src)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if info.IsDir() {
		return loadDirectory(src)
	}
	data, err := readFileLimited(src)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(data)
}

func readFileLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f)
}

func loadDirectory(dir string) (*Snapshot, error) {
	cfg := &Config{}
	basePath := filepath.Join(dir, "config.json")
	if info, err := os.Lstat(basePath); err == nil {
		if info.IsDir() {
			return nil, errors.New("read config.json: is a directory")
		}
		data, err := readFileLimited(basePath)
		if err != nil {
			return nil, fmt.Errorf("read config.json: %w", err)
		}
		cfg, err = decodeConfig(data)
		if err != nil {
			return nil, fmt.Errorf("config.json: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat config.json: %w", err)
	}

	files, err := findSiteFiles(dir)
	if err != nil {
		return nil, err
	}
	for _, rel := range files {
		path := filepath.Join(dir, rel)
		data, err := readFileLimited(path)
		if err != nil {
			return nil, fmt.Errorf("read site config %q: %w", rel, err)
		}
		site, err := parseSite(data)
		if err != nil {
			return nil, fmt.Errorf("site config %q: %w", rel, err)
		}
		cfg.Sites = append(cfg.Sites, site)
	}
	return Compile(cfg)
}

func findSiteFiles(dir string) ([]string, error) {
	var files []string
	collect := func(relDir string) error {
		entries, err := os.ReadDir(filepath.Join(dir, relDir))
		if err != nil {
			return fmt.Errorf("read config directory %q: %w", relDir, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".json") {
				continue
			}
			if relDir == "" && name == "config.json" {
				continue
			}
			rel := filepath.Join(relDir, name)
			info, err := os.Stat(filepath.Join(dir, rel))
			if err != nil {
				return fmt.Errorf("stat site config %q: %w", rel, err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			files = append(files, rel)
		}
		return nil
	}

	if err := collect(""); err != nil {
		return nil, err
	}
	sitesDir := filepath.Join(dir, "sites")
	if info, err := os.Stat(sitesDir); err == nil {
		if info.IsDir() {
			if err := collect("sites"); err != nil {
				return nil, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat config directory: %w", err)
	}
	sort.Strings(files)
	return files, nil
}

func readLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxConfigSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfigSize {
		return nil, errors.New("config exceeds maximum size")
	}
	return data, nil
}

func Parse(data []byte) (*Snapshot, error) {
	cfg, err := decodeConfig(data)
	if err != nil {
		return nil, err
	}
	return Compile(cfg)
}

func decodeConfig(data []byte) (*Config, error) {
	var cfg Config
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("decode config: trailing data")
	}
	return &cfg, nil
}

func parseSite(data []byte) (Site, error) {
	var site Site
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&site); err != nil {
		return Site{}, fmt.Errorf("decode site config: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Site{}, errors.New("decode site config: trailing data")
	}
	return site, nil
}

func Compile(cfg *Config) (*Snapshot, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	normalize(cfg)
	if err := validate(cfg); err != nil {
		return nil, err
	}
	snap := &Snapshot{
		Config:   *cfg,
		exact:    map[string]*Site{},
		wildcard: map[string]*Site{},
	}
	seenIDs := map[string]bool{}
	for i := range snap.Config.Sites {
		site := &snap.Config.Sites[i]
		if seenIDs[site.ID] {
			return nil, fmt.Errorf("duplicate site id %q", site.ID)
		}
		seenIDs[site.ID] = true
		for _, host := range site.Hosts {
			if suffix, ok := strings.CutPrefix(host, "*."); ok {
				if prev, exists := snap.wildcard[suffix]; exists && prev != site {
					return nil, fmt.Errorf("ambiguous wildcard host %q for sites %q and %q", host, prev.ID, site.ID)
				}
				snap.wildcard[suffix] = site
				continue
			}
			if prev, exists := snap.exact[host]; exists && prev != site {
				return nil, fmt.Errorf("ambiguous host %q for sites %q and %q", host, prev.ID, site.ID)
			}
			snap.exact[host] = site
		}
	}
	return snap, nil
}

func normalize(cfg *Config) {
	if cfg.Listen == "" {
		cfg.Listen = ":8080"
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = Duration(10 * time.Second)
	}
	if cfg.ReadHeaderTimeout == 0 {
		cfg.ReadHeaderTimeout = Duration(5 * time.Second)
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = Duration(60 * time.Second)
	}
	if cfg.Storage.Region == "" {
		cfg.Storage.Region = "auto"
	}
	if cfg.Cache.Dir != "" {
		if cfg.Cache.TTL == 0 {
			cfg.Cache.TTL = Duration(60 * time.Second)
		}
		if cfg.Cache.MaxBytes == 0 {
			cfg.Cache.MaxBytes = 64 << 20
		}
		if cfg.Cache.MaxObjectBytes == 0 {
			cfg.Cache.MaxObjectBytes = 1 << 20
		}
	}
	for i := range cfg.Sites {
		site := &cfg.Sites[i]
		site.Prefix = strings.Trim(site.Prefix, "/")
		if site.Index == "" {
			site.Index = "index.html"
		}
		site.Index = strings.TrimPrefix(site.Index, "/")
		site.SPAFallback = strings.TrimPrefix(site.SPAFallback, "/")
		site.NotFoundObject = strings.TrimPrefix(site.NotFoundObject, "/")
		if site.Auth != nil {
			if site.Auth.Type == "" {
				site.Auth.Type = "none"
			}
			if site.Auth.Type == "forward" && site.Auth.Header == "" {
				site.Auth.Header = "X-Forwarded-User"
			}
		}
		for h := range site.Hosts {
			site.Hosts[h] = normalizeConfiguredHost(site.Hosts[h])
		}
	}
}

func validate(cfg *Config) error {
	if len(cfg.Sites) == 0 {
		return errors.New("config must define at least one site")
	}
	if cfg.MaxConcurrentUpstreams < 0 {
		return errors.New("maxConcurrentUpstreams must not be negative")
	}
	if cfg.Cache.TTL < 0 || cfg.Cache.MaxBytes < 0 || cfg.Cache.MaxObjectBytes < 0 {
		return errors.New("cache values must not be negative")
	}
	if (cfg.Storage.AccessKeyEnv == "") != (cfg.Storage.SecretKeyEnv == "") {
		return errors.New("storage accessKeyEnv and secretKeyEnv must be set together")
	}
	for i := range cfg.Sites {
		if err := validateSite(&cfg.Sites[i]); err != nil {
			return fmt.Errorf("site %q: %w", cfg.Sites[i].ID, err)
		}
	}
	return nil
}

func validateSite(site *Site) error {
	if strings.TrimSpace(site.ID) == "" {
		return errors.New("id is required")
	}
	if len(site.Hosts) == 0 {
		return errors.New("at least one host is required")
	}
	for _, host := range site.Hosts {
		if err := validateHost(host); err != nil {
			return err
		}
	}
	if strings.TrimSpace(site.Bucket) == "" {
		return errors.New("bucket is required")
	}
	if err := validateRelative(site.Prefix, true); err != nil {
		return fmt.Errorf("prefix: %w", err)
	}
	if err := validateRelative(site.Index, false); err != nil {
		return fmt.Errorf("index: %w", err)
	}
	if site.Index == "" {
		return errors.New("index must not be empty")
	}
	if err := validateRelative(site.SPAFallback, true); err != nil {
		return fmt.Errorf("spaFallback: %w", err)
	}
	if err := validateRelative(site.NotFoundObject, true); err != nil {
		return fmt.Errorf("notFoundObject: %w", err)
	}
	for pattern, headers := range site.Headers {
		if pattern == "" || !strings.HasPrefix(pattern, "/") {
			return fmt.Errorf("header pattern %q must start with /", pattern)
		}
		for name := range headers {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("header pattern %q has empty header name", pattern)
			}
		}
	}
	for from, to := range site.Redirects {
		if from == "" || !strings.HasPrefix(from, "/") {
			return fmt.Errorf("redirect source %q must start with /", from)
		}
		if to == "" {
			return fmt.Errorf("redirect target for %q must not be empty", from)
		}
	}
	if site.Auth != nil {
		switch site.Auth.Type {
		case "none":
		case "forward":
			if strings.TrimSpace(site.Auth.Header) == "" {
				return errors.New("auth header is required for forward auth")
			}
		default:
			return fmt.Errorf("unsupported auth type %q", site.Auth.Type)
		}
	}
	if site.CacheTTL != nil && *site.CacheTTL < 0 {
		return errors.New("cacheTtl must not be negative")
	}
	return nil
}

func validateHost(host string) error {
	if host == "" {
		return errors.New("host must not be empty")
	}
	if strings.ContainsAny(host, "/\\ \t\r\n:") {
		return fmt.Errorf("invalid host %q", host)
	}
	if host == "*" || strings.Contains(host, "*") {
		if _, ok := strings.CutPrefix(host, "*."); !ok || len(host) <= 2 || strings.Contains(host[2:], "*") {
			return fmt.Errorf("invalid wildcard host %q", host)
		}
	}
	return nil
}

func validateRelative(s string, allowEmpty bool) error {
	if s == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("must not be empty")
	}
	if strings.ContainsAny(s, "\\\x00") || strings.HasPrefix(s, "/") {
		return fmt.Errorf("invalid path %q", s)
	}
	for _, part := range strings.Split(s, "/") {
		if part == "." || part == ".." {
			return fmt.Errorf("path %q contains traversal", s)
		}
	}
	return nil
}

func (s *Snapshot) Lookup(hostport string) *Site {
	host := normalizeRequestHost(hostport)
	if host == "" {
		return nil
	}
	if site, ok := s.exact[host]; ok {
		return site
	}
	for i := strings.IndexByte(host, '.'); i >= 0; {
		suffix := host[i+1:]
		if site, ok := s.wildcard[suffix]; ok {
			return site
		}
		next := strings.IndexByte(suffix, '.')
		if next < 0 {
			break
		}
		i = i + 1 + next
	}
	return nil
}

func normalizeConfiguredHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

func normalizeRequestHost(hostport string) string {
	h := strings.TrimSpace(hostport)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}
