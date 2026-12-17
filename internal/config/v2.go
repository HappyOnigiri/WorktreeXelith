package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
)

// V2 は schema version の判定を一箇所へ閉じ込める。version を省略した
// document は v1 と推測せず、LoadRaw が明示的に拒否する。
func (c Config) V2() bool {
	return c.Version == 2
}

func (c Config) SystemIsZero() bool            { return reflect.ValueOf(c.System).IsZero() }
func (c Config) WorkspaceDefaultsIsZero() bool { return reflect.ValueOf(c.WorkspaceDefaults).IsZero() }

func (c Config) RepositoryDefaultsIsZero() bool {
	return reflect.ValueOf(c.RepositoryDefaults).IsZero()
}

// DefaultsV2 は組み込み値を config v2 の節へ配置した Config を返す。
// Defaults はこの関数を唯一の既定値経路として利用する。
func DefaultsV2() Config {
	legacy := defaultsLegacy()
	trueValue, warm := legacy.Worktree.ReuseStandby, legacy.Pool.WarmPerWorkspace
	fetchDefaultBranch := legacy.Worktree.FetchDefaultBranch
	parallelRepositories := true
	submodules := legacy.Worktree.Submodules
	cow := legacy.Storage.COWMinSizeKiB
	include := legacy.Includes.DefaultAgentRules
	progress := legacy.Readiness.Progress
	codexNoDaemon := legacy.Agent.CodexNoDaemon
	autoCheck := legacy.Update.AutoCheck
	autoApply := legacy.Update.AutoApply
	loginShell := legacy.Daemon.LoginShell
	c := Config{
		Version:    2,
		v2Explicit: true,
		System: SystemConfig{
			Language:  legacy.Language,
			Storage:   SystemStorage{WorktreeRoot: legacy.Storage.WorktreeRoot, BackupGenerations: legacy.Storage.BackupGenerations, BackupRetention: legacy.Storage.BackupRetention, UsageScanInterval: legacy.Storage.UsageScanInterval, UsageScanConcurrency: legacy.Storage.UsageScanConcurrency},
			Pool:      SystemPool{PreparationConcurrency: legacy.Pool.PreparationConcurrency},
			Retention: SystemRetention{Quarantined: legacy.Retention.Quarantined, RecoverySnapshot: legacy.Retention.RecoverySnapshot, ExpiredSessionTombstone: legacy.Retention.ExpiredSessionTombstone, FailedJob: legacy.Retention.FailedJob, EventLog: legacy.Retention.EventLog},
			Discovery: SystemDiscovery{MaxEntries: legacy.Discovery.MaxEntries, Timeout: legacy.Discovery.Timeout, ReconcileInterval: legacy.Discovery.ReconcileInterval},
			Resume:    legacy.Resume, Lease: legacy.Lease, Sessions: legacy.Sessions, Logging: legacy.Logging,
			Update: SystemUpdate{AutoCheck: &autoCheck, AutoApply: &autoApply}, Daemon: SystemDaemon{LoginShell: &loginShell},
		},
		WorkspaceDefaults: WorkspaceDefaults{
			Resume:       WorkspaceResume{ParallelRepositories: &parallelRepositories},
			Worktree:     legacy.Worktree.Undefined,
			ReuseStandby: &trueValue, FetchDefaultBranch: &fetchDefaultBranch, WarmCount: &warm, Agent: WorkspaceAgent{AddDir: legacy.Agent.AddDir, CodexNoDaemon: &codexNoDaemon},
			Retention: WorkspaceRetention{HotStandby: &legacy.Retention.HotStandby, EndedWorktree: &legacy.Retention.EndedWorktree},
			Discovery: WorkspaceDiscovery{MaxDepth: &legacy.Discovery.MaxDepth, Exclude: cloneStrings(legacy.Discovery.Exclude)},
		},
		RepositoryDefaults: RepositoryDefaults{
			DirSource: legacy.Storage.RepoDirSource, COWMinSizeKiB: &cow, Submodules: &submodules,
			Includes: RepositoryIncludes{DefaultAgentRules: &include}, Readiness: RepositoryReadiness{Mode: legacy.Readiness.Mode, EarlyPaths: cloneStrings(legacy.Readiness.EarlyPaths), Timeout: &legacy.Readiness.Timeout, Progress: &progress},
			Storage: RepositoryStorage{CopyMode: legacy.Storage.CopyMode},
		},
		Workspaces:   map[string]Workspace{},
		Repositories: map[string]Repository{},
	}
	// resolver 境界をまだ通らない caller 向けに adapter field も埋めるが、
	// file encoding と解決が使う正本は上記の canonical v2 section に限る。
	flattenV2(&c)
	return c
}

