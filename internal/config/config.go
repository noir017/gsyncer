// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 noir017

// Package config loads, validates, and saves the TOML configuration.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"gsyncer/internal/schedule"
)

// Local-side data models. They decide one thing only: whether rsync is allowed
// to delete from current/.
//
//   - LocalModeMirror keeps current/ byte-identical to the remote (rsync
//     --delete). The remote is the source of truth; history lives in snapshots.
//   - LocalModeArchive drops --delete, so current/ only ever grows. The local
//     copy is the source of truth and files removed remotely — or moved out of
//     the remote's rolling window entirely — are kept forever.
//
// This is orthogonal to Sync.RemoveSourceFiles, which decides whether the
// *remote* is emptied after a successful transfer; see Config.Validate for the
// one combination of the two that is rejected.
const (
	LocalModeMirror  = "mirror"
	LocalModeArchive = "archive"
)

// What a scheduled run (`gsyncer tick`) does when the host cannot be reached.
//
//   - OfflineForce (default) does not probe: the sync starts on time and an
//     unreachable host fails it like any other error, which alerts. Right for
//     always-on servers, where "offline" is itself the incident.
//   - OfflineRetry probes first and, if the host is unreachable, tries again
//     after offline_retry_interval until it succeeds, offline_retry_limit is
//     spent, or the next scheduled occurrence takes over. Giving up alerts.
//   - OfflineSkip probes first and silently drops the occurrence.
//
// Manual `gsyncer sync` never consults this: a sync you asked for runs now.
const (
	OfflineForce = "force"
	OfflineRetry = "retry"
	OfflineSkip  = "skip"
)

// ScheduleManual as an entry's schedule opts it out of an inherited
// defaults.schedule, leaving it for manual `gsyncer sync` only.
const ScheduleManual = "manual"

// DefaultOfflineRetryInterval applies when on_offline = "retry" names no
// interval. minOfflineRetryInterval is the tick granularity: `gsyncer tick`
// runs once a minute, so anything finer cannot be honoured.
const (
	DefaultOfflineRetryInterval = 30 * time.Minute
	minOfflineRetryInterval     = time.Minute
)

// StarterTemplate is a commented example config written by `gsyncer init`. It
// decodes to a valid, empty-of-entries config (so `gsyncer list` works right
// after init); users uncomment the [[sync]] block to add their first entry.
const StarterTemplate = `# gsyncer 配置文件
# 每个 [[sync]] 块描述一个「远程目录 -> 本地目录」的备份任务。
# 去掉下面示例块的注释并按需修改即可。

[defaults]
  ssh_port = 22                    # 未在条目中指定时使用的默认 SSH 端口

  # 排程：由 cron 每分钟调用一次 gsyncer tick，到点的条目才会同步（条目可覆盖）。
  # schedule   = "5 3 * * 2"       # 标准 5 字段 cron，按本机时区；不设 = 仅手动同步
  # on_offline = "force"           # 到点时主机不在线：force 照常同步（失败即报警，默认）
  #                                #   retry 按 offline_retry_interval 重试 / skip 跳过本次

  [defaults.retention]             # 默认 GFS 保留策略（条目可覆盖）
    recent     = 7                 # 保留最近的 7 份快照
    monthly    = 6                 # 含快照的最近 6 个月各留最新一份
    semiannual = 2
    yearly     = 2

[log]
  keep_days  = 30                  # 运行日志保留天数（0 = 不按天清理）
  keep_count = 100                 # 运行日志保留份数（0 = 不按份数清理）

# --- 示例条目（去掉注释后启用）---
# [[sync]]
#   name        = "web"
#   host        = "1.2.3.4"
#   port        = 22
#   user        = "deploy"
#   identity    = "~/.ssh/id_ed25519"
#   remote_path = "/srv/www"
#   local_path  = "/data/backups/web"   # 必须是绝对路径
#   rsync_path  = "sudo -n rsync"       # 可选：远端用 sudo 读取，备份登录用户读不到的文件（需免密 sudo）
#   strict_host_key = false
#   ignore      = ["node_modules/", "__pycache__/", "*.log"]
#
#   [sync.retention]                    # 可选：覆盖默认保留策略，未填字段回退到 defaults
#     recent = 14

# --- 归档模式示例：远端是滚动窗口，本地是永久归档 ---
# 适用于远端磁盘装不下自己的历史（如 SBC 上的监控录像）：同步后删掉远端源文件，
# 本地 current/ 只增不减地累积全部历史。
# [[sync]]
#   name        = "cam"
#   host        = "192.168.1.50"
#   user        = "root"
#   remote_path = "/mnt/sd/record"
#   local_path  = "/data/backups/cam"
#   local_mode          = "archive"     # current/ 不做 --delete，只增不减
#   remove_source_files = true          # 传输成功后删除远端源文件，腾出空间

# --- 不常在线的主机示例：笔记本每周一 16:00 备份，关机就每天 16:00 重试 ---
# [[sync]]
#   name        = "laptop-docs"
#   host        = "192.168.1.60"
#   user        = "me"
#   remote_path = "/home/me/docs"
#   local_path  = "/data/backups/laptop-docs"
#   schedule    = "0 16 * * 1"          # 覆盖 defaults.schedule；"manual" = 仅手动
#   on_offline  = "retry"               # 不在线就重试，直到成功或下一个排程点到来
#   offline_retry_interval = "24h"      # 重试间隔（Go 时长：30m、2h、24h）
#   offline_retry_limit    = 0          # 每次排程最多重试几次；0 = 不限
`

