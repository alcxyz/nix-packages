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
	Listen       string `toml:"listen"`
	BasePath     string `toml:"basePath"`
	ContentDir   string `toml:"contentDir"`
	PublicOrigin string `toml:"publicOrigin"`
	// Collections serves the page collections from ContentDir; nil is on.
	// A dashboard process whose collections another process serves turns
	// them off (ADR-0013).
	Collections *bool          `toml:"collections"`
	Auth        AuthConfig     `toml:"auth"`
	Threads     ThreadsConfig  `toml:"threads"`
	Commands    CommandsConfig `toml:"commands"`
	// Backlog is the optional backlog view (ADR-0014); nil leaves it off,
	// with no route under its path.
	Backlog *BacklogConfig `toml:"backlog"`
	// Consent relays credential approvals (ADR-0018); nil leaves it off, with
	// no route under its path.
	Consent *ConsentConfig `toml:"consent"`
	// Tools links operator tools served on the same origin behind the same
	// proxy, such as devstats, from the shell and the overview, and reserves
	// their paths from the collections.
	Tools []ToolConfig `toml:"tool"`
	// Live alerts the owner when a live page turns to "needs action"
	// (ADR-0013); nil sends no alerts.
	Live *LiveConfig `toml:"live"`
	// Report sends the threads to another service (ADR-0020); nil sends
	// nothing.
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

// LiveConfig names the command deck runs when a live page needs action, and
// the file where it records each page's last status.
type LiveConfig struct {
	// Notify is the command's argv, run without a shell; an argument that
	// is exactly {text} or {link} is replaced.
	Notify    []string `toml:"notify"`
	StateFile string   `toml:"stateFile"`
}

// ToolConfig is one operator tool: its label in the shell, its path on
// deck's origin and an optional one-line description for the overview.
type ToolConfig struct {
	Label       string `toml:"label"`
	Path        string `toml:"path"`
	Description string `toml:"description"`
}

// ConsentConfig names the spool directory shared with credential-approval.
type ConsentConfig struct {
	SpoolDir string `toml:"spoolDir"`
}

// BacklogConfig configures the backlog view: where it is served, the
// adapter commands that print the inventory and an issue's text, and how its
// verdicts are made.
type BacklogConfig struct {
	BasePath        string `toml:"basePath"`
	IntervalMinutes int    `toml:"intervalMinutes"`
	TimeoutMinutes  int    `toml:"timeoutMinutes"`
	// VerdictRole makes automatic verdicts, at VerdictEffort; nil effort
	// is "low", as the skill's readers run, and "" keeps the role's own.
	VerdictRole   string  `toml:"verdictRole"`
	VerdictEffort *string `toml:"verdictEffort"`
	// VerdictIntervalMinutes is the least time between automatic attempts
	// at a changed issue; a pointer so 0 differs from unset (360).
	VerdictIntervalMinutes *int                  `toml:"verdictIntervalMinutes"`
	Commands               BacklogCommandsConfig `toml:"commands"`
}

// BacklogCommandsConfig names the backlog adapter commands. They have no
// default: the consumer's wrapper chooses the scope and the credentials.
// Without Item the view shows facts only.
type BacklogCommandsConfig struct {
	Inventory string `toml:"inventory"`
	Item      string `toml:"item"`
}

type AuthConfig struct {
	Issuer   string `toml:"issuer"`
	ClientID string `toml:"clientID"`
	// Group is a single full-access group, kept for older configs; it adds
	// to Groups.
	Group          string   `toml:"group"`
	Groups         []string `toml:"groups"`
	ReadOnlyGroups []string `toml:"readOnlyGroups"`
}

