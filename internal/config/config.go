package config

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"
)

type (
	WebDavFolderNaming string
	MountType          string
	DownloadAction     string
	Protocol           string
)

const (
	ProtocolTorrent Protocol = "torrent"
	ProtocolNZB     Protocol = "nzb"
	ProtocolAll     Protocol = ""
)

const (
	MountTypeRclone         MountType = "rclone"
	MountTypeDFS            MountType = "dfs"
	MountTypeExternalRclone MountType = "external_rclone"
	MountTypeNone           MountType = "none"
)

const (
	DownloadActionSymlink  DownloadAction = "symlink"
	DownloadActionDownload DownloadAction = "download"
	DownloadActionNone     DownloadAction = "none"
)

const (
	WebDavUseFileName          WebDavFolderNaming = "filename"
	WebDavUseOriginalName      WebDavFolderNaming = "original"
	WebDavUseFileNameNoExt     WebDavFolderNaming = "filename_no_ext"
	WebDavUseOriginalNameNoExt WebDavFolderNaming = "original_no_ext"
	WebDavUseArrSubmittedName  WebDavFolderNaming = "arr_submitted_name"
	WebdavUseHash              WebDavFolderNaming = "infohash"
)

// QBitTorrent is deprecated. Use Manager instead.
// Kept for backward compatibility with existing configs.
type QBitTorrent struct {
	DownloadFolder      string   `json:"download_folder,omitempty"`
	Categories          []string `json:"categories,omitempty"`
	RefreshInterval     int      `json:"refresh_interval,omitempty"`
	SkipPreCache        bool     `json:"skip_pre_cache,omitempty"`
	AlwaysRmTrackerUrls bool     `json:"always_rm_tracker_urls,omitempty"`
}

func (q QBitTorrent) IsZero() bool {
	return q.DownloadFolder == "" && len(q.Categories) == 0 && q.RefreshInterval == 0 && !q.SkipPreCache &&
		!q.AlwaysRmTrackerUrls
}

type Arr struct {
	Name             string `json:"name,omitempty"`
	Host             string `json:"host,omitempty"`
	Token            string `json:"token,omitempty"`
	SkipRepair       bool   `json:"skip_repair,omitempty"`
	DownloadUncached *bool  `json:"download_uncached,omitempty"`
	SelectedDebrid   string `json:"selected_debrid,omitempty"`
	Source           string `json:"source,omitempty"` // The source of the arr, e.g. "auto", "config", "". Auto means it was automatically detected from the arr
	// ImportWebhook means the arr calls /webhooks/arr/{name} on import, so indexing waits for it instead of polling.
	ImportWebhook bool `json:"import_webhook,omitempty"`
}

func (a Arr) IsZero() bool {
	return a.Name == "" && a.Host == "" && a.Token == "" && !a.SkipRepair && a.DownloadUncached == nil &&
		a.SelectedDebrid == "" &&
		a.Source == "" && !a.ImportWebhook
}

// QueueCleanup is the global policy that drives CleanupQueue. It maps
// Sonarr/Radarr queue warnings/errors to an action.
type QueueCleanup struct {
	Rules []QueueCleanupRule `json:"rules,omitempty"`

	// BlocklistPerBucket is how many distinct downloads one arr, rule and provider may have blocklisted per
	// BlocklistWindow before the rest are held (default 20).
	BlocklistPerBucket int `json:"blocklist_per_bucket,omitempty"`
	// BlocklistPerArr caps the distinct downloads one arr may have blocklisted per BlocklistWindow (default 100).
	BlocklistPerArr int `json:"blocklist_per_arr,omitempty"`
	// BlocklistWindow is the rolling window of both limits (default 1h).
	BlocklistWindow string `json:"blocklist_window,omitempty"`
}

// BlocklistLimits are the resolved limits on how fast queue cleanup may blocklist downloads.
type BlocklistLimits struct {
	PerBucket int
	PerArr    int
	Window    time.Duration
}

// BlocklistLimits resolves the limits, substituting the default for every zero or invalid value.
func (q QueueCleanup) BlocklistLimits() BlocklistLimits {
	return BlocklistLimits{
		PerBucket: positiveOr(q.BlocklistPerBucket, defaultBlocklistPerBucket),
		PerArr:    positiveOr(q.BlocklistPerArr, defaultBlocklistPerArr),
		Window:    repairDuration(q.BlocklistWindow, defaultBlocklistWindow),
	}
}

// Defaults of the queue-cleanup blocklist limits.
const (
	defaultBlocklistPerBucket = 20
	defaultBlocklistPerArr    = 100
	defaultBlocklistWindow    = time.Hour
)

// QueueCleanupRule maps a queue issue to a cleanup action.
//
// Catalog rules carry a non-empty ID whose match semantics are hardcoded in the
// arr package (keyed by ID) — for these the user only customizes Action, and
// Match is informational/display only. Custom rules have an empty ID and match
// Match as a case-insensitive substring of the queue item's statusMessages text.
type QueueCleanupRule struct {
	ID     string `json:"id,omitempty"`     // catalog key; "" = user custom rule
	Match  string `json:"match,omitempty"`  // custom: substring; catalog: display text
	Action string `json:"action,omitempty"` // "" (ignore) | "import" | "blacklist" | "blacklist_research"
}