// Retention is the resolved keep-count for each layer.
type Retention struct {
	Recent     int `toml:"recent"`
	Monthly    int `toml:"monthly"`
	Semiannual int `toml:"semiannual"`
	Yearly     int `toml:"yearly"`
}

// RetentionOverride is a partial retention; nil fields fall back to defaults.
type RetentionOverride struct {
	Recent     *int `toml:"recent"`
	Monthly    *int `toml:"monthly"`
	Semiannual *int `toml:"semiannual"`
	Yearly     *int `toml:"yearly"`
}

// LogConfig controls old-log cleanup.
type LogConfig struct {
	KeepDays  int `toml:"keep_days"`
	KeepCount int `toml:"keep_count"`
}

// defaultJobs is the fallback concurrency for SyncMany when defaults.jobs is
// unset (<= 0). Kept conservative: the typical deploy target is a small VPS, and
// each concurrent entry spawns an rsync+ssh pair, so 2 balances speed-up against
// memory/disk/SSH contention. Override via defaults.jobs or `sync --jobs`.
const defaultJobs = 2

// NotifyConfig controls run-completion notifications. Nothing is sent until a
// webhook or command is configured, so a config without this table stays
// silent.
type NotifyConfig struct {
	// OnFailure/OnWarning/OnSuccess gate when a notification fires. A run is a
	// failure when any entry failed, a warning when none failed but some
	// completed with a warning (rsync exit 23), and a success otherwise
	// (skipped-only runs count as success).
	OnFailure bool `toml:"on_failure"`
	OnSuccess bool `toml:"on_success"`
	// OnWarning is a pointer so an unset key defaults to on: a backup that
	// quietly misses files is what this alert exists for. Use EffectiveOnWarning.
	OnWarning *bool `toml:"on_warning"`
	// Webhook, if set, receives a POST with a JSON body describing the run.
	Webhook string `toml:"webhook"`
	// Command, if set, is run via `sh -c`; run metadata is passed as GSYNC_*
	// environment variables (see internal/notify).
	Command string `toml:"command"`
}

// EffectiveOnWarning resolves on_warning, which defaults to true when unset.
func (n NotifyConfig) EffectiveOnWarning() bool {
	return n.OnWarning == nil || *n.OnWarning
}