// withLegacyAdapter は設定を直接組み立てる古い test/caller が adapter field を
// 変更した場合だけ、その差分を canonical v2 section へ反映する。LoadRaw 由来の
// Config は present を持ち、YAML の v2 section が常に正本になる。
func withLegacyAdapter(c Config) Config {
	if c.present != nil {
		return c
	}
	old, builtin := c, DefaultsV2()
	choose := func(canonical, builtIn, old reflect.Value) reflect.Value {
		// Version 0 の直接生成 Config は canonical field だけを埋める caller
		// がいる。legacy adapter の zero value でその値を上書きしない。
		if c.Version == 0 && !canonical.IsZero() && old.IsZero() {
			return canonical
		}
		if !reflect.DeepEqual(old.Interface(), builtIn.Interface()) && !reflect.DeepEqual(old.Interface(), canonical.Interface()) {
			return old
		}
		return canonical
	}
	set := func(dst, builtIn, old reflect.Value) {
		if value := choose(dst, builtIn, old); value.IsValid() && dst.CanSet() {
			dst.Set(value)
		}
	}
	// system 節
	set(reflect.ValueOf(&c.System).Elem().FieldByName("Language"), reflect.ValueOf(builtin.System.Language), reflect.ValueOf(old.Language))
	systemStorage := reflect.ValueOf(&c.System.Storage).Elem()
	builtinStorage := reflect.ValueOf(builtin.System.Storage)
	legacyStorage := reflect.ValueOf(old.Storage)
	for _, name := range []string{"WorktreeRoot", "BackupGenerations", "BackupRetention", "UsageScanInterval", "UsageScanConcurrency"} {
		set(systemStorage.FieldByName(name), builtinStorage.FieldByName(name), legacyStorage.FieldByName(name))
	}
	systemPool := reflect.ValueOf(&c.System.Pool).Elem()
	set(systemPool.FieldByName("PreparationConcurrency"), reflect.ValueOf(builtin.System.Pool.PreparationConcurrency), reflect.ValueOf(old.Pool.PreparationConcurrency))
	systemRetention := reflect.ValueOf(&c.System.Retention).Elem()
	builtinRetention := reflect.ValueOf(builtin.System.Retention)
	legacyRetention := reflect.ValueOf(old.Retention)
	for _, name := range []string{"Quarantined", "RecoverySnapshot", "ExpiredSessionTombstone", "FailedJob", "EventLog"} {
		set(systemRetention.FieldByName(name), builtinRetention.FieldByName(name), legacyRetention.FieldByName(name))
	}
	systemDiscovery := reflect.ValueOf(&c.System.Discovery).Elem()
	builtinDiscovery := reflect.ValueOf(builtin.System.Discovery)
	legacyDiscovery := reflect.ValueOf(old.Discovery)
	for _, name := range []string{"MaxEntries", "Timeout", "ReconcileInterval"} {
		set(systemDiscovery.FieldByName(name), builtinDiscovery.FieldByName(name), legacyDiscovery.FieldByName(name))
	}
	set(reflect.ValueOf(&c.System.Resume).Elem(), reflect.ValueOf(builtin.System.Resume), reflect.ValueOf(old.Resume))
	set(reflect.ValueOf(&c.System.Lease).Elem(), reflect.ValueOf(builtin.System.Lease), reflect.ValueOf(old.Lease))
	set(reflect.ValueOf(&c.System.Sessions).Elem(), reflect.ValueOf(builtin.System.Sessions), reflect.ValueOf(old.Sessions))
	set(reflect.ValueOf(&c.System.Logging).Elem(), reflect.ValueOf(builtin.System.Logging), reflect.ValueOf(old.Logging))
	if c.System.Update.AutoCheck == nil || (builtin.System.Update.AutoCheck != nil && *c.System.Update.AutoCheck == *builtin.System.Update.AutoCheck) {
		if old.Update.AutoCheck != builtin.Update.AutoCheck {
			value := old.Update.AutoCheck
			c.System.Update.AutoCheck = &value
		}
	}
	if c.System.Update.AutoApply == nil || (builtin.System.Update.AutoApply != nil && *c.System.Update.AutoApply == *builtin.System.Update.AutoApply) {
		if old.Update.AutoApply != builtin.Update.AutoApply {
			value := old.Update.AutoApply
			c.System.Update.AutoApply = &value
		}
	}
	if c.System.Daemon.LoginShell == nil || (builtin.System.Daemon.LoginShell != nil && *c.System.Daemon.LoginShell == *builtin.System.Daemon.LoginShell) {
		if old.Daemon.LoginShell != builtin.Daemon.LoginShell {
			value := old.Daemon.LoginShell
			c.System.Daemon.LoginShell = &value
		}
	}
	// workspace defaults 節
	workspace := reflect.ValueOf(&c.WorkspaceDefaults).Elem()
	builtinWorkspace := reflect.ValueOf(builtin.WorkspaceDefaults)
	legacyWorktree := reflect.ValueOf(old.Worktree)
	set(workspace.FieldByName("Worktree"), builtinWorkspace.FieldByName("Worktree"), legacyWorktree.FieldByName("Undefined"))
	set(workspace.FieldByName("ReuseStandby"), builtinWorkspace.FieldByName("ReuseStandby"), reflect.ValueOf(&old.Worktree.ReuseStandby))
	set(workspace.FieldByName("FetchDefaultBranch"), builtinWorkspace.FieldByName("FetchDefaultBranch"), reflect.ValueOf(&old.Worktree.FetchDefaultBranch))
	set(workspace.FieldByName("WarmCount"), builtinWorkspace.FieldByName("WarmCount"), reflect.ValueOf(&old.Pool.WarmPerWorkspace))
	set(workspace.FieldByName("Agent"), builtinWorkspace.FieldByName("Agent"), reflect.ValueOf(WorkspaceAgent{AddDir: old.Agent.AddDir, CodexNoDaemon: &old.Agent.CodexNoDaemon}))
	set(workspace.FieldByName("Retention"), builtinWorkspace.FieldByName("Retention"), reflect.ValueOf(WorkspaceRetention{HotStandby: &old.Retention.HotStandby, EndedWorktree: &old.Retention.EndedWorktree}))
	set(workspace.FieldByName("Discovery"), builtinWorkspace.FieldByName("Discovery"), reflect.ValueOf(WorkspaceDiscovery{MaxDepth: &old.Discovery.MaxDepth, Exclude: cloneStrings(old.Discovery.Exclude)}))
	// repository defaults 節
	repository := reflect.ValueOf(&c.RepositoryDefaults).Elem()
	builtinRepository := reflect.ValueOf(builtin.RepositoryDefaults)
	set(repository.FieldByName("DirSource"), builtinRepository.FieldByName("DirSource"), reflect.ValueOf(old.Storage.RepoDirSource))
	set(repository.FieldByName("COWMinSizeKiB"), builtinRepository.FieldByName("COWMinSizeKiB"), reflect.ValueOf(&old.Storage.COWMinSizeKiB))
	set(repository.FieldByName("Submodules"), builtinRepository.FieldByName("Submodules"), reflect.ValueOf(&old.Worktree.Submodules))
	set(repository.FieldByName("Includes"), builtinRepository.FieldByName("Includes"), reflect.ValueOf(RepositoryIncludes{DefaultAgentRules: &old.Includes.DefaultAgentRules}))
	set(repository.FieldByName("Readiness"), builtinRepository.FieldByName("Readiness"), reflect.ValueOf(RepositoryReadiness{Mode: old.Readiness.Mode, EarlyPaths: cloneStrings(old.Readiness.EarlyPaths), Timeout: &old.Readiness.Timeout, Progress: &old.Readiness.Progress}))
	set(repository.FieldByName("Storage"), builtinRepository.FieldByName("Storage"), reflect.ValueOf(RepositoryStorage{CopyMode: old.Storage.CopyMode}))
	return c
}