// actionBlacklistResearch blocklists a release and searches for a new one.
const actionBlacklistResearch = "blacklist_research"

// Fallbacks applied by setDefaults.
const (
	secretBytes               = 32 // 256-bit session secrets and API tokens
	defaultMaxActiveDownloads = 5
	defaultRetries            = 3
	defaultRcloneTransfers    = 4
)

// DefaultQueueCleanupRules returns the built-in catalog of known Servarr queue
// issues with sensible default actions. The order is significant: resolution is
// first-match-wins, so more specific entries should precede broader ones.
func DefaultQueueCleanupRules() []QueueCleanupRule {
	return []QueueCleanupRule{
		{ID: "failed_download", Match: "Failed download", Action: actionBlacklistResearch},
		{ID: "title_mismatch", Match: "Title mismatch; automatic import is not possible", Action: "import"},
		{ID: "matched_by_id", Match: "Matched to series/movie by ID", Action: "import"},
		{ID: "unable_to_parse", Match: "Unable to parse download", Action: actionBlacklistResearch},
		{ID: "no_eligible_files", Match: "No files found are eligible for import", Action: actionBlacklistResearch},
		{
			ID:     "episodes_missing",
			Match:  "Episodes not imported or missing from the release",
			Action: actionBlacklistResearch,
		},
		{ID: "file_empty", Match: "Downloaded file is empty", Action: actionBlacklistResearch},
		{ID: "invalid_local_path", Match: "Not a valid local path (remote path mapping)", Action: ""},
		{ID: "not_grabbed", Match: "Not grabbed by the arr / no category", Action: ""},
	}
}

// mergeQueueCleanupRules reconciles a stored rule set with the current catalog.
// An empty set is seeded with the defaults. Otherwise the user's action choices
// for existing catalog IDs and all custom rules are preserved, while any catalog
// entries the user has never seen (e.g. added in a newer release) are appended
// with their default action. Catalog display text is refreshed from the catalog.
func mergeQueueCleanupRules(rules []QueueCleanupRule) []QueueCleanupRule {
	defaults := DefaultQueueCleanupRules()
	if len(rules) == 0 {
		return defaults
	}

	stored := make(map[string]QueueCleanupRule, len(rules))
	out := make([]QueueCleanupRule, 0, len(rules)+len(defaults))
	for _, r := range rules {
		if r.ID == "" {
			// Custom rule: keep as-is (drop empties defensively).
			if strings.TrimSpace(r.Match) != "" {
				out = append(out, r)
			}
			continue
		}
		stored[r.ID] = r
	}

	// Emit the catalog in canonical order, preserving stored actions.
	for _, d := range defaults {
		if s, ok := stored[d.ID]; ok {
			d.Action = s.Action
		}
		out = append(out, d)
	}

	// out currently holds [customs..., catalog...]; reorder so catalog rules
	// come first. First-match-wins then favors the specific known issues over
	// broad user substrings.
	catalogFirst := make([]QueueCleanupRule, 0, len(out))
	for _, r := range out {
		if r.ID != "" {
			catalogFirst = append(catalogFirst, r)
		}
	}
	for _, r := range out {
		if r.ID == "" {
			catalogFirst = append(catalogFirst, r)
		}
	}
	return catalogFirst
}

type CustomFolders struct {
	Filters map[string]string `json:"filters,omitempty"`
}

// VirtualFolder is the canonical, ordered representation of a filtered library
// view. CustomFolders above is kept only so older config.json files can be
// migrated without user intervention.
type VirtualFolder struct {
	Name       string                   `json:"name"`
	Match      VirtualFolderMatch       `json:"match,omitempty"`
	IncludeBad bool                     `json:"include_bad,omitempty"`
	Conditions []VirtualFolderCondition `json:"conditions,omitempty"`
}

type VirtualFolderMatch string

const (
	VirtualFolderMatchAll VirtualFolderMatch = "all"
	VirtualFolderMatchAny VirtualFolderMatch = "any"
)

type VirtualFolderCondition struct {
	Field         string `json:"field"`
	Operator      string `json:"operator"`
	Value         string `json:"value"`
	CaseSensitive bool   `json:"case_sensitive,omitempty"`
}