// Defaults holds project-wide defaults.
type Defaults struct {
	SSHPort  int    `toml:"ssh_port"`
	Jobs     int    `toml:"jobs"`
	Compress bool   `toml:"compress"`
	Bwlimit  int    `toml:"bwlimit"`   // rsync --bwlimit in KB/s; 0 = unlimited
	PreSync  string `toml:"pre_sync"`  // shell command run before each entry's rsync
	PostSync string `toml:"post_sync"` // shell command run after a successful sync
	// LocalMode is the default local-side data model ("mirror" or "archive");
	// "" means mirror, keeping existing configs on today's behaviour.
	LocalMode string `toml:"local_mode"`
	// RemoveSourceFiles is the default for deleting remote source files after a
	// successful transfer. Off unless explicitly enabled.
	RemoveSourceFiles bool `toml:"remove_source_files"`
	// Schedule is the default cron expression (5 fields, local time) on which
	// `gsyncer tick` runs entries; "" leaves entries without their own schedule
	// manual-only.
	Schedule string `toml:"schedule"`
	// OnOffline is the default offline handling for scheduled runs
	// (OfflineForce / OfflineRetry / OfflineSkip); "" means force.
	OnOffline string `toml:"on_offline"`
	// OfflineRetryInterval is a Go duration ("30m", "24h"); "" means
	// DefaultOfflineRetryInterval.
	OfflineRetryInterval string `toml:"offline_retry_interval"`
	// OfflineRetryLimit caps retries per scheduled occurrence; 0 keeps retrying
	// until the next occurrence.
	OfflineRetryLimit int       `toml:"offline_retry_limit"`
	Retention         Retention `toml:"retention"`
}

// EffectiveJobs resolves the concurrency for a run: a positive defaults.jobs
// wins, otherwise defaultJobs. Callers may still override with a CLI flag.
func (d Defaults) EffectiveJobs() int {
	if d.Jobs > 0 {
		return d.Jobs
	}
	return defaultJobs
}

// Sync is one remote-folder sync entry.
type Sync struct {
	Name          string             `toml:"name"`
	Host          string             `toml:"host"`
	Port          int                `toml:"port"`
	User          string             `toml:"user"`
	Identity      string             `toml:"identity"`
	RemotePath    string             `toml:"remote_path"`
	RsyncPath     string             `toml:"rsync_path"` // remote rsync command (--rsync-path), e.g. "sudo -n rsync"; "" = rsync
	LocalPath     string             `toml:"local_path"`
	Ignore        []string           `toml:"ignore"`
	StrictHostKey bool               `toml:"strict_host_key"`
	Compress      *bool              `toml:"compress"`
	Bwlimit       int                `toml:"bwlimit"`   // overrides defaults.bwlimit; 0 = inherit
	PreSync       string             `toml:"pre_sync"`  // overrides defaults.pre_sync; "" = inherit
	PostSync      string             `toml:"post_sync"` // overrides defaults.post_sync; "" = inherit
	Retention     *RetentionOverride `toml:"retention"`
	// LocalMode selects the local-side data model: "mirror" (current/ tracks the
	// remote via --delete, the default) or "archive" (current/ only grows).
	// "" inherits defaults.local_mode.
	LocalMode string `toml:"local_mode"`
	// RemoveSourceFiles asks rsync to delete each remote source file it has
	// successfully transferred, for remotes too small to hold their own history.
	// nil inherits defaults.remove_source_files.
	RemoveSourceFiles *bool `toml:"remove_source_files"`
	// Schedule overrides defaults.schedule; "" inherits, ScheduleManual opts out.
	Schedule string `toml:"schedule"`
	// OnOffline overrides defaults.on_offline; "" inherits.
	OnOffline string `toml:"on_offline"`
	// OfflineRetryInterval overrides defaults.offline_retry_interval; "" inherits.
	OfflineRetryInterval string `toml:"offline_retry_interval"`
	// OfflineRetryLimit overrides defaults.offline_retry_limit; nil inherits (a
	// pointer so an entry can override a default limit back to 0 = unlimited).
	OfflineRetryLimit *int `toml:"offline_retry_limit"`
}