// effectiveV2Defaults は raw v2 を組み込み値へ重ね、legacy flatten view も
// 同じ優先順位で生成する。v2 の raw section は sparse のまま別途保持する。
func effectiveV2Defaults(raw Config) Config {
	d := DefaultsV2()
	legacyWorkspaces := false
	// top-level section は疎なため、raw に存在する値だけを重ねる。
	overlaySystem(&d.System, raw.System, raw)
	overlayWorkspaceDefaults(&d.WorkspaceDefaults, raw.WorkspaceDefaults, raw)
	overlayRepositoryDefaults(&d.RepositoryDefaults, raw.RepositoryDefaults, raw)
	d.Workspaces = cloneWorkspaces(raw.Workspaces)
	if len(d.Workspaces) == 0 && len(raw.Repositories) > 0 {
		// 旧 in-process caller がまだ絶対 path map を組み立てる場合も、
		// 保存・解決時には workspace membership へ一度だけ写す。
		d.Workspaces = legacyRepositoriesAsWorkspaces(raw.Repositories)
		legacyWorkspaces = true
	}
	if d.Workspaces == nil {
		d.Workspaces = map[string]Workspace{}
	}
	// legacy field は既存 lifecycle code が読む互換 view である。
	flattenV2(&d)
	// file codec が raw v2 map と presence 情報を使えるように保持する。
	if !legacyWorkspaces {
		d.Workspaces = cloneWorkspaces(raw.Workspaces)
	}
	if d.Workspaces == nil {
		d.Workspaces = map[string]Workspace{}
	}
	d.Repositories = cloneRepositories(raw.Repositories)
	if d.Repositories == nil {
		d.Repositories = map[string]Repository{}
	}
	for root, workspace := range d.Workspaces {
		if repository, ok := workspace.Repositories["."]; ok {
			if _, exists := d.Repositories[root]; !exists {
				d.Repositories[root] = repository
			}
		}
	}
	d.present = clonePresent(raw.present)
	if d.present == nil {
		d.present = inferV2Present(raw)
	}
	// Defaults().Version だけを変更した legacy caller と区別するため、直接生成する caller は v2Explicit を設定する。
	d.v2Explicit = raw.v2Explicit || (raw.Version == 2 && (raw.has("system", !raw.SystemIsZero()) || raw.has("workspace_defaults", !raw.WorkspaceDefaultsIsZero()) || raw.has("repository_defaults", !raw.RepositoryDefaultsIsZero()) || raw.has("workspaces", raw.Workspaces != nil)))
	d.Version = 2
	return d
}

// legacyRepositoriesAsWorkspaces はファイルへは出力しない互換 view を、v2 の
// workspace root + "." membership へ写す。新しい canonical document には通常
// 到達せず、旧 API を直接呼ぶテストや埋め込み caller の編集を失わないために残す。
func legacyRepositoriesAsWorkspaces(repositories map[string]Repository) map[string]Workspace {
	out := make(map[string]Workspace, len(repositories))
	for root, repository := range repositories {
		out[root] = Workspace{Repositories: map[string]Repository{".": repository}}
	}
	return out
}

func markLegacyPresentFromValue(raw Config, present map[string]bool) {
	value := reflect.ValueOf(raw)
	typeOfValue := value.Type()
	for _, tag := range []string{"worktree", "storage", "pool", "retention", "discovery", "readiness", "resume", "lease", "includes", "agent", "sessions", "logging", "update", "daemon"} {
		for index := 0; index < typeOfValue.NumField(); index++ {
			fieldInfo := typeOfValue.Field(index)
			fieldTag, _, _ := strings.Cut(fieldInfo.Tag.Get("yaml"), ",")
			if fieldTag != tag {
				continue
			}
			if field := value.Field(index); !field.IsZero() {
				present[tag] = true
			}
			break
		}
	}
	if raw.Repositories != nil {
		present["repositories"] = true
	}
}

// inferV2Present は YAML decode を経ずに作られた raw v2 Config 用に明示 key を補う。
// zero 値は省略扱いにし、組み込み値の source が default のままになるよう疎な map を返す。
func inferV2Present(raw Config) map[string]bool {
	present := map[string]bool{}
	add := func(section string, value reflect.Value) {
		if !value.IsValid() || value.IsZero() {
			return
		}
		present[section] = true
		walkV2Fields(value, "", func(key string, _ reflect.Value) {
			present[section+"."+key] = true
		})
	}
	add("system", reflect.ValueOf(raw.System))
	add("workspace_defaults", reflect.ValueOf(raw.WorkspaceDefaults))
	add("repository_defaults", reflect.ValueOf(raw.RepositoryDefaults))
	if raw.Workspaces != nil {
		present["workspaces"] = true
	}
	return present
}