type Auth struct {
	SessionVersion string `json:"session_version,omitempty"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	APIToken       string `json:"api_token,omitempty"`

	// TokenOnly makes the API token the sole credential: there is no username
	// or password, so registration stays closed and the login page accepts the
	// token in place of a password. WebDAV never accepts the token, in either
	// mode.
	TokenOnly bool `json:"token_only,omitempty"`
}

// RepairSource selects where the health checker enumerates entries from.
type RepairSource string

const (
	RepairSourceArr     RepairSource = "arr"
	RepairSourceManaged RepairSource = "managed"
)

// RepairConfig is the single, global configuration for the health checker.
// When Enabled is true, a recurring sweep runs on Schedule and visits only
// entries that are unhealthy, dirty, or older than RecheckInterval.
type RepairConfig struct {
	Enabled               bool         `json:"enabled,omitempty"`
	Source                RepairSource `json:"source,omitempty"`
	Schedule              string       `json:"schedule,omitempty"`
	Workers               int          `json:"workers,omitempty"`
	NNTPConnectionPercent int          `json:"nntp_connection_percent,omitempty"`
	Strategy              string       `json:"strategy,omitempty"`
	RecheckInterval       string       `json:"recheck_interval,omitempty"`
	Arrs                  []string     `json:"arrs,omitempty"`
	AutoRepair            bool         `json:"auto_repair,omitempty"`

	// VerifyContent makes NZB probes also read each media file's head through
	// the streaming stack and check for a valid container signature, catching
	// files whose articles exist but were assembled wrong. Costs one article
	// download per file probed.
	VerifyContent bool `json:"verify_content,omitempty"`

	// StopSchedule, when set, stops an in-progress repair sweep at this time/interval
	// (same formats as Schedule: clock time, cron expression, or duration).
	// A repair sweep still running when StopSchedule fires is cancelled before it
	// finishes enumerating/probing every candidate. Empty disables the stop
	// schedule entirely - the repair sweep always runs to completion. When a stop
	// fires mid-repair-sweep, AutoRepair decides what happens to whatever was
	// already found broken: repaired if true, left alone if false.
	StopSchedule string `json:"stop_schedule,omitempty"`

	// The keys below tune the confirmation gap and the outage breaker that gates every heal. Zero (or an
	// invalid value) means the default, never unlimited; BreakerSettings holds the resolved values.

	// ConfirmGap is the least time between the first and the second observation of a broken file (default 1h).
	ConfirmGap string `json:"confirm_gap,omitempty"`
	// BreakerMinConfirmed is the confirmed-entry count below which a bucket never trips (default 10).
	BreakerMinConfirmed int `json:"breaker_min_confirmed,omitempty"`
	// BreakerPercent trips a bucket whose confirmed share of the probed entries reaches it (default 5).
	BreakerPercent int `json:"breaker_percent,omitempty"`
	// BreakerConfirmed trips a bucket outright at this many confirmed entries (default 50).
	BreakerConfirmed int `json:"breaker_confirmed,omitempty"`
	// BreakerReleaseAfter is how long a bucket stays tripped before a later run may release it (default 1h).
	BreakerReleaseAfter string `json:"breaker_release_after,omitempty"`
	// HealCapPerBucket and HealCapPerRun bound the heals one bucket and one run or rolling window may start
	// (defaults 25 and 50).
	HealCapPerBucket int `json:"heal_cap_per_bucket,omitempty"`
	HealCapPerRun    int `json:"heal_cap_per_run,omitempty"`
	// CanarySize is how many recently good entries are probed before a bucket heals (default 3), taken from
	// those last good within CanaryRecent (default 24h) or else CanaryFallback (default 7d); a verdict is
	// reused for CanaryCache (default 15m).
	CanarySize     int    `json:"canary_size,omitempty"`
	CanaryRecent   string `json:"canary_recent,omitempty"`
	CanaryFallback string `json:"canary_fallback,omitempty"`
	CanaryCache    string `json:"canary_cache,omitempty"`
	// BreakerWindow is the rolling window of the heal ledger and of trips outside a sweep (default 1h).
	BreakerWindow string `json:"breaker_window,omitempty"`
}

func (r RepairConfig) IsZero() bool {
	return !r.Enabled && r.Source == "" && r.Schedule == "" && r.Workers == 0 &&
		r.NNTPConnectionPercent == 0 && r.Strategy == "" && r.RecheckInterval == "" && len(r.Arrs) == 0 &&
		!r.AutoRepair && r.StopSchedule == "" && r.breakerKeysZero()
}

func (r RepairConfig) breakerKeysZero() bool {
	return r.ConfirmGap == "" && r.BreakerMinConfirmed == 0 && r.BreakerPercent == 0 && r.BreakerConfirmed == 0 &&
		r.BreakerReleaseAfter == "" && r.HealCapPerBucket == 0 && r.HealCapPerRun == 0 && r.CanarySize == 0 &&
		r.CanaryRecent == "" && r.CanaryFallback == "" && r.CanaryCache == "" && r.BreakerWindow == ""
}

type Config struct {
	meta meta

	// SessionSecret signs browser sessions and qBittorrent SIDs. It lives in
	// secrets.json; config.json files from earlier versions still carry it
	// and lose it on the next save.
	SessionSecret Secret `json:"-"`

	// server
	BindAddress string `json:"bind_address,omitempty"`
	URLBase     string `json:"url_base,omitempty"`
	AppURL      string `json:"app_url,omitempty"`
	Port        string `json:"port,omitempty"`

	LogLevel string   `json:"log_level,omitempty"`
	Debrids  []Debrid `json:"debrids,omitzero"`

	Arrs        []Arr       `json:"arrs,omitzero"`
	Usenet      Usenet      `json:"usenet,omitzero"`      // Usenet configuration
	QBitTorrent QBitTorrent `json:"qbittorrent,omitzero"` // Deprecated: use Manager instead
	Rclone      Rclone      `json:"rclone,omitzero"`      // Deprecated: use Mounts instead
	Mount       Mount       `json:"mount,omitzero"`
	NFS         NFS         `json:"nfs,omitzero"`
	SMB         SMB         `json:"smb,omitzero"`
	ShareCache  ShareCache  `json:"share_cache,omitzero"` // Read cache shared by the NFS and SMB exports

	AllowedExt         []string `json:"allowed_file_types,omitempty"`
	AllowSamples       bool     `json:"allow_samples,omitempty"`
	MinFileSize        string   `json:"min_file_size,omitempty"`
	MaxFileSize        string   `json:"max_file_size,omitempty"`
	MaxDownloadSpeed   string   `json:"max_download_speed,omitempty"`
	RemoveStalledAfter string   `json:"remove_stalled_after,omitzero"`
	EnableWebdavAuth   bool     `json:"enable_webdav_auth,omitempty"`
	UseAuth            bool     `json:"use_auth,omitempty"`
	NZBUserAgent       string   `json:"nzb_user_agent,omitempty"` // User agent for downloading NZBs
	Auth               *Auth    `json:"-"`

	DisableWebDav bool `json:"disable_webdav,omitempty"`

	// SharedDirMode and SharedFileMode are octal modes for the trees other
	// services use: download and symlink folders, the STRM export and mount
	// points. Empty means DefaultSharedDirMode / DefaultSharedFileMode.
	SharedDirMode  string `json:"shared_dir_mode,omitempty"`
	SharedFileMode string `json:"shared_file_mode,omitempty"`

	// TLSCAFile is a PEM bundle of extra certificate authorities trusted for
	// outgoing TLS (debrid, *arr, usenet), e.g. a LAN CA or a self-signed
	// *arr certificate. Certificates are always verified.
	TLSCAFile string `json:"tls_ca_file,omitempty"`

	// Notifications configuration
	Notifications Notifications `json:"notifications"`

	// Deprecated: Use Notifications.WebhookURL instead
	DiscordWebhook string `json:"discord_webhook_url,omitempty"`
	// Deprecated: Use Notifications.CallbackURL instead
	CallbackURL string `json:"callback_url,omitempty"`

	// Manager settings
	DownloadFolder        string                   `json:"download_folder,omitempty"`
	RefreshInterval       string                   `json:"refresh_interval,omitempty"`
	MaxActiveDownloads    int                      `json:"max_active_downloads,omitempty"`
	SkipPreCache          bool                     `json:"skip_pre_cache,omitempty"`
	AlwaysRmTrackerUrls   bool                     `json:"always_rm_tracker_urls,omitempty"`
	Categories            []string                 `json:"categories,omitempty"`
	FolderNaming          WebDavFolderNaming       `json:"folder_naming,omitempty"`
	CustomFolders         map[string]CustomFolders `json:"custom_folders,omitempty"` // Deprecated: migrated to VirtualFolders.
	VirtualFolders        []VirtualFolder          `json:"virtual_folders,omitempty"`
	DefaultDownloadAction DownloadAction           `json:"default_download_action,omitempty"`

	CategoryDownloadActions map[string]DownloadAction `json:"category_download_actions,omitempty"`

	RefreshDirs string `json:"refresh_dirs,omitempty"`
	Retries     int    `json:"retries,omitempty"`

	Repair RepairConfig `json:"repair,omitzero"`
	Prune  Prune        `json:"prune,omitzero"`

	Strm Strm `json:"strm,omitzero"`

	Hearsay Hearsay `json:"hearsay,omitzero"`

	// QueueCleanup is the global arr queue-cleanup policy (see CleanupQueue).
	QueueCleanup QueueCleanup `json:"queue_cleanup"`
}

// JSONFile is the path of config.json.
func (c *Config) JSONFile() string {
	return filepath.Join(c.meta.dir, "config.json")
}
func (c *Config) AuthFile() string {
	return filepath.Join(c.meta.dir, "auth.json")
}

func (c *Config) TorrentsFile() string {
	return filepath.Join(c.meta.dir, "torrents.json")
}

func (c *Config) load(lookup LookupEnv) error {
	// Load the config file
	// Read the JSON config file directly
	configFile := c.JSONFile()
	fmt.Fprintf(os.Stdout, "Loading config from %s\n", configFile)
	data, err := os.ReadFile(configFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// First run: start from the built-in defaults, then fall through so
		// the environment overrides apply before the file is first written.
		fmt.Fprintf(os.Stdout, "Config file not found, creating a new one at %s\n", configFile)
		if createConfigErr := c.createConfig(); createConfigErr != nil {
			return fmt.Errorf("failed to create config file: %w", createConfigErr)
		}
	case err != nil:
		return fmt.Errorf("error reading config file: %w", err)
	default:
		if unmarshalErr := json.Unmarshal(data, c); unmarshalErr != nil {
			return fmt.Errorf("error parsing config JSON: %w", unmarshalErr)
		}
	}
	if secretsErr := c.readSecrets(data); secretsErr != nil {
		return secretsErr
	}
	hadStrmSecret := c.Strm.Secret != ""
	hadSessionSecret := !c.SessionSecret.IsZero()

	// Apply environment variable overrides first so setDefaults() (which,
	// e.g., decides whether to eagerly load Auth based on UseAuth) sees the
	// final values rather than whatever was persisted to disk.
	e := env{lookup: lookup}
	c.meta.secretKey = e.get("SECRET_KEY")
	fileOnly, cloneErr := c.Clone()
	if cloneErr != nil {
		return cloneErr
	}
	c.applyEnvOverrides(e)

	// Set defaults for any missing values
	c.setDefaults()
	if envErr := c.trackEnvOverrides(fileOnly); envErr != nil {
		return envErr
	}

	if checkErr := c.CheckLoadable(); checkErr != nil {
		return checkErr
	}

	if c.meta.readOnly {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return c.Save()
	}
	// Save new signing secrets so signatures remain valid after a restart.
	if !hadStrmSecret || !hadSessionSecret {
		return c.writeSecrets()
	}
	return nil
}

func (c *Config) DownloadActionFor(category string) DownloadAction {
	if action, ok := c.CategoryDownloadActions[category]; ok {
		return action
	}
	return c.DefaultDownloadAction
}

func (a DownloadAction) Valid() bool {
	switch a {
	case DownloadActionSymlink, DownloadActionDownload, DownloadActionNone:
		return true
	}
	return false
}

func validateCategoryDownloadActions(actions map[string]DownloadAction) error {
	for category, action := range actions {
		if !action.Valid() {
			return fmt.Errorf("category_download_actions[%q]: unknown action %q", category, action)
		}
	}
	return nil
}

// CheckLoadable runs the checks Load enforces, so a configuration that
// fails them is never saved: an invalid DFS size or duration (which would
// silently disable cache enforcement), shared mode, TLS CA file or debrid
// proxy. It also parses the shared modes. Errors name the field.
func (c *Config) CheckLoadable() error {
	if err := c.Mount.DFS.Validate(); err != nil {
		return err
	}
	if err := c.parseModes(); err != nil {
		return err
	}
	if _, err := c.TLSClientConfig(); err != nil {
		return err
	}
	if err := validateDebridProxies(c.Debrids); err != nil {
		return err
	}
	if err := validateCategoryDownloadActions(c.CategoryDownloadActions); err != nil {
		return err
	}
	if _, err := parseDownloadSpeed(c.MaxDownloadSpeed); err != nil {
		return err
	}
	return c.Prune.validate(c.Strm.Enabled)
}

func (c *Config) Validate() error {
	if err := validateDebrids(c.Debrids); err != nil {
		return err
	}

	if err := validateUsenet(c.Usenet.Providers); err != nil {
		return err
	}

	if c.DownloadFolder == "" {
		return errors.New("download folder is required")
	}

	// If either debrid or usenet is enabled, at least one must be configured
	if len(c.Debrids) == 0 && len(c.Usenet.Providers) == 0 {
		return errors.New("at least one debrid provider or usenet provider must be configured")
	}

	if err := c.ValidateVirtualFolders(); err != nil {
		return err
	}

	return nil
}

// GenerateAPIToken creates a new random API token.
func GenerateAPIToken() (string, error) {
	bytes := make([]byte, secretBytes) // 256-bit token
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func (c *Config) GetMinFileSize() int64 {
	// 0 means no limit
	if c.MinFileSize == "" {
		return 0
	}
	s, err := ParseSize(c.MinFileSize)
	if err != nil {
		return 0
	}
	return s
}

func (c *Config) GetMaxFileSize() int64 {
	// 0 means no limit
	if c.MaxFileSize == "" {
		return 0
	}
	s, err := ParseSize(c.MaxFileSize)
	if err != nil {
		return 0
	}
	return s
}

func (c *Config) GetMaxDownloadSpeed() int64 {
	speed, err := parseDownloadSpeed(c.MaxDownloadSpeed)
	if err != nil {
		return 0
	}
	return speed
}

func parseDownloadSpeed(value string) (int64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	speed, err := ParseSize(value)
	if err != nil {
		return 0, fmt.Errorf("invalid max download speed %q: %w", value, err)
	}
	if speed < 0 || strings.HasPrefix(strings.TrimSpace(value), "-") {
		return 0, fmt.Errorf("invalid max download speed %q: it is negative or too large", value)
	}
	return speed, nil
}

func (c *Config) SecretKey() string {
	return cmp.Or(c.meta.secretKey, c.SessionSecret.Reveal())
}

// GetAuth returns a copy of the authentication settings.
func (c *Config) GetAuth() *Auth {
	if !c.UseAuth {
		return nil
	}
	if c.Auth != nil {
		return new(*c.Auth)
	}
	auth := &Auth{}
	if data, err := os.ReadFile(c.AuthFile()); err == nil {
		_ = json.Unmarshal(data, auth)
	}
	return auth
}

// SaveAuth gives the credentials a new SessionVersion and persists them to
// auth.json. Inside a Store.Update edit the write is deferred until the update
// has passed validation and been saved.
func (c *Config) SaveAuth(auth *Auth) error {
	if auth == nil {
		return errors.New("authentication settings are required")
	}
	updated := *auth
	updated.SessionVersion = rand.Text()
	record := authRecord(updated)
	if c.meta.envAPIToken != "" && record.APIToken == c.meta.envAPIToken {
		record.APIToken = c.meta.fileAPIToken
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if c.meta.stagingAuth {
		if c.meta.readOnly {
			return errReadOnly
		}
		c.meta.stagedAuth = data
	} else if writeFileErr := c.writeFile(c.AuthFile(), data); writeFileErr != nil {
		return writeFileErr
	}
	c.Auth = &updated
	return nil
}

// NeedsAuth reports whether auth is enabled but no credential has been set up
// yet. That is the only state in which registration is open.
func (c *Config) NeedsAuth() bool {
	if !c.UseAuth {
		return false
	}
	if c.Auth == nil {
		return true
	}
	if c.Auth.TokenOnly {
		return c.Auth.APIToken == ""
	}
	return c.Auth.Username == "" || c.Auth.Password == ""
}

// migrateQBitTorrentToManager migrates deprecated QBitTorrent config to Manager
// This ensures backward compatibility with existing configs.
func (c *Config) migrateQBitTorrentToManager() {
	// If Manager fields are not set but QBitTorrent fields are, migrate them
	if c.DownloadFolder == "" && c.QBitTorrent.DownloadFolder != "" {
		c.DownloadFolder = c.QBitTorrent.DownloadFolder
	}

	if len(c.Categories) == 0 && len(c.QBitTorrent.Categories) > 0 {
		c.Categories = c.QBitTorrent.Categories
	}

	if c.RefreshInterval == "" && c.QBitTorrent.RefreshInterval > 0 {
		c.RefreshInterval = fmt.Sprintf("%ds", c.QBitTorrent.RefreshInterval)
	}

	if !c.SkipPreCache && c.QBitTorrent.SkipPreCache {
		c.SkipPreCache = c.QBitTorrent.SkipPreCache
	}

	if !c.AlwaysRmTrackerUrls && c.QBitTorrent.AlwaysRmTrackerUrls {
		c.AlwaysRmTrackerUrls = c.QBitTorrent.AlwaysRmTrackerUrls
	}

	// Set default download folder if not set
	if c.DownloadFolder == "" {
		c.DownloadFolder = filepath.Join(c.meta.dir, "downloads")
	}

	// Set default categories if not set
	if len(c.Categories) == 0 {
		c.Categories = []string{"sonarr", "radarr"}
	}

	// Set default refresh interval if not set
	if c.RefreshInterval == "" {
		c.RefreshInterval = "30s"
	}
}

// migrateNotifications migrates deprecated DiscordWebhook and CallbackURL to Notifications
// This ensures backward compatibility with existing configs.
func (c *Config) migrateNotifications() {
	// Migrate deprecated webhook URL to Notifications
	if c.Notifications.WebhookURL == "" && c.DiscordWebhook != "" {
		c.Notifications.WebhookURL = c.DiscordWebhook
		c.Notifications.Enabled = true
	}

	// Migrate deprecated callback URL to Notifications
	if c.Notifications.CallbackURL == "" && c.CallbackURL != "" {
		c.Notifications.CallbackURL = c.CallbackURL
		c.Notifications.Enabled = true
	}

	// Auto-enable notifications if any URL is configured
	if c.Notifications.WebhookURL != "" || c.Notifications.CallbackURL != "" {
		c.Notifications.Enabled = true
	}
}

func (c *Config) setDefaults() {
	if c.SessionSecret.IsZero() {
		var key [secretBytes]byte
		_, _ = rand.Read(key[:])
		c.SessionSecret = NewSecret(hex.EncodeToString(key[:]))
	}
	// Migrate deprecated fields to Manager (backward compatibility)
	c.migrateQBitTorrentToManager()
	c.migrateNotifications()
	c.MigrateVirtualFolders()

	if c.DefaultDownloadAction == "" {
		c.DefaultDownloadAction = DownloadActionSymlink
	}
	if c.MaxActiveDownloads <= 0 {
		c.MaxActiveDownloads = defaultMaxActiveDownloads
	}

	for i, debrid := range c.Debrids {
		c.Debrids[i] = c.updateDebrid(debrid)
	}

	// Set usenet defaults
	c.updateUsenetConfig()

	c.migrateLegacyMountSettings()

	// Set default allowed extensions if not set in Manager
	if len(c.AllowedExt) == 0 {
		c.AllowedExt = getDefaultExtensions()
	}

	// Set default error threshold for multi-debrid switching
	if c.Retries == 0 {
		c.Retries = defaultRetries // consecutive errors before switching
	}

	c.QueueCleanup.Rules = mergeQueueCleanupRules(c.QueueCleanup.Rules)

	c.setServerDefaults()
	c.setRcloneMountDefaults()
	c.setDFSMountDefaults()
	c.setAuthDefaults()

	// Set folder naming from first debrid if available
	if len(c.Debrids) > 0 && c.FolderNaming == "" {
		c.FolderNaming = WebDavFolderNaming(c.Debrids[0].FolderNaming)
	}

	c.setNFSDefaults()
	c.setSMBDefaults()
	c.setShareCacheDefaults()

	c.applyRepairDefaults()
	c.applyPruneDefaults()
	c.setStrmDefaults()
}

// migrateLegacyMountSettings fills mount settings from the deprecated
// top-level rclone section and the first debrid's per-provider fields.
func (c *Config) migrateLegacyMountSettings() {
	firstDebrid := Debrid{}
	if len(c.Debrids) > 0 {
		firstDebrid = c.Debrids[0]
	}

	if c.Mount.Type == "" && c.Rclone.Enabled {
		c.Mount.Type = MountTypeRclone
		c.Mount.Rclone = c.Rclone
	}

	// debrid.Folder is usually {mount_path}/{debrid_name}/__all__ or
	// {mount_path}/{debrid_name}/torrents
	if c.Mount.MountPath == "" && len(c.Debrids) > 0 {
		c.Mount.MountPath = filepath.Dir(filepath.Clean(firstDebrid.Folder))
	}

	// Move WebDav global settings to Manager if not set
	c.Mount.ExternalRclone.RCUrl = cmp.Or(c.Mount.ExternalRclone.RCUrl, firstDebrid.RcURL)
	c.Mount.ExternalRclone.RCUsername = cmp.Or(c.Mount.ExternalRclone.RCUsername, firstDebrid.RcUser)
	c.Mount.ExternalRclone.RCPassword = cmp.Or(c.Mount.ExternalRclone.RCPassword, firstDebrid.RcPass)

	if c.FolderNaming == "" {
		c.FolderNaming = WebDavFolderNaming(firstDebrid.FolderNaming)
	}
}

// setServerDefaults normalizes URLBase to "/.../" and fills port and log level.
func (c *Config) setServerDefaults() {
	if c.URLBase == "" {
		c.URLBase = "/"
	}
	if !strings.HasPrefix(c.URLBase, "/") {
		c.URLBase = "/" + c.URLBase
	}
	if !strings.HasSuffix(c.URLBase, "/") {
		c.URLBase += "/"
	}
	if c.Port == "" {
		c.Port = DefaultPort
	}
	if c.LogLevel == "" {
		c.LogLevel = DefaultLogLevel
	}
	c.SharedDirMode = cmp.Or(c.SharedDirMode, DefaultSharedDirMode)
	c.SharedFileMode = cmp.Or(c.SharedFileMode, DefaultSharedFileMode)
}

func (c *Config) setRcloneMountDefaults() {
	if c.Mount.Type != MountTypeRclone {
		return
	}
	r := &c.Mount.Rclone
	// mount.rclone (and its RCLONE__* env vars) wins; the deprecated
	// top-level rclone section only fills gaps, then the defaults.
	r.Port = cmp.Or(r.Port, c.Rclone.Port, DefaultRclonePort)
	if r.AsyncRead == nil {
		r.AsyncRead = new(true)
	}
	r.VfsCacheMode = cmp.Or(r.VfsCacheMode, "off")
	if r.UID == 0 {
		r.UID = currentUID()
	}
	if r.GID == 0 {
		r.GID = currentGID()
	}
	if r.Transfers == 0 {
		r.Transfers = defaultRcloneTransfers
	}
	if r.VfsCacheMode != "off" {
		// Clean cache every minute
		r.VfsCachePollInterval = cmp.Or(r.VfsCachePollInterval, c.Rclone.VfsCachePollInterval, "1m")
	}
	r.DirCacheTime = cmp.Or(r.DirCacheTime, c.Rclone.DirCacheTime, "5m")
	r.LogLevel = cmp.Or(r.LogLevel, c.Rclone.LogLevel, strings.ToUpper(DefaultLogLevel))
}

func (c *Config) setDFSMountDefaults() {
	if c.Mount.Type != MountTypeDFS {
		return
	}
	d := &c.Mount.DFS
	d.ChunkSize = cmp.Or(d.ChunkSize, DefaultDFSChunkSize)
	d.ReadAheadSize = cmp.Or(d.ReadAheadSize, DefaultDFSReadAheadSize)
	d.CacheExpiry = cmp.Or(d.CacheExpiry, DefaultDFSCacheExpiry)
	d.DiskCacheSize = cmp.Or(d.DiskCacheSize, DefaultDFSDiskCacheSize)
	if d.UID == 0 {
		d.UID = currentUID()
	}
	if d.GID == 0 {
		d.GID = currentGID()
	}
}

// setAuthDefaults loads auth.json and mints an API token when auth is enabled
// and none exists.
func (c *Config) setAuthDefaults() {
	c.Auth = c.GetAuth()
	if !c.UseAuth {
		return
	}
	if c.Auth == nil {
		c.Auth = &Auth{}
	}
	if c.Auth.APIToken == "" {
		if token, err := GenerateAPIToken(); err == nil {
			c.Auth.APIToken = token
			// Save the updated auth config
			_ = c.SaveAuth(c.Auth)
		}
	}
}

// currentUID returns the process uid for mount ownership. Windows reports -1,
// which maps to 4294967295 (rclone's "current user" on Windows).
func currentUID() uint32 { return idToUint32(os.Getuid()) }

// currentGID is currentUID for the group; Windows has no gid, so the uid is
// used there, as before.
func currentGID() uint32 {
	if runtime.GOOS == "windows" {
		return currentUID()
	}
	return idToUint32(os.Getgid())
}

// idToUint32 converts an OS id, mapping -1 (and anything out of range) to
// MaxUint32 exactly as the previous unchecked uint32(id) did for -1.
func idToUint32(id int) uint32 {
	if id < 0 || id > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(id)
}

func (c *Config) applyRepairDefaults() {
	if c.Repair.Source == "" {
		c.Repair.Source = RepairSourceArr
	}
	if c.Repair.Workers <= 0 {
		c.Repair.Workers = 5
	}
	if c.Repair.Strategy == "" {
		c.Repair.Strategy = "per_entry"
	}
	if c.Repair.RecheckInterval == "" {
		c.Repair.RecheckInterval = "168h"
	}

	if c.Repair.NNTPConnectionPercent == 0 {
		c.Repair.NNTPConnectionPercent = 20
	}
}

func (c *Config) Save() error {
	c.setDefaults()
	data, err := c.fileJSON()
	if err != nil {
		return err
	}
	// Secrets first: config.json no longer carries the signing secrets, so
	// it must be safe in secrets.json before an older config.json that
	// still holds it is replaced.
	if secretsErr := c.writeSecrets(); secretsErr != nil {
		return secretsErr
	}
	if writeFileErr := c.writeFile(c.JSONFile(), data); writeFileErr != nil {
		fmt.Fprintf(os.Stderr, "Failed to write config file: %v\n", writeFileErr)
		return writeFileErr
	}
	return nil
}

// clearHotFields zeroes every field that can be applied at runtime without a
// full service restart. It is used by RequiresRestart so that only the
// remaining ("cold") fields participate in the change comparison.
//
// IMPORTANT: any new Config field defaults to "cold" (restart-required) unless
// it is added here. That is deliberate — it is always safe to fall back to a
// restart, but never safe to skip one for a field that needs it.
func clearHotFields(c *Config) {
	// Auth lives in auth.json and is preserved separately by the caller.
	c.Auth = nil

	// The staged auth write is bookkeeping of one Store.Update. A snapshot
	// copied inside the edit callback carries it; the published one does not.
	c.meta.stagingAuth = false
	c.meta.stagedAuth = nil

	// AppURL is only read live (e.g. STRM URL generation in the downloader);
	// it is never cached in a service struct, so it applies without a restart.
	c.AppURL = ""

	// Auth toggles are evaluated live per-request by every auth middleware
	// (main app, qbit, sabnzbd, and webdav), so they apply without a restart.
	c.UseAuth = false
	c.EnableWebdavAuth = false

	// These settings are read from the current snapshot or applied explicitly.
	// Worker limits, schedules, retry limits, and notification clients need a restart.
	c.Arrs = nil
	c.AllowedExt = nil
	c.AllowSamples = false
	c.MinFileSize = ""
	c.MaxFileSize = ""
	c.MaxDownloadSpeed = ""
	c.NZBUserAgent = ""
	c.SkipPreCache = false
	c.FolderNaming = ""
	c.CustomFolders = nil
	c.VirtualFolders = nil
	c.DefaultDownloadAction = ""
	c.CategoryDownloadActions = nil
	c.RefreshDirs = ""
	c.Repair = RepairConfig{}

	// STRM settings are read live on every URL build, stream request, and
	// reconciler pass; a config change triggers a resweep, not a restart.
	c.Strm = Strm{}

	// Queue cleanup rules are read live from the config store inside CleanupQueue,
	// so changes apply on the next cleanup cycle without a restart.
	c.QueueCleanup = QueueCleanup{}

	// Deprecated, migrated into Manager fields above.
	c.QBitTorrent = QBitTorrent{}

	// Usenet is mostly cold (providers, connection pool sizing, socket buffers,
	// and the streaming buffer pool are all established at startup). But the
	// availability sampling percentages are read live on each repair/import
	// check (see Usenet.CheckFile / checkNZBAvailability), so they apply without
	// a restart. Everything else in Usenet stays restart-required.
	c.Usenet.MaxConnections = 0
	c.Usenet.AvailabilitySamplePercent = 0
	c.Usenet.ImportAvailabilitySamplePercent = 0
}

// RequiresRestart reports whether applying n on top of c needs a full service
// restart (re-binding the HTTP listener, recreating debrid/usenet clients, or
// re-mounting the filesystem). It returns false when only runtime-applicable
// ("hot") fields changed. Update publishes these fields without a restart.
//
// Both configs are compared after their defaults have been applied (see
// setDefaults / Save), so callers should persist n before calling this.
func (c *Config) RequiresRestart(n *Config) bool {
	a, b := *c, *n
	clearHotFields(&a)
	clearHotFields(&b)
	return !reflect.DeepEqual(a, b)
}

func (c *Config) createConfig() error {
	// Create the directory if it doesn't exist
	if !c.meta.readOnly {
		if err := os.MkdirAll(c.meta.dir, 0o750); err != nil {
			return fmt.Errorf("failed to create config directory: %w", err)
		}
	}
	c.URLBase = "/"
	c.Port = DefaultPort
	c.LogLevel = DefaultLogLevel
	c.UseAuth = true
	return nil
}

func (c *Config) SetupComplete() error {
	return c.Validate()
}

func (c *Config) SetupError() string {
	if err := c.Validate(); err != nil {
		return err.Error()
	}
	return ""
}
