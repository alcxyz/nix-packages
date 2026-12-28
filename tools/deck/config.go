package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is deck's own configuration file.
type Config struct {
	Listen       string         `toml:"listen"`
	PublicOrigin string         `toml:"publicOrigin"`
	Auth         AuthConfig     `toml:"auth"`
	Threads      ThreadsConfig  `toml:"threads"`
	Commands     CommandsConfig `toml:"commands"`
	// Consent relays credential approvals (ADR-0018).
	Consent *ConsentConfig `toml:"consent"`
	// Report sends the threads to another service (ADR-0020).
	Report *ReportConfig `toml:"report"`
}

// ReportConfig says where the threads go, and of which instances.
type ReportConfig struct {
	URL       string `toml:"url"`
	TokenFile string `toml:"tokenFile"`
	// Instances has no default, so an instance added later is not sent
	// without anybody saying so.
	Instances []string `toml:"instances"`
	// ValidMinutes is how long after its facts were read a report still
	// counts at the receiver.
	ValidMinutes int `toml:"validMinutes"`
}

// ConsentConfig names the spool directory shared with credential-approval.
type ConsentConfig struct {
	SpoolDir string `toml:"spoolDir"`
}

type AuthConfig struct {
	Issuer   string `toml:"issuer"`
	ClientID string `toml:"clientID"`
	// Group is a single group, kept for older configs; it adds to Groups.
	Group  string   `toml:"group"`
	Groups []string `toml:"groups"`
}

// allGroups returns Groups plus Group when set.
func (a AuthConfig) allGroups() []string {
	groups := append([]string(nil), a.Groups...)
	if a.Group != "" {
		groups = append(groups, a.Group)
	}
	return groups
}

type ThreadsConfig struct {
	WindowDays int `toml:"windowDays"`
	// QuietMinutes is a pointer so an explicit 0 (no quiet period) differs
	// from unset (10).
	QuietMinutes *int `toml:"quietMinutes"`
	// SummaryIntervalMinutes is the least time between a thread's automatic
	// summaries; a pointer for the same reason (unset is 360).
	SummaryIntervalMinutes *int             `toml:"summaryIntervalMinutes"`
	RefreshConcurrency     int              `toml:"refreshConcurrency"`
	CallsPerHour           int              `toml:"callsPerHour"`
	SummaryRole            string           `toml:"summaryRole"`
	Instances              []InstanceConfig `toml:"instance"`
}

// InstanceConfig names one T3 server: its state database and web app.
type InstanceConfig struct {
	Name          string `toml:"name"`
	Label         string `toml:"label"`
	DB            string `toml:"db"`
	WebURL        string `toml:"webURL"`
	EnvironmentID string `toml:"environmentID"`
}

// CommandsConfig holds the T3 adapter commands; each defaults to its name on
// PATH.
type CommandsConfig struct {
	Inventory string `toml:"inventory"`
	Status    string `toml:"status"`
	Messages  string `toml:"messages"`
	Group     string `toml:"group"`
	Ack       string `toml:"ack"`
	// Settle settles a thread when the receiver of the reports asks for it.
	// It has no default: without it deck settles nothing.
	Settle string `toml:"settle"`
}

var instanceNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func defaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "deck.toml"
	}
	return filepath.Join(dir, "deck", "config.toml")
}