func clonePresent(in map[string]bool) map[string]bool {
	if in == nil {
		return nil
	}
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneWorkspaces(in map[string]Workspace) map[string]Workspace {
	if in == nil {
		return nil
	}
	out := make(map[string]Workspace, len(in))
	for k, v := range in {
		v.Copy = cloneStrings(v.Copy)
		v.Link = cloneStrings(v.Link)
		v.Discovery.Exclude = cloneStrings(v.Discovery.Exclude)
		v.RepositoryDefaults.Prepare.Inputs = cloneStrings(v.RepositoryDefaults.Prepare.Inputs)
		v.RepositoryDefaults.Readiness.EarlyPaths = cloneStrings(v.RepositoryDefaults.Readiness.EarlyPaths)
		v.Repositories = cloneRepositories(v.Repositories)
		out[k] = v
	}
	return out
}

func cloneRepositories(in map[string]Repository) map[string]Repository {
	if in == nil {
		return nil
	}
	out := make(map[string]Repository, len(in))
	for k, v := range in {
		v.Prepare.Command = cloneStrings(v.Prepare.Command)
		v.Prepare.Inputs = cloneStrings(v.Prepare.Inputs)
		v.Readiness.EarlyPaths = cloneStrings(v.Readiness.EarlyPaths)
		out[k] = v
	}
	return out
}

func overlaySystem(dst *SystemConfig, src SystemConfig, raw Config) {
	if raw.has("system.language", src.Language != "") {
		dst.Language = src.Language
	}
	if raw.has("system.storage.worktree_root", src.Storage.WorktreeRoot != "") {
		dst.Storage.WorktreeRoot = src.Storage.WorktreeRoot
	}
	if raw.has("system.storage.backup_generations", src.Storage.BackupGenerations != 0) {
		dst.Storage.BackupGenerations = src.Storage.BackupGenerations
	}
	if raw.has("system.storage.backup_retention", src.Storage.BackupRetention.Duration != 0) {
		dst.Storage.BackupRetention = src.Storage.BackupRetention
	}
	if raw.has("system.storage.usage_scan_interval", src.Storage.UsageScanInterval.Duration != 0) {
		dst.Storage.UsageScanInterval = src.Storage.UsageScanInterval
	}
	if raw.has("system.storage.usage_scan_concurrency", src.Storage.UsageScanConcurrency != 0) {
		dst.Storage.UsageScanConcurrency = src.Storage.UsageScanConcurrency
	}
	if raw.has("system.pool.preparation_concurrency", src.Pool.PreparationConcurrency != 0) {
		dst.Pool.PreparationConcurrency = src.Pool.PreparationConcurrency
	}
	if raw.has("system.retention.quarantined", src.Retention.Quarantined.Duration != 0) {
		dst.Retention.Quarantined = src.Retention.Quarantined
	}
	if raw.has("system.retention.recovery_snapshot", src.Retention.RecoverySnapshot.Duration != 0) {
		dst.Retention.RecoverySnapshot = src.Retention.RecoverySnapshot
	}
	if raw.has("system.retention.expired_session_tombstone", src.Retention.ExpiredSessionTombstone.Duration != 0) {
		dst.Retention.ExpiredSessionTombstone = src.Retention.ExpiredSessionTombstone
	}
	if raw.has("system.retention.failed_job", src.Retention.FailedJob.Duration != 0) {
		dst.Retention.FailedJob = src.Retention.FailedJob
	}
	if raw.has("system.retention.event_log", src.Retention.EventLog.Duration != 0) {
		dst.Retention.EventLog = src.Retention.EventLog
	}
	if raw.has("system.discovery.max_entries", src.Discovery.MaxEntries != 0) {
		dst.Discovery.MaxEntries = src.Discovery.MaxEntries
	}
	if raw.has("system.discovery.timeout", src.Discovery.Timeout.Duration != 0) {
		dst.Discovery.Timeout = src.Discovery.Timeout
	}
	if raw.has("system.discovery.reconcile_interval", src.Discovery.ReconcileInterval.Duration != 0) {
		dst.Discovery.ReconcileInterval = src.Discovery.ReconcileInterval
	}
	if raw.has("system.resume.auto_fresh", src.Resume.AutoFresh) {
		dst.Resume.AutoFresh = src.Resume.AutoFresh
	}
	if raw.has("system.lease.ttl", src.Lease.TTL.Duration != 0) {
		dst.Lease.TTL = src.Lease.TTL
	}
	if raw.has("system.lease.shell", src.Lease.Shell != "") {
		dst.Lease.Shell = src.Lease.Shell
	}
	if raw.has("system.logging.level", src.Logging.Level != "") {
		dst.Logging.Level = src.Logging.Level
	}
	if raw.has("system.update.auto_check", src.Update.AutoCheck != nil) {
		dst.Update.AutoCheck = src.Update.AutoCheck
	}
	if raw.has("system.update.auto_apply", src.Update.AutoApply != nil) {
		dst.Update.AutoApply = src.Update.AutoApply
	}
	if raw.has("system.daemon.login_shell", src.Daemon.LoginShell != nil) {
		dst.Daemon.LoginShell = src.Daemon.LoginShell
	}
	// sessions.paths は tool ごとの list を持つため、片方だけを指定した
	// sparse section でももう片方の組み込み値を失わないよう leaf 単位で重ねる。
	if raw.has("system.sessions.paths.claude.sessions", src.Sessions.Paths.Claude.Sessions != nil) {
		dst.Sessions.Paths.Claude.Sessions = cloneStrings(src.Sessions.Paths.Claude.Sessions)
	}
	if raw.has("system.sessions.paths.codex.sessions", src.Sessions.Paths.Codex.Sessions != nil) {
		dst.Sessions.Paths.Codex.Sessions = cloneStrings(src.Sessions.Paths.Codex.Sessions)
	}
}

func overlayWorkspaceDefaults(dst *WorkspaceDefaults, src WorkspaceDefaults, raw Config) {
	if raw.has("workspace_defaults.worktree", src.Worktree != "") {
		dst.Worktree = src.Worktree
	}
	if raw.has("workspace_defaults.copy", src.Copy != nil) {
		dst.Copy = cloneStrings(src.Copy)
	}
	if raw.has("workspace_defaults.link", src.Link != nil) {
		dst.Link = cloneStrings(src.Link)
	}
	if raw.has("workspace_defaults.reuse_standby", src.ReuseStandby != nil) {
		dst.ReuseStandby = src.ReuseStandby
	}
	if raw.has("workspace_defaults.fetch_default_branch", src.FetchDefaultBranch != nil) {
		dst.FetchDefaultBranch = src.FetchDefaultBranch
	}
	if raw.has("workspace_defaults.resume.parallel_repositories", src.Resume.ParallelRepositories != nil) {
		dst.Resume.ParallelRepositories = src.Resume.ParallelRepositories
	}
	if raw.has("workspace_defaults.warm_count", src.WarmCount != nil) {
		dst.WarmCount = src.WarmCount
	}
	if raw.has("workspace_defaults.agent.add_dir", src.Agent.AddDir != "") {
		dst.Agent.AddDir = src.Agent.AddDir
	}
	if raw.has("workspace_defaults.agent.codex_no_daemon", src.Agent.CodexNoDaemon != nil) {
		dst.Agent.CodexNoDaemon = src.Agent.CodexNoDaemon
	}
	if raw.has("workspace_defaults.retention.hot_standby", src.Retention.HotStandby != nil) {
		dst.Retention.HotStandby = src.Retention.HotStandby
	}
	if raw.has("workspace_defaults.retention.ended_worktree", src.Retention.EndedWorktree != nil) {
		dst.Retention.EndedWorktree = src.Retention.EndedWorktree
	}
	if raw.has("workspace_defaults.discovery.max_depth", src.Discovery.MaxDepth != nil) {
		dst.Discovery.MaxDepth = src.Discovery.MaxDepth
	}
	if raw.has("workspace_defaults.discovery.exclude", src.Discovery.Exclude != nil) {
		dst.Discovery.Exclude = cloneStrings(src.Discovery.Exclude)
	}
}

func overlayRepositoryDefaults(dst *RepositoryDefaults, src RepositoryDefaults, raw Config) {
	if raw.has("repository_defaults.default_branch", src.DefaultBranch != "") {
		dst.DefaultBranch = src.DefaultBranch
	}
	if raw.has("repository_defaults.dir_source", src.DirSource != "") {
		dst.DirSource = src.DirSource
	}
	if raw.has("repository_defaults.cow_min_size_kib", src.COWMinSizeKiB != nil) {
		dst.COWMinSizeKiB = src.COWMinSizeKiB
	}
	if raw.has("repository_defaults.submodules", src.Submodules != nil) {
		dst.Submodules = src.Submodules
	}
	if raw.has("repository_defaults.prepare.command", src.Prepare.Command != nil) {
		dst.Prepare.Command = cloneStrings(src.Prepare.Command)
	}
	if raw.has("repository_defaults.prepare.inputs", src.Prepare.Inputs != nil) {
		dst.Prepare.Inputs = cloneStrings(src.Prepare.Inputs)
	}
	if raw.has("repository_defaults.prepare.timeout", src.Prepare.Timeout != nil) {
		dst.Prepare.Timeout = src.Prepare.Timeout
	}
	if raw.has("repository_defaults.prepare.version", src.Prepare.Version != "") {
		dst.Prepare.Version = src.Prepare.Version
	}
	if raw.has("repository_defaults.includes.default_agent_rules", src.Includes.DefaultAgentRules != nil) {
		dst.Includes.DefaultAgentRules = src.Includes.DefaultAgentRules
	}
	if raw.has("repository_defaults.readiness.mode", src.Readiness.Mode != "") {
		dst.Readiness.Mode = src.Readiness.Mode
	}
	if raw.has("repository_defaults.readiness.early_paths", src.Readiness.EarlyPaths != nil) {
		dst.Readiness.EarlyPaths = cloneStrings(src.Readiness.EarlyPaths)
	}
	if raw.has("repository_defaults.readiness.timeout", src.Readiness.Timeout != nil) {
		dst.Readiness.Timeout = src.Readiness.Timeout
	}
	if raw.has("repository_defaults.readiness.progress", src.Readiness.Progress != nil) {
		dst.Readiness.Progress = src.Readiness.Progress
	}
	if raw.has("repository_defaults.storage.copy_mode", src.Storage.CopyMode != "") {
		dst.Storage.CopyMode = src.Storage.CopyMode
	}
}

// flattenV2 は v2 の既定値を legacy 実効 field へ投影する。
// 投影結果を決定的にし、workspace membership map は変更しない。
func flattenV2(c *Config) {
	s, w, r := c.System, c.WorkspaceDefaults, c.RepositoryDefaults
	c.Language = s.Language
	c.Worktree.Undefined, c.Worktree.ReuseStandby, c.Worktree.FetchDefaultBranch = w.Worktree, derefBool(w.ReuseStandby), derefBool(w.FetchDefaultBranch)
	c.Worktree.Submodules = derefBool(r.Submodules)
	c.Storage.WorktreeRoot, c.Storage.BackupGenerations, c.Storage.BackupRetention = s.Storage.WorktreeRoot, s.Storage.BackupGenerations, s.Storage.BackupRetention
	c.Storage.UsageScanInterval, c.Storage.UsageScanConcurrency = s.Storage.UsageScanInterval, s.Storage.UsageScanConcurrency
	c.Storage.CopyMode, c.Storage.COWMinSizeKiB, c.Storage.RepoDirSource = r.Storage.CopyMode, derefInt(r.COWMinSizeKiB), r.DirSource
	c.Pool.WarmPerWorkspace, c.Pool.PreparationConcurrency = derefInt(w.WarmCount), s.Pool.PreparationConcurrency
	c.Retention.HotStandby, c.Retention.EndedWorktree = derefDuration(w.Retention.HotStandby), derefDuration(w.Retention.EndedWorktree)
	c.Retention.Quarantined, c.Retention.RecoverySnapshot, c.Retention.ExpiredSessionTombstone, c.Retention.FailedJob, c.Retention.EventLog = s.Retention.Quarantined, s.Retention.RecoverySnapshot, s.Retention.ExpiredSessionTombstone, s.Retention.FailedJob, s.Retention.EventLog
	c.Discovery.MaxDepth, c.Discovery.Exclude = derefInt(w.Discovery.MaxDepth), cloneStrings(w.Discovery.Exclude)
	c.Discovery.MaxEntries, c.Discovery.Timeout, c.Discovery.ReconcileInterval = s.Discovery.MaxEntries, s.Discovery.Timeout, s.Discovery.ReconcileInterval
	c.Readiness.Mode, c.Readiness.EarlyPaths, c.Readiness.Timeout, c.Readiness.Progress = r.Readiness.Mode, cloneStrings(r.Readiness.EarlyPaths), derefDuration(r.Readiness.Timeout), derefBool(r.Readiness.Progress)
	c.Includes.DefaultAgentRules = derefBool(r.Includes.DefaultAgentRules)
	c.Agent.AddDir = w.Agent.AddDir
	c.Agent.CodexNoDaemon = derefBool(w.Agent.CodexNoDaemon)
	c.Resume, c.Lease, c.Sessions, c.Logging = s.Resume, s.Lease, s.Sessions, s.Logging
	c.Update.AutoCheck = derefBool(s.Update.AutoCheck)
	c.Update.AutoApply = derefBool(s.Update.AutoApply)
	c.Daemon.LoginShell = derefBool(s.Daemon.LoginShell)
}

func derefBool(v *bool) bool {
	if v == nil {
		return false
	}
	return *v
}

func derefInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

func derefDuration(v *Duration) Duration {
	if v == nil {
		return Duration{}
	}
	return *v
}

// RepositoryFor は workspace 文脈で membership の設定を解決する。
// repository の絶対 path は設定キーに使わず、mainPath は互換呼び出し側の
// 引数として受け取るだけである。
func (c Config) RepositoryFor(workspaceRoot, relativePath, mainPath string) Repository {
	c = withLegacyAdapter(c)
	_ = mainPath
	base := repositoryDefaultsAsRepository(c.RepositoryDefaults)
	if workspaceRoot != "" {
		if w, ok := c.Workspaces[workspaceRoot]; ok {
			mergeRepository(&base, w.RepositoryDefaults)
			rel := cleanRepositoryRelative(relativePath)
			if member, ok := w.Repositories[rel]; ok {
				mergeRepositoryValue(&base, member)
			}
			if rel == "." {
				base.Onboarding = w.Onboarding
			}
		}
	}
	if c.present == nil && mainPath != "" {
		if legacy, ok := c.Repositories[mainPath]; ok {
			mergeRepositoryValue(&base, legacy)
		}
	}
	return base
}

// WorkspaceFor は root の Workspace 実効 profile を返す。
// v2 workspace defaults と root entry を重ね、RepositoryFor 用の nested map を保つ。
func (c Config) WorkspaceFor(root string) Workspace {
	c = withLegacyAdapter(c)
	base := Workspace{}
	if c.V2() {
		d := c.WorkspaceDefaults
		base.Worktree = d.Worktree
		base.Copy = cloneStrings(d.Copy)
		base.Link = cloneStrings(d.Link)
		base.ReuseStandby = d.ReuseStandby
		base.FetchDefaultBranch = d.FetchDefaultBranch
		base.WarmCount = d.WarmCount
		base.Agent = d.Agent
		base.Resume = d.Resume
		base.Retention = d.Retention
		base.Discovery = d.Discovery
		base.RepositoryDefaults = c.RepositoryDefaults
	}
	if override, ok := c.Workspaces[root]; ok {
		mergeWorkspace(&base, override)
	}
	return base
}

func mergeWorkspace(dst *Workspace, src Workspace) {
	if src.Worktree != "" {
		dst.Worktree = src.Worktree
	}
	if src.Copy != nil {
		dst.Copy = cloneStrings(src.Copy)
	}
	if src.Link != nil {
		dst.Link = cloneStrings(src.Link)
	}
	if src.ReuseStandby != nil {
		dst.ReuseStandby = src.ReuseStandby
	}
	if src.FetchDefaultBranch != nil {
		dst.FetchDefaultBranch = src.FetchDefaultBranch
	}
	if src.Submodules != nil {
		dst.Submodules = src.Submodules
	}
	if src.WarmCount != nil {
		dst.WarmCount = src.WarmCount
	}
	if src.Resume.ParallelRepositories != nil {
		dst.Resume.ParallelRepositories = src.Resume.ParallelRepositories
	}
	if src.Agent.AddDir != "" {
		dst.Agent.AddDir = src.Agent.AddDir
	}
	if src.Agent.CodexNoDaemon != nil {
		dst.Agent.CodexNoDaemon = src.Agent.CodexNoDaemon
	}
	if src.Retention.HotStandby != nil {
		dst.Retention.HotStandby = src.Retention.HotStandby
	}
	if src.Retention.EndedWorktree != nil {
		dst.Retention.EndedWorktree = src.Retention.EndedWorktree
	}
	if src.Discovery.MaxDepth != nil {
		dst.Discovery.MaxDepth = src.Discovery.MaxDepth
	}
	if src.Discovery.Exclude != nil {
		dst.Discovery.Exclude = cloneStrings(src.Discovery.Exclude)
	}
	mergeRepositoryDefaults(&dst.RepositoryDefaults, src.RepositoryDefaults)
	if src.Repositories != nil {
		dst.Repositories = cloneRepositories(src.Repositories)
	}
	mergeRepositoryOnboarding(&dst.Onboarding, src.Onboarding)
}

func mergeRepositoryDefaults(dst *RepositoryDefaults, src RepositoryDefaults) {
	if src.DefaultBranch != "" {
		dst.DefaultBranch = src.DefaultBranch
	}
	if src.DirSource != "" {
		dst.DirSource = src.DirSource
	}
	if src.COWMinSizeKiB != nil {
		dst.COWMinSizeKiB = src.COWMinSizeKiB
	}
	if src.Submodules != nil {
		dst.Submodules = src.Submodules
	}
	if src.Prepare.Command != nil {
		dst.Prepare.Command = cloneStrings(src.Prepare.Command)
	}
	if src.Prepare.Inputs != nil {
		dst.Prepare.Inputs = cloneStrings(src.Prepare.Inputs)
	}
	if src.Prepare.Timeout != nil {
		dst.Prepare.Timeout = src.Prepare.Timeout
	}
	if src.Prepare.Version != "" {
		dst.Prepare.Version = src.Prepare.Version
	}
	if src.Includes.DefaultAgentRules != nil {
		dst.Includes.DefaultAgentRules = src.Includes.DefaultAgentRules
	}
	if src.Readiness.Mode != "" {
		dst.Readiness.Mode = src.Readiness.Mode
	}
	if src.Readiness.EarlyPaths != nil {
		dst.Readiness.EarlyPaths = cloneStrings(src.Readiness.EarlyPaths)
	}
	if src.Readiness.Timeout != nil {
		dst.Readiness.Timeout = src.Readiness.Timeout
	}
	if src.Readiness.Progress != nil {
		dst.Readiness.Progress = src.Readiness.Progress
	}
	if src.Storage.CopyMode != "" {
		dst.Storage.CopyMode = src.Storage.CopyMode
	}
}

func mergeRepositoryOnboarding(dst *RepositoryOnboarding, src RepositoryOnboarding) {
	if src.CheckedAt != "" {
		dst.CheckedAt = src.CheckedAt
	}
	if src.DeclinedAt != "" {
		dst.DeclinedAt = src.DeclinedAt
	}
}

// ResolveRepository は公開する文脈付き resolver で、実効値と status/TUI 表示用の
// source map をまとめて返す。
type RepositoryResolution struct {
	Config  Repository
	Sources map[string]string
}

func (c Config) ResolveRepository(workspaceRoot, relativePath, mainPath string) RepositoryResolution {
	c = withLegacyAdapter(c)
	sources := map[string]string{}
	for key := range repositoryKeys() {
		sources[key] = "default"
	}
	if c.V2() {
		markRepositorySources(sources, c, workspaceRoot, relativePath)
	}
	resolved := c.RepositoryFor(workspaceRoot, relativePath, mainPath)
	return RepositoryResolution{Config: resolved, Sources: sources}
}

func repositoryKeys() map[string]struct{} {
	return map[string]struct{}{"default_branch": {}, "dir_source": {}, "cow_min_size_kib": {}, "submodules": {}, "prepare.command": {}, "prepare.inputs": {}, "prepare.timeout": {}, "prepare.version": {}, "includes.default_agent_rules": {}, "readiness.mode": {}, "readiness.early_paths": {}, "readiness.timeout": {}, "readiness.progress": {}, "storage.copy_mode": {}, "dir_name": {}}
}

func markRepositorySources(s map[string]string, c Config, root, rel string) {
	global := c.RepositoryDefaults
	// c は通常 built-in を含む実効 config である。raw presence map があれば使い、
	// built-in の source が default のままになるようにする。
	present := func(key string, fallback bool) bool {
		if c.present != nil {
			return c.present["repository_defaults."+key]
		}
		// DefaultsV2 は意図的に raw presence map を持たず、全値が built-in である。
		// 非 default の直接生成 Config では互換 caller 向けに nonzero fallback を使う。
		if c.v2Explicit {
			return false
		}
		return fallback
	}
	for key, explicit := range map[string]bool{
		"default_branch":               present("default_branch", global.DefaultBranch != ""),
		"dir_source":                   present("dir_source", global.DirSource != ""),
		"cow_min_size_kib":             present("cow_min_size_kib", global.COWMinSizeKiB != nil),
		"submodules":                   present("submodules", global.Submodules != nil),
		"prepare.command":              present("prepare.command", global.Prepare.Command != nil),
		"prepare.inputs":               present("prepare.inputs", global.Prepare.Inputs != nil),
		"prepare.timeout":              present("prepare.timeout", global.Prepare.Timeout != nil),
		"prepare.version":              present("prepare.version", global.Prepare.Version != ""),
		"includes.default_agent_rules": present("includes.default_agent_rules", global.Includes.DefaultAgentRules != nil),
		"readiness.mode":               present("readiness.mode", global.Readiness.Mode != ""),
		"readiness.early_paths":        present("readiness.early_paths", global.Readiness.EarlyPaths != nil),
		"readiness.timeout":            present("readiness.timeout", global.Readiness.Timeout != nil),
		"readiness.progress":           present("readiness.progress", global.Readiness.Progress != nil),
		"storage.copy_mode":            present("storage.copy_mode", global.Storage.CopyMode != ""),
	} {
		if explicit {
			s[key] = "global"
		}
	}
	if w, ok := c.Workspaces[root]; ok {
		markRepositoryOverrideSources(s, w.RepositoryDefaults, "workspace")
		for key := range repositoryKeys() {
			if dynamicRawFieldPresent(c, root, "repository_defaults."+key) {
				s[key] = "workspace"
			}
		}
		if member, ok := w.Repositories[cleanRepositoryRelative(rel)]; ok {
			markRepositoryValueSources(s, member, "repository")
			for key := range repositoryKeys() {
				if dynamicRawFieldPresent(c, root, "repositories."+cleanRepositoryRelative(rel)+"."+key) {
					s[key] = "repository"
				}
			}
		}
	}
}

func markRepositoryOverrideSources(s map[string]string, d RepositoryDefaults, source string) {
	markRepositoryValueSources(s, repositoryDefaultsAsRepository(d), source)
}

func markRepositoryValueSources(s map[string]string, d Repository, source string) {
	if d.DefaultBranch != "" {
		s["default_branch"] = source
	}
	if d.DirSource != "" {
		s["dir_source"] = source
	}
	if d.COWMinSizeKiB != nil {
		s["cow_min_size_kib"] = source
	}
	if d.Submodules != nil {
		s["submodules"] = source
	}
	if d.Prepare.Command != nil {
		s["prepare.command"] = source
	}
	if d.Prepare.Inputs != nil {
		s["prepare.inputs"] = source
	}
	if d.Prepare.Timeout != nil {
		s["prepare.timeout"] = source
	}
	if d.Prepare.Version != "" {
		s["prepare.version"] = source
	}
	if d.Includes.DefaultAgentRules != nil {
		s["includes.default_agent_rules"] = source
	}
	if d.Readiness.Mode != "" {
		s["readiness.mode"] = source
	}
	if d.Readiness.EarlyPaths != nil {
		s["readiness.early_paths"] = source
	}
	if d.Readiness.Timeout != nil {
		s["readiness.timeout"] = source
	}
	if d.Readiness.Progress != nil {
		s["readiness.progress"] = source
	}
	if d.Storage.CopyMode != "" {
		s["storage.copy_mode"] = source
	}
	if d.DirName != "" {
		s["dir_name"] = source
	}
}

func mergeRepository(dst *Repository, src RepositoryDefaults) {
	mergeRepositoryValue(dst, repositoryDefaultsAsRepository(src))
}

func mergeRepositoryValue(dst *Repository, src Repository) {
	if src.DefaultBranch != "" {
		dst.DefaultBranch = src.DefaultBranch
	}
	if src.DirSource != "" {
		dst.DirSource = src.DirSource
	}
	if src.DirName != "" {
		dst.DirName = src.DirName
	}
	if src.COWMinSizeKiB != nil {
		dst.COWMinSizeKiB = src.COWMinSizeKiB
	}
	if src.Submodules != nil {
		dst.Submodules = src.Submodules
	}
	if src.Prepare.Command != nil {
		dst.Prepare.Command = cloneStrings(src.Prepare.Command)
	}
	if src.Prepare.Inputs != nil {
		dst.Prepare.Inputs = cloneStrings(src.Prepare.Inputs)
	}
	if src.Prepare.Timeout != nil {
		dst.Prepare.Timeout = src.Prepare.Timeout
	}
	if src.Prepare.Version != "" {
		dst.Prepare.Version = src.Prepare.Version
	}
	if src.Includes.DefaultAgentRules != nil {
		dst.Includes.DefaultAgentRules = src.Includes.DefaultAgentRules
	}
	if src.Readiness.Mode != "" {
		dst.Readiness.Mode = src.Readiness.Mode
	}
	if src.Readiness.EarlyPaths != nil {
		dst.Readiness.EarlyPaths = cloneStrings(src.Readiness.EarlyPaths)
	}
	if src.Readiness.Timeout != nil {
		dst.Readiness.Timeout = src.Readiness.Timeout
	}
	if src.Readiness.Progress != nil {
		dst.Readiness.Progress = src.Readiness.Progress
	}
	if src.Storage.CopyMode != "" {
		dst.Storage.CopyMode = src.Storage.CopyMode
	}
	if src.Onboarding.CheckedAt != "" {
		dst.Onboarding.CheckedAt = src.Onboarding.CheckedAt
	}
	if src.Onboarding.DeclinedAt != "" {
		dst.Onboarding.DeclinedAt = src.Onboarding.DeclinedAt
	}
}

func cleanRepositoryRelative(path string) string {
	if path == "" {
		return "."
	}
	return filepath.Clean(path)
}

// NormalizeRepositoryRelative は v2 workspace membership key を検証・正規化する。
// membership は常に workspace root 相対で、absolute path・parent escape・NUL を拒否する。
// `.` は workspace root 自身を repository とする membership に使う。
func NormalizeRepositoryRelative(value string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("repository relative path is required")
	}
	if strings.IndexByte(value, 0) >= 0 || filepath.IsAbs(value) {
		return "", fmt.Errorf("repository relative path %q must be relative", value)
	}
	clean := filepath.Clean(value)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || !filepath.IsLocal(clean) {
		return "", fmt.Errorf("repository relative path %q escapes the workspace root", value)
	}
	return clean, nil
}