// Config is the whole file.
type Config struct {
	Defaults Defaults     `toml:"defaults"`
	Log      LogConfig    `toml:"log"`
	Notify   NotifyConfig `toml:"notify"`
	Sync     []Sync       `toml:"sync"`
	// Warnings holds non-fatal issues surfaced at load time (e.g. an
	// over-permissive identity key). Not persisted: toml:"-" keeps Save from
	// writing it back into the config file.
	Warnings []string `toml:"-"`
}

// Load decodes and validates a config file.
func Load(path string) (*Config, error) {
	var c Config
	if _, err := toml.DecodeFile(path, &c); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("config file not found at %s; run 'gsyncer init' to create one, or pass -config <path>", path)
		}
		return nil, err
	}
	// Expand a leading ~ in local_path so a value like "~/backups" resolves to a
	// real absolute directory instead of silently creating a literal "./~" tree
	// that rsync --delete then mirrors into.
	for i := range c.Sync {
		c.Sync[i].LocalPath = ExpandHome(c.Sync[i].LocalPath)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Save writes the config as TOML atomically: it encodes to a temp file in the
// same directory and renames it into place, so a crash or disk-full mid-write
// can never truncate or corrupt the live config that cron runs depend on.
func Save(path string, c *Config) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.toml.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename succeeds
	if err := toml.NewEncoder(tmp).Encode(c); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// hasCtrlOrNUL reports whether s contains a NUL or ASCII control character.
// Such bytes in a path are almost always an injection attempt or corruption:
// remote_path is handed to a remote shell and local_path drives rsync --delete
// and prune, so a stray newline or NUL could truncate/redirect either.
func hasCtrlOrNUL(s string) bool {
	for _, r := range s {
		if r == 0 || r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// checkRetention returns an error if any retention field is negative.
func checkRetention(ctx string, r Retention) error {
	fields := []struct {
		name string
		val  int
	}{
		{"recent", r.Recent},
		{"monthly", r.Monthly},
		{"semiannual", r.Semiannual},
		{"yearly", r.Yearly},
	}
	for _, f := range fields {
		if f.val < 0 {
			return fmt.Errorf("%s: retention %s must be >= 0", ctx, f.name)
		}
	}
	return nil
}

// IdentityIssue returns a non-fatal description of a problem with the entry's
// identity file, or "" if the identity is empty or fine. An inaccessible key is
// an environment concern (e.g. editing a deploy config on another machine), not
// a structural config error, so callers treat this as a warning — see Validate.
func (s Sync) IdentityIssue() string {
	if s.Identity == "" {
		return ""
	}
	path := ExpandHome(s.Identity)
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf("identity %s not accessible: %v", path, err)
	}
	// A private key readable by group/other is a security hole; ssh may also
	// refuse to use it. Surface it rather than let a cron run fail opaquely.
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Sprintf("identity %s has group/other permissions (%#o); tighten to 0600", path, perm)
	}
	return ""
}

// Validate checks required fields, name uniqueness, and path sanity. Non-fatal
// issues (an inaccessible or over-permissive identity key) are collected into
// c.Warnings rather than returned as errors, so one entry with a missing key on
// the current machine never blocks loading the whole config.
func (c *Config) Validate() error {
	c.Warnings = nil
	seen := map[string]bool{}
	for i, s := range c.Sync {
		if s.Name == "" {
			return fmt.Errorf("sync[%d]: name is required", i)
		}
		if seen[s.Name] {
			return fmt.Errorf("sync[%d]: duplicate name %q", i, s.Name)
		}
		seen[s.Name] = true
		required := []struct{ name, val string }{
			{"host", s.Host},
			{"user", s.User},
			{"remote_path", s.RemotePath},
			{"local_path", s.LocalPath},
		}
		for _, f := range required {
			if f.val == "" {
				return fmt.Errorf("sync %q: %s is required", s.Name, f.name)
			}
		}
		if hasCtrlOrNUL(s.RemotePath) {
			return fmt.Errorf("sync %q: remote_path contains a NUL or control character", s.Name)
		}
		if hasCtrlOrNUL(s.RsyncPath) {
			return fmt.Errorf("sync %q: rsync_path contains a NUL or control character", s.Name)
		}
		if hasCtrlOrNUL(s.LocalPath) {
			return fmt.Errorf("sync %q: local_path contains a NUL or control character", s.Name)
		}
		// local_path is the snapshot root that rsync --delete and prune operate
		// on; a relative or root path here is a foot-gun (deletes into the cwd or
		// the whole filesystem), so require a real absolute path.
		if !filepath.IsAbs(s.LocalPath) {
			return fmt.Errorf("sync %q: local_path must be an absolute path, got %q", s.Name, s.LocalPath)
		}
		if filepath.Clean(s.LocalPath) == "/" {
			return fmt.Errorf("sync %q: local_path must not be the filesystem root", s.Name)
		}
		if msg := s.IdentityIssue(); msg != "" {
			c.Warnings = append(c.Warnings, fmt.Sprintf("sync %q: %s", s.Name, msg))
		}
	}
	// A typo in defaults.local_mode is caught even when every entry overrides it,
	// so the mistake surfaces where it was written rather than silently never
	// applying.
	if m := c.Defaults.LocalMode; m != "" && m != LocalModeMirror && m != LocalModeArchive {
		return fmt.Errorf("defaults: local_mode must be %q or %q, got %q",
			LocalModeMirror, LocalModeArchive, m)
	}
	// The mirror + remove_source_files guardrail is checked on each entry's
	// *effective* values: defaults carrying remove_source_files=true is legitimate
	// as long as every entry that inherits it is an archive.
	for _, s := range c.Sync {
		if err := checkModeCombo(fmt.Sprintf("sync %q", s.Name),
			s.EffectiveLocalMode(c.Defaults), s.EffectiveRemoveSourceFiles(c.Defaults)); err != nil {
			return err
		}
	}
	// Deleting remote source files is destructive and driven entirely by
	// remote_path, so demand a path that is absolute (no surprise dependence on
	// the login shell's cwd) and not the remote root.
	for _, s := range c.Sync {
		if !s.EffectiveRemoveSourceFiles(c.Defaults) {
			continue
		}
		rp := strings.TrimSpace(s.RemotePath)
		if !strings.HasPrefix(rp, "/") {
			return fmt.Errorf("sync %q: remove_source_files requires an absolute remote_path, got %q", s.Name, s.RemotePath)
		}
		if path.Clean(rp) == "/" {
			return fmt.Errorf("sync %q: remove_source_files must not target the remote filesystem root", s.Name)
		}
	}
	if c.Defaults.Bwlimit < 0 {
		return fmt.Errorf("defaults: bwlimit must be >= 0")
	}
	for _, s := range c.Sync {
		if s.Bwlimit < 0 {
			return fmt.Errorf("sync %q: bwlimit must be >= 0", s.Name)
		}
	}
	if err := checkRetention("defaults", c.Defaults.Retention); err != nil {
		return err
	}
	for _, s := range c.Sync {
		if err := checkRetention(fmt.Sprintf("sync %q", s.Name), s.EffectiveRetention(c.Defaults)); err != nil {
			return err
		}
	}
	if err := checkScheduling("defaults", c.Defaults.Schedule, c.Defaults.OnOffline,
		c.Defaults.OfflineRetryInterval, c.Defaults.OfflineRetryLimit); err != nil {
		return err
	}
	for _, s := range c.Sync {
		limit := 0
		if s.OfflineRetryLimit != nil {
			limit = *s.OfflineRetryLimit
		}
		if err := checkScheduling(fmt.Sprintf("sync %q", s.Name), s.Schedule, s.OnOffline,
			s.OfflineRetryInterval, limit); err != nil {
			return err
		}
	}
	if w := c.Notify.Webhook; w != "" {
		// The webhook URL is used verbatim in an HTTP request; reject control
		// characters (CR/LF could enable header/request smuggling) and require an
		// http(s) scheme so a typo fails at load, not silently at notify time.
		if hasCtrlOrNUL(w) {
			return fmt.Errorf("notify: webhook contains a NUL or control character")
		}
		if !strings.HasPrefix(w, "http://") && !strings.HasPrefix(w, "https://") {
			return fmt.Errorf("notify: webhook must start with http:// or https://, got %q", w)
		}
	}
	return nil
}

// checkScheduling validates one scope's (defaults or an entry's) scheduling
// fields as written. Each field is checked where it appears, so a typo in
// [defaults] surfaces even when every entry happens to override it.
func checkScheduling(ctx, sched, onOffline, interval string, limit int) error {
	if e := strings.TrimSpace(sched); e != "" && e != ScheduleManual {
		if _, err := schedule.Parse(e); err != nil {
			return fmt.Errorf("%s: %v (want a 5-field cron expression such as \"0 16 * * 1\", or %q)",
				ctx, err, ScheduleManual)
		}
	}
	switch onOffline {
	case "", OfflineForce, OfflineRetry, OfflineSkip:
	default:
		return fmt.Errorf("%s: on_offline must be %q, %q or %q, got %q",
			ctx, OfflineForce, OfflineRetry, OfflineSkip, onOffline)
	}
	if interval != "" {
		d, err := time.ParseDuration(interval)
		if err != nil {
			return fmt.Errorf("%s: offline_retry_interval %q is not a duration (e.g. \"30m\", \"24h\")", ctx, interval)
		}
		if d < minOfflineRetryInterval {
			return fmt.Errorf("%s: offline_retry_interval must be at least %v (scheduled runs are checked once a minute), got %q",
				ctx, minOfflineRetryInterval, interval)
		}
	}
	if limit < 0 {
		return fmt.Errorf("%s: offline_retry_limit must be >= 0", ctx)
	}
	return nil
}

// checkModeCombo validates one entry's local_mode / remove_source_files pair.
// Three of the four combinations are meaningful; the fourth is a data-loss trap
// that must never reach a run:
//
//	mirror  + keep remote   → the classic mirror (default)
//	archive + keep remote   → local accumulates, remote untouched
//	archive + delete remote → rolling remote window, permanent local archive
//	mirror  + delete remote → REJECTED
//
// The rejected pair destroys the backup silently: run 1 pulls the files and
// empties the remote, then run 2's --delete faithfully mirrors that now-empty
// remote back over current/. The only surviving copies are snapshots, which the
// retention policy then ages out on schedule — a backup that deletes itself
// with every component behaving exactly as documented. A doc note is not enough
// protection for that, so it is a load-time error.
func checkModeCombo(ctx string, mode string, removeSource bool) error {
	switch mode {
	case LocalModeMirror, LocalModeArchive:
	default:
		return fmt.Errorf("%s: local_mode must be %q or %q, got %q",
			ctx, LocalModeMirror, LocalModeArchive, mode)
	}
	if mode == LocalModeMirror && removeSource {
		return fmt.Errorf("%s: local_mode=%q with remove_source_files=true would destroy the backup "+
			"(deleting the remote makes the next --delete run wipe current/); "+
			"use local_mode=%q to keep a permanent local archive",
			ctx, LocalModeMirror, LocalModeArchive)
	}
	return nil
}

// EffectivePort resolves the port: entry > defaults > 22.
func (s Sync) EffectivePort(d Defaults) int {
	if s.Port != 0 {
		return s.Port
	}
	if d.SSHPort != 0 {
		return d.SSHPort
	}
	return 22
}

// EffectiveCompress resolves rsync compression (-z): the entry override wins,
// otherwise the project default (off). Compression trades CPU for bandwidth, so
// it is off by default (many backup datasets are already compressed).
func (s Sync) EffectiveCompress(d Defaults) bool {
	if s.Compress != nil {
		return *s.Compress
	}
	return d.Compress
}

// EffectiveBwlimit resolves the rsync bandwidth cap (KB/s): entry > defaults.
// Zero means unlimited.
func (s Sync) EffectiveBwlimit(d Defaults) int {
	if s.Bwlimit != 0 {
		return s.Bwlimit
	}
	return d.Bwlimit
}

// EffectivePreSync resolves the pre-sync hook: entry > defaults ("" = none).
func (s Sync) EffectivePreSync(d Defaults) string {
	if s.PreSync != "" {
		return s.PreSync
	}
	return d.PreSync
}

// EffectivePostSync resolves the post-sync hook: entry > defaults ("" = none).
func (s Sync) EffectivePostSync(d Defaults) string {
	if s.PostSync != "" {
		return s.PostSync
	}
	return d.PostSync
}

// EffectiveLocalMode resolves the local-side data model: entry > defaults >
// mirror. An unrecognised value is not corrected here — Validate rejects it, so
// this only ever returns a known mode for a config that loaded successfully.
func (s Sync) EffectiveLocalMode(d Defaults) string {
	if s.LocalMode != "" {
		return s.LocalMode
	}
	if d.LocalMode != "" {
		return d.LocalMode
	}
	return LocalModeMirror
}

// IsArchive reports whether this entry uses the archive model, i.e. rsync must
// run without --delete so current/ accumulates rather than tracks the remote.
func (s Sync) IsArchive(d Defaults) bool {
	return s.EffectiveLocalMode(d) == LocalModeArchive
}

// EffectiveRemoveSourceFiles resolves whether rsync deletes the remote source
// files it transferred: entry > defaults (off).
func (s Sync) EffectiveRemoveSourceFiles(d Defaults) bool {
	if s.RemoveSourceFiles != nil {
		return *s.RemoveSourceFiles
	}
	return d.RemoveSourceFiles
}

// EffectiveSchedule resolves the cron expression `gsyncer tick` runs this entry
// on: entry > defaults. "" means manual-only — nothing configured, or the entry
// opted out with ScheduleManual.
func (s Sync) EffectiveSchedule(d Defaults) string {
	v := strings.TrimSpace(s.Schedule)
	if v == "" {
		v = strings.TrimSpace(d.Schedule)
	}
	if v == ScheduleManual {
		return ""
	}
	return v
}

// EffectiveOnOffline resolves the offline handling: entry > defaults > force.
func (s Sync) EffectiveOnOffline(d Defaults) string {
	if s.OnOffline != "" {
		return s.OnOffline
	}
	if d.OnOffline != "" {
		return d.OnOffline
	}
	return OfflineForce
}

// EffectiveOfflineRetryInterval resolves the retry spacing: entry > defaults >
// DefaultOfflineRetryInterval. Validate has already rejected unparseable
// values, so a parse failure here can only mean an unvalidated config and
// falls back to the default rather than a zero step.
func (s Sync) EffectiveOfflineRetryInterval(d Defaults) time.Duration {
	for _, v := range []string{s.OfflineRetryInterval, d.OfflineRetryInterval} {
		if v == "" {
			continue
		}
		if iv, err := time.ParseDuration(v); err == nil && iv >= minOfflineRetryInterval {
			return iv
		}
		break
	}
	return DefaultOfflineRetryInterval
}

// EffectiveOfflineRetryLimit resolves the per-occurrence retry cap: entry >
// defaults. Zero means retry until the next occurrence.
func (s Sync) EffectiveOfflineRetryLimit(d Defaults) int {
	if s.OfflineRetryLimit != nil {
		return *s.OfflineRetryLimit
	}
	return d.OfflineRetryLimit
}

// FormatDuration renders d the way it would be written in the config — "24h",
// "30m", "1h30m" — rather than Go's "24h0m0s".
func FormatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// EffectiveRetention merges the entry override over defaults.
func (s Sync) EffectiveRetention(d Defaults) Retention {
	r := d.Retention
	if s.Retention != nil {
		if s.Retention.Recent != nil {
			r.Recent = *s.Retention.Recent
		}
		if s.Retention.Monthly != nil {
			r.Monthly = *s.Retention.Monthly
		}
		if s.Retention.Semiannual != nil {
			r.Semiannual = *s.Retention.Semiannual
		}
		if s.Retention.Yearly != nil {
			r.Yearly = *s.Retention.Yearly
		}
	}
	return r
}

// ExpandHome expands a leading ~ to the user's home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