func loadConfig(path string) (Config, error) {
	var cfg Config
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return Config{}, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if err := cfg.normalize(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// normalize fills defaults and rejects an unusable configuration.
func (c *Config) normalize() error {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:3775"
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q: %w", c.Listen, err)
	}
	if c.PublicOrigin == "" {
		return errors.New("publicOrigin is required (for example https://deck.example.com)")
	}
	origin, ok := normalizeOrigin(c.PublicOrigin)
	if !ok {
		return fmt.Errorf("publicOrigin %q must be a scheme and host only, such as https://deck.example.com", c.PublicOrigin)
	}
	c.PublicOrigin = origin

	if c.Threads.WindowDays == 0 {
		c.Threads.WindowDays = 3
	}
	if c.Threads.QuietMinutes == nil {
		quiet := 10
		c.Threads.QuietMinutes = &quiet
	}
	if c.Threads.SummaryIntervalMinutes == nil {
		interval := 360
		c.Threads.SummaryIntervalMinutes = &interval
	}
	if c.Threads.RefreshConcurrency == 0 {
		c.Threads.RefreshConcurrency = 2
	}
	if c.Threads.CallsPerHour == 0 {
		c.Threads.CallsPerHour = 60
	}
	if c.Threads.SummaryRole == "" {
		c.Threads.SummaryRole = summaryRole
	}
	if strings.TrimSpace(c.Threads.SummaryRole) != c.Threads.SummaryRole {
		return errors.New("threads.summaryRole must not have spaces around it")
	}
	if c.Threads.WindowDays < 1 {
		return errors.New("threads.windowDays must be at least 1")
	}
	if *c.Threads.QuietMinutes < 0 {
		return errors.New("threads.quietMinutes must not be negative")
	}
	if *c.Threads.SummaryIntervalMinutes < 0 {
		return errors.New("threads.summaryIntervalMinutes must not be negative")
	}
	if c.Threads.RefreshConcurrency < 1 {
		return errors.New("threads.refreshConcurrency must be at least 1")
	}
	if c.Threads.CallsPerHour < 1 {
		return errors.New("threads.callsPerHour must be at least 1")
	}

	if c.Commands.Inventory == "" {
		c.Commands.Inventory = "t3-thread-inventory"
	}
	if c.Commands.Status == "" {
		c.Commands.Status = "t3-thread-status"
	}
	if c.Commands.Messages == "" {
		c.Commands.Messages = "t3-thread-messages"
	}
	if c.Commands.Group == "" {
		c.Commands.Group = "t3-thread-overview-group"
	}
	if c.Commands.Ack == "" {
		c.Commands.Ack = "t3-thread-overview-ack"
	}

	if c.Consent != nil && !filepath.IsAbs(c.Consent.SpoolDir) {
		return fmt.Errorf("consent.spoolDir %q must be an absolute path", c.Consent.SpoolDir)
	}

	// It reports threads or relays approvals. With neither it has nothing to do.
	switch {
	case c.Consent == nil && c.Report == nil:
		return errors.New("[consent], [report] or both are needed")
	case c.Report == nil && len(c.Threads.Instances) > 0:
		return errors.New("[[threads.instance]] needs [report], since nothing else uses the threads")
	}

	seen := map[string]bool{}
	for i := range c.Threads.Instances {
		in := &c.Threads.Instances[i]
		if !instanceNameRE.MatchString(in.Name) {
			return fmt.Errorf("threads.instance %d: name %q must match %s", i+1, in.Name, instanceNameRE)
		}
		if seen[in.Name] {
			return fmt.Errorf("threads.instance %q is defined twice", in.Name)
		}
		seen[in.Name] = true
		if in.Label == "" {
			in.Label = in.Name
		}
		if in.DB == "" {
			return fmt.Errorf("threads.instance %q: db is required", in.Name)
		}
		u, err := url.Parse(in.WebURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("threads.instance %q: webURL %q must be an http or https URL", in.Name, in.WebURL)
		}
		in.WebURL = strings.TrimRight(in.WebURL, "/")
	}

	if c.Report != nil {
		return c.Report.normalize(c)
	}
	return nil
}

func (r *ReportConfig) normalize(c *Config) error {
	u, err := url.Parse(r.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		// The address is not repeated: it may hold a password.
		return errors.New("report.url must be an https URL without credentials or a query (http only for this host)")
	}
	if !filepath.IsAbs(r.TokenFile) {
		return errors.New("report.tokenFile must be an absolute path")
	}
	if len(r.Instances) == 0 {
		return errors.New("report.instances must name the instances whose threads may leave this host")
	}
	for i, name := range r.Instances {
		in, ok := c.instance(name)
		switch {
		case !ok:
			return fmt.Errorf("report.instances: %q is not a threads.instance", name)
		case oneOf(name, r.Instances[:i]):
			return fmt.Errorf("report.instances names %q twice", name)
		case len(name) > 40:
			return fmt.Errorf("report.instances: the name %q is longer than 40 characters", name)
		case !strings.HasPrefix(strings.ToLower(in.WebURL), "https://"):
			return fmt.Errorf("report.instances: the webURL of %q must be an https URL", name)
		}
	}
	if r.ValidMinutes == 0 {
		r.ValidMinutes = 15
	}
	if r.ValidMinutes < 1 || r.ValidMinutes > 8*24*60 {
		return errors.New("report.validMinutes must be 1 to 11520")
	}
	return nil
}

// validateAuth requires a complete [auth] table unless auth is disabled.
func (c *Config) validateAuth(devNoAuth bool) error {
	if devNoAuth {
		host, _, _ := net.SplitHostPort(c.Listen)
		if !isLoopbackHost(host) {
			return fmt.Errorf("-dev-no-auth needs a loopback listen address, not %q", c.Listen)
		}
		return nil
	}
	if c.Auth.Issuer == "" || c.Auth.ClientID == "" {
		return errors.New("auth.issuer and auth.clientID are required")
	}
	groups := c.Auth.allGroups()
	for _, g := range groups {
		if g == "" {
			return errors.New("auth group names must not be empty")
		}
	}
	if len(groups) == 0 {
		return errors.New("auth.group or auth.groups must name at least one group")
	}
	u, err := url.Parse(c.Auth.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("auth.issuer %q must be an https URL", c.Auth.Issuer)
	}
	return nil
}

// normalizeOrigin reduces an http or https URL with no path, query or
// credentials to its origin as browsers send it: scheme and host in lower
// case, without the scheme's default port.
func normalizeOrigin(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, true
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Config) instance(name string) (InstanceConfig, bool) {
	for _, in := range c.Threads.Instances {
		if in.Name == name {
			return in, true
		}
	}
	return InstanceConfig{}, false
}