// ValidateV2Rules は membership key の安全性と v2 専用制約を検証する。
func ValidateV2Rules(c *Config) error {
	if !c.V2() {
		return nil
	}
	if c.Version != 2 {
		return fmt.Errorf("unsupported config version %d", c.Version)
	}
	// v2 document は canonical な nesting model を一つだけ持つ。
	// legacy flat section を併記すると優先順位が曖昧になり、scope にない値を
	// consumer が読むため受け付けない。
	if c.present != nil {
		if c.present["language"] {
			return errors.New("config version 2 does not allow top-level language; set system.language")
		}
		for _, section := range []string{"worktree", "storage", "pool", "retention", "discovery", "readiness", "resume", "lease", "includes", "agent", "sessions", "repositories", "logging", "update", "daemon"} {
			if c.present[section] {
				return fmt.Errorf("config version 2 does not allow legacy section %q", section)
			}
		}
	}
	for root, w := range c.Workspaces {
		if w.Submodules != nil {
			return fmt.Errorf("workspaces.%s.submodules is not valid in config version 2; set repository_defaults.submodules or a repository override", root)
		}
		var err error
		w.RepositoryDefaults, err = validateRepositoryDefaults("workspaces."+root+".repository_defaults", w.RepositoryDefaults)
		if err != nil {
			return err
		}
		normalizedMembers := make(map[string]Repository, len(w.Repositories))
		for rel, r := range w.Repositories {
			clean, normalizeErr := NormalizeRepositoryRelative(rel)
			if normalizeErr != nil {
				return fmt.Errorf("workspaces.%s.repositories.%s must be a workspace-relative path", root, rel)
			}
			if _, exists := normalizedMembers[clean]; exists {
				return fmt.Errorf("workspaces.%s.repositories collide at relative path %s", root, clean)
			}
			normalized, err := validateRepositoryOverride("workspaces."+root+".repositories."+clean, r)
			if err != nil {
				return err
			}
			normalizedMembers[clean] = normalized
		}
		if w.Repositories != nil {
			w.Repositories = normalizedMembers
		}
		c.Workspaces[root] = w
	}
	var err error
	c.RepositoryDefaults, err = validateRepositoryDefaults("repository_defaults", c.RepositoryDefaults)
	if err != nil {
		return err
	}
	return nil
}