// fullAccessGroups returns Groups plus Group when set.
func (a AuthConfig) fullAccessGroups() []string {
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
	SummaryRoles           []string         `toml:"summaryRoles"`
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

// basePathRE admits literal path segments only: the base path is joined
// into ServeMux patterns, where braces would make wildcards.
var basePathRE = regexp.MustCompile(`^/([A-Za-z0-9_~-][A-Za-z0-9._~-]*/)*$`)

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
	// normalize sees values, so a backlog key set to its zero value would
	// pass there; refuse any key present in the file instead. The decoder
	// matches names case-insensitively, so this check does too.
	if cfg.pagesOnly() {
		for _, k := range md.Keys() {
			if len(k) >= 2 && strings.EqualFold(k[0], "backlog") && !strings.EqualFold(k[1], "basePath") {
				return Config{}, fmt.Errorf("config %s: %s: [backlog] takes only basePath without thread instances", path, k.String())
			}
		}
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
	var err error
	if c.BasePath, err = normalizeBasePath("basePath", c.BasePath, "/threads/"); err != nil {
		return err
	}
	if c.ContentDir == "" {
		dir := os.Getenv("XDG_DATA_HOME")
		if !filepath.IsAbs(dir) {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("contentDir default: %w", err)
			}
			dir = filepath.Join(home, ".local", "share")
		}
		c.ContentDir = filepath.Join(dir, "deck", "pages")
	}
	if !filepath.IsAbs(c.ContentDir) {
		return errors.New("contentDir must be an absolute path")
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
	if c.Threads.SummaryRoles == nil {
		c.Threads.SummaryRoles = []string{"light", "standard", "deep"}
	}
	roles := []string{}
	for _, role := range append(c.Threads.SummaryRoles, c.Threads.SummaryRole) {
		if role == "" || strings.TrimSpace(role) != role {
			return errors.New("threads.summaryRoles must contain nonempty role names without surrounding whitespace")
		}
		if !oneOf(role, roles) {
			roles = append(roles, role)
		}
	}
	c.Threads.SummaryRoles = roles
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

	if c.Collections == nil {
		on := true
		c.Collections = &on
	}
	pagesOnly := c.pagesOnly()
	if pagesOnly {
		// Without thread instances deck serves only the collections; the
		// dashboard views run in another process, and basePath and
		// backlog.basePath name their paths, to link and reserve them.
		if !*c.Collections {
			return errors.New("collections = false needs at least one [[threads.instance]]: with neither, deck has nothing to serve")
		}
		if c.BasePath == "/" {
			return errors.New(`basePath must not be "/" without thread instances: the pages-only mode serves the root index`)
		}
	}

	if c.Backlog != nil {
		if err := c.Backlog.normalize(c.BasePath, pagesOnly); err != nil {
			return err
		}
		// Verdicts use the roles loaded for summaries; without an item
		// command there are none, and the role does not matter.
		if c.Backlog.Commands.Item != "" && !oneOf(c.Backlog.VerdictRole, c.Threads.SummaryRoles) {
			return fmt.Errorf("backlog.verdictRole %q must be one of threads.summaryRoles", c.Backlog.VerdictRole)
		}
	}

	if c.Consent != nil {
		if pagesOnly {
			return errors.New("consent needs thread instances: the pages-only mode relays no approvals")
		}
		if !filepath.IsAbs(c.Consent.SpoolDir) {
			return fmt.Errorf("consent.spoolDir %q must be an absolute path", c.Consent.SpoolDir)
		}
		if strings.HasPrefix(c.BasePath, consentBase) || strings.HasPrefix(consentBase, c.BasePath) && c.BasePath != "/" {
			return fmt.Errorf("basePath %q must not overlap %q", c.BasePath, consentBase)
		}
		if c.Backlog != nil && (strings.HasPrefix(c.Backlog.BasePath, consentBase) || strings.HasPrefix(consentBase, c.Backlog.BasePath)) {
			return fmt.Errorf("backlog.basePath %q must not overlap %q", c.Backlog.BasePath, consentBase)
		}
	}

	if err := c.validateTools(); err != nil {
		return err
	}

	if c.Live != nil {
		if err := c.Live.normalize(c); err != nil {
			return err
		}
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
	if c.pagesOnly() {
		return errors.New("report needs thread instances: the pages-only mode knows no threads")
	}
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

// normalize checks the alert command and fills the state file's default.
// Only a process that serves the collections reads the tiles, so only it
// sends alerts.
func (l *LiveConfig) normalize(c *Config) error {
	if len(l.Notify) == 0 || l.Notify[0] == "" {
		return errors.New("live.notify must name a command, such as [\"/path/to/notify\", \"{text}\", \"{link}\"]")
	}
	// The link is publicOrigin and the page's path.
	if c.PublicOrigin == "" {
		return errors.New("live.notify needs publicOrigin, for the link to the page")
	}
	if !*c.Collections {
		return errors.New("live.notify needs the collections: only the process that serves them sends alerts")
	}
	if l.StateFile == "" {
		dir := os.Getenv("XDG_STATE_HOME")
		if !filepath.IsAbs(dir) {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("live.stateFile default: %w", err)
			}
			dir = filepath.Join(home, ".local", "state")
		}
		l.StateFile = filepath.Join(dir, "deck", "live.json")
	}
	if !filepath.IsAbs(l.StateFile) {
		return errors.New("live.stateFile must be an absolute path")
	}
	return nil
}

// normalizeBasePath adds the slashes a base path needs and checks it.
func normalizeBasePath(name, p, def string) (string, error) {
	if p == "" {
		p = def
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	if !basePathRE.MatchString(p) {
		return "", fmt.Errorf("%s %q may hold only letters, digits and . _ ~ - in its segments", name, p)
	}
	if p == "/healthz/" {
		return "", fmt.Errorf("%s must not be /healthz/", name)
	}
	if p == navPath+"/" {
		return "", fmt.Errorf("%s must not be %s, the shell's links", name, navPath+"/")
	}
	if strings.HasPrefix(p, sharedStaticPath) {
		return "", fmt.Errorf("%s must not be %s or below it, the shared asset path", name, sharedStaticPath)
	}
	return p, nil
}

// validateTools checks the tool links. A tool path is written in full, so
// what the shell links is what the proxy routes, and it must not overlap a
// path deck serves or reserves, or another tool's.
func (c *Config) validateTools() error {
	for i, tool := range c.Tools {
		if tool.Label == "" || strings.TrimSpace(tool.Label) != tool.Label || strings.ContainsAny(tool.Label, "\r\n") {
			return fmt.Errorf("tool %d: label %q must be nonempty, on one line and without surrounding whitespace", i+1, tool.Label)
		}
		if strings.ContainsAny(tool.Description, "\r\n") {
			return fmt.Errorf("tool %q: description must be one line", tool.Label)
		}
		p := tool.Path
		if !strings.HasPrefix(p, "/") || !strings.HasSuffix(p, "/") || p == "/" {
			return fmt.Errorf("tool %q: path %q must be absolute and end in a slash, such as /devstats/", tool.Label, p)
		}
		// The checks every base path gets: literal segments, and not
		// /healthz/, /nav.json/ or /static/.
		if _, err := normalizeBasePath(fmt.Sprintf("tool %q: path", tool.Label), p, ""); err != nil {
			return err
		}
		if c.BasePath == "/" {
			// The dashboard at the root owns these names.
			if pathsOverlap(p, "/fragment/") || pathsOverlap(p, "/actions/") {
				return fmt.Errorf("tool %q: path %q must not overlap the dashboard's routes at /", tool.Label, p)
			}
		} else if pathsOverlap(p, c.BasePath) {
			return fmt.Errorf("tool %q: path %q must not overlap basePath %q", tool.Label, p, c.BasePath)
		}
		if c.Backlog != nil && pathsOverlap(p, c.Backlog.BasePath) {
			return fmt.Errorf("tool %q: path %q must not overlap backlog.basePath %q", tool.Label, p, c.Backlog.BasePath)
		}
		// The approvals path is fixed, so it stays free even with consent
		// off here: another process may serve it.
		if pathsOverlap(p, consentBase) {
			return fmt.Errorf("tool %q: path %q must not overlap %s, the approvals path", tool.Label, p, consentBase)
		}
		for _, other := range c.Tools[:i] {
			if pathsOverlap(p, other.Path) {
				return fmt.Errorf("tool %q: path %q must not overlap tool %q's path %q", tool.Label, p, other.Label, other.Path)
			}
		}
	}
	return nil
}

// pathsOverlap reports whether one slash-terminated path is the other or
// below it.
func pathsOverlap(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// pagesOnly reports whether deck runs without thread instances, serving
// only the root index and the collections (ADR-0013).
func (c *Config) pagesOnly() bool {
	return len(c.Threads.Instances) == 0
}

// normalize fills the backlog view's defaults. Its path must not overlap
// the thread dashboard's, so each view keeps its own namespace. In the
// pages-only mode the view runs in the dashboard process, and only its
// path is configured here.
func (b *BacklogConfig) normalize(threadsBase string, pagesOnly bool) error {
	var err error
	if b.BasePath, err = normalizeBasePath("backlog.basePath", b.BasePath, "/backlog/"); err != nil {
		return err
	}
	if strings.HasPrefix(b.BasePath, threadsBase) || strings.HasPrefix(threadsBase, b.BasePath) {
		return fmt.Errorf("backlog.basePath %q must not overlap basePath %q", b.BasePath, threadsBase)
	}
	if pagesOnly {
		if b.IntervalMinutes != 0 || b.TimeoutMinutes != 0 || b.VerdictRole != "" || b.VerdictEffort != nil ||
			b.VerdictIntervalMinutes != nil || b.Commands.Inventory != "" || b.Commands.Item != "" {
			return errors.New("[backlog] takes only basePath without thread instances: the dashboard process runs the backlog view, and this one only reserves and links its path")
		}
		return nil
	}
	if b.IntervalMinutes == 0 {
		b.IntervalMinutes = 15
	}
	if b.TimeoutMinutes == 0 {
		b.TimeoutMinutes = 5
	}
	if b.IntervalMinutes < 1 || b.TimeoutMinutes < 1 {
		return errors.New("backlog.intervalMinutes and backlog.timeoutMinutes must be at least 1")
	}
	if b.Commands.Inventory == "" {
		return errors.New("backlog.commands.inventory is required: the command that prints the backlog inventory")
	}
	if b.VerdictRole == "" {
		b.VerdictRole = summaryRole
	}
	if b.VerdictEffort == nil {
		low := "low"
		b.VerdictEffort = &low
	}
	if b.VerdictIntervalMinutes == nil {
		interval := 360
		b.VerdictIntervalMinutes = &interval
	}
	if *b.VerdictIntervalMinutes < 0 {
		return errors.New("backlog.verdictIntervalMinutes must not be negative")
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
	groups := append(c.Auth.fullAccessGroups(), c.Auth.ReadOnlyGroups...)
	for _, g := range groups {
		if g == "" {
			return errors.New("auth group names must not be empty")
		}
	}
	if len(groups) == 0 {
		return errors.New("auth.group, auth.groups or auth.readOnlyGroups must name at least one group")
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