func validateRepositoryDefaults(key string, d RepositoryDefaults) (RepositoryDefaults, error) {
	if d.DirSource != "" && d.DirSource != RepoDirSourceRemote && d.DirSource != RepoDirSourceDirectory {
		return RepositoryDefaults{}, fmt.Errorf("%s.dir_source must be %s or %s", key, RepoDirSourceRemote, RepoDirSourceDirectory)
	}
	if d.COWMinSizeKiB != nil && (*d.COWMinSizeKiB < 0 || *d.COWMinSizeKiB > MaxCOWMinSizeKiB) {
		return RepositoryDefaults{}, fmt.Errorf("%s.cow_min_size_kib must be between 0 and %d", key, MaxCOWMinSizeKiB)
	}
	if d.Prepare.Timeout != nil && d.Prepare.Timeout.Duration < 0 {
		return RepositoryDefaults{}, fmt.Errorf("%s.prepare.timeout must not be negative", key)
	}
	if d.Prepare.Inputs != nil {
		inputs, err := validatePrepareInputs(d.Prepare.Inputs, key+".prepare.inputs")
		if err != nil {
			return RepositoryDefaults{}, err
		}
		d.Prepare.Inputs = inputs
	}
	if d.Readiness.Mode != "" && d.Readiness.Mode != "early" && d.Readiness.Mode != "full" {
		return RepositoryDefaults{}, fmt.Errorf("%s.readiness.mode must be early or full", key)
	}
	if d.Readiness.Timeout != nil && d.Readiness.Timeout.Duration <= 0 {
		return RepositoryDefaults{}, fmt.Errorf("%s.readiness.timeout must be positive", key)
	}
	if d.Readiness.EarlyPaths != nil {
		paths, err := validateEarlyPaths(d.Readiness.EarlyPaths, key+".readiness.early_paths")
		if err != nil {
			return RepositoryDefaults{}, err
		}
		d.Readiness.EarlyPaths = paths
	}
	if d.Storage.CopyMode != "" && d.Storage.CopyMode != CopyModeAuto && d.Storage.CopyMode != CopyModeCOW && d.Storage.CopyMode != CopyModeCopy {
		return RepositoryDefaults{}, fmt.Errorf("%s.storage.copy_mode must be %s, %s, or %s", key, CopyModeAuto, CopyModeCOW, CopyModeCopy)
	}
	return d, nil
}
