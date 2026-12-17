package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/gitx"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
	"github.com/HappyOnigiri/WorktreeX/internal/workspace"
)

type Manager struct {
	mu             sync.RWMutex
	cfg            config.Config
	store          *state.Store
	git            *gitx.Runner
	log            *slog.Logger
	started        time.Time
	lastReload     time.Time
	reloadError    string
	lastBackup     time.Time
	backupError    string
	roots          map[string]bool
	rootRefs       map[string]*managedRoot
	retiredRefs    map[string][]*managedRoot
	rootIdentities map[string]string
	rootIDs        map[string]string
	rootUsage      map[string]rootUsageSample
	slotUsage      map[string]slotUsageSample
	sharedFiles    map[string]workspace.SharedFileCache
	// usageShares は slot と snapshot ごとに root 合計へ入っている量で、slot 単位の測定と削除が差分で合計を更新する基準である。
	usageShares map[string]usageShare
	rootError   string
	// rootErrorKind は rootError の原因の種別で、doctor が対処を分けるために持つ。
	// status の JSON は従来どおり本文だけを載せるため、ここには出さない。
	rootErrorKind        string
	rootRetryLogged      string
	rootCond             *sync.Cond
	rootClosing          bool
	leases               map[string]func()
	beforeSlotRootCreate func()
	beforeRootClose      func()
	// beforeJobRun は job の実行直前に呼ぶ試験用の barrier。実行枠のクラス分離を実際の配送経路で確かめるために持つ。
	beforeJobRun func(state.Job)
	// updateProbe は更新確認の外部依存（配布用ビルド判定・手元の版・最新リリースの取得）の差し替え点。
	// production では nil のままにする。テストバイナリは必ず開発ビルドになるため、
	// この seam が無いと確認処理の分岐を一切通せず、通せる形にすると実ネットワークへ出てしまう。
	updateProbe *updateProbe
	// updateApply は自動適用が起こす子 process の起動と、その出力先の差し替え点。
	// production では nil のままにする。実装を通すと本当に自分を置き換えてしまうため、
	// この seam が無いと開始条件と claim の分岐を一度も通せない。
	updateApply        *updateApplyHooks
	executablePath     string
	executableBaseline executableSnapshot
	executableWatch    bool
	prepareDetailDir   string
	restartPending     bool
	stopPending        bool
	lifecycleClaimed   bool
	lifecycleAttempts  int
	lifecycleRetryAt   time.Time
	restartUnmanaged   bool
	inflightRequests   int
	inflightLifecycle  int
	lastLifecycleEnd   time.Time
	kickstart          func(context.Context) error
	terminate          func() error
	launchdManaged     func() bool
	jobQueue           *jobQueue
	// slotLocks は同じ slot へ書く準備・復元・保存・削除を直列化する。
	// prepare が common-directory lock を手放す区間の排他をこれが引き受けるため、全 Preparer と archive.Manager で共有する。
	slotLocks       gitx.KeyedLocks
	jobSeq          atomic.Uint64
	lifecycleChecks chan struct{}
	reloads         chan struct{}
	// usageReloads は reload を使用量の周期 walk へ知らせる。reloads は maintainLifecycle が消費するため別に持つ。
	usageReloads      chan struct{}
	ctx               context.Context
	cancel            context.CancelFunc
	wg                sync.WaitGroup
	logLevel          *slog.LevelVar
	backgroundMu      sync.Mutex
	backgroundWG      sync.WaitGroup
	backgroundClosing bool
	reloadMu          sync.Mutex
	closeOnce         sync.Once
	closeDoneMu       sync.Mutex
	closeDone         chan struct{}
	// cleanDrivers は run ごとの進行管理が二重に走らないようにする。同じ run への再実行は既存の driver へ合流する。
	cleanDrivers map[string]bool
	// standbySuspensionWarned は補充停止の警告を workspace ごとに一度だけ出すための記録。
	standbySuspensionWarned map[string]bool
	// inFlightReservations は自プロセスで進行中の slot 予約。reconcile が中断された確保と取り違えないために持つ。
	inFlightReservations map[string]bool
	// leasingWorkspaces は貸出処理が進行中の workspace の件数。補充が使用中の workspace を cold と判定しないために持つ。
	leasingWorkspaces map[string]int
	// idleStandbyRefreshes は workspace ごとに idle 更新を最後に始めた時刻。頻繁な fingerprint の変化で更新が連鎖しないための歯止め。
	idleStandbyRefreshes map[string]time.Time
	// maintenanceMu は registry reconcile と GC の一巡を1本に保つ。running 中の要求は dirty へ集約する。
	maintenanceMu      sync.Mutex
	maintenanceRunning bool
	maintenanceDirty   bool
	maintenanceLogs    map[string]maintenanceLogEntry
	// usageMu は使用量の測り直し要求を1本に保つ。running 中の要求は dirty へ集約する。
	usageMu      sync.Mutex
	usageRunning bool
	usageDirty   bool
	// beforeMaintenanceSweep は一巡の開始を数え、止めるための test 用 barrier。production では nil のままにする。
	beforeMaintenanceSweep func()
	// prepareMeasurements は直近の準備の区間内訳。`wx bench` の診断専用で、状態としては扱わない。
	prepareMeasurements []PrepareMeasurement
	// activePrepares は実行中の準備・更新の計測を slot ID で引く表である。
	// 計測は finish で初めて prepareMeasurements へ載るため、待機中の client へ現在の区間を見せるにはこちらを読む。
	activePrepares map[string]*prepareTimer
	// freeSpace は容量 preflight の statfs をテストから差し替えるための hook である。
	// nil の本番経路は descriptor から domain.VolumeFreeBytes を呼ぶ。
	freeSpace func(*os.File) (string, int64, error)
	// lfsLocks は common directory ごとの cache 修復を直列化する。
	// Git metadata を守る lock とは分け、source の hash と cache rename だけを待たせる。
	lfsLocks gitx.KeyedLocks
	// capacityCache は同じ repository/OID を doctor と準備が続けて読むときの
	// Git 読み出しを共有する。容量計測は診断専用で、Store へは保存しない。
	capacityMu    sync.Mutex
	capacityCache map[string]workspace.CapacityEstimate
	// now は時間境界を決定的に検査するための時計差し替え点。本番では nil のまま time.Now を使う。
	now func() time.Time
}

func New(cfg config.Config, store *state.Store, logger *slog.Logger, exclusiveStartup ...bool) *Manager {
	m := newManager(cfg, store, logger, exclusiveStartup...)
	m.start()
	return m
}

// newManager は背景処理を起動せずに Manager を組み立てる。
// 詳細ログの置き場や動的ログ水準のように、起動後は同期せずに書けないフィールドを
// 呼び出し側が設定できるよう、起動は start に分けている。
func newManager(cfg config.Config, store *state.Store, logger *slog.Logger, exclusiveStartup ...bool) *Manager {
	git := &gitx.Runner{Timeout: cfg.MaxReadinessTimeout()}
	executable, executableErr := os.Executable()
	if executableErr == nil {
		git.FDHelper = executable
	}
	started := time.Now()
	managerCtx, managerCancel := context.WithCancel(context.Background())
	reclaimAll := len(exclusiveStartup) > 0 && exclusiveStartup[0]
	prepareDetailDir := ""
	if reclaimAll {
		if logPath, logErr := config.LogPath(); logErr == nil {
			prepareDetailDir = filepath.Join(filepath.Dir(logPath), "details")
		}
	}
	m := &Manager{cfg: cfg, store: store, git: git, log: logger, started: started, prepareDetailDir: prepareDetailDir, lastReload: started, roots: map[string]bool{}, rootRefs: map[string]*managedRoot{}, retiredRefs: map[string][]*managedRoot{}, rootIdentities: map[string]string{}, rootIDs: map[string]string{}, rootUsage: map[string]rootUsageSample{}, slotUsage: map[string]slotUsageSample{}, sharedFiles: map[string]workspace.SharedFileCache{}, usageShares: map[string]usageShare{}, capacityCache: map[string]workspace.CapacityEstimate{}, leases: map[string]func(){}, activePrepares: map[string]*prepareTimer{}, jobQueue: newJobQueue(cfg.System.Pool.PreparationConcurrency), lifecycleChecks: make(chan struct{}, 1), reloads: make(chan struct{}, 1), usageReloads: make(chan struct{}, 1), ctx: managerCtx, cancel: managerCancel}
	m.rootCond = sync.NewCond(&m.mu)
	m.watchExecutable(executable, executableErr)
	if root, ownedRoot, err := ensureWorktreeRootDescriptor(cfg.WorktreeRoot()); err == nil {
		m.roots[root] = true
		identity, identityErr := descriptorIdentity(ownedRoot)
		if identityErr != nil {
			logger.Error("worktree root identity is unavailable", "path", root, "error", identityErr)
		}
		m.rootIdentities[root] = identity
		m.rootRefs[root] = &managedRoot{root: ownedRoot, identity: identity}
		m.registerRootGeneration(context.Background(), root, identity)
	} else {
		logger.Error("worktree root is unavailable", "path", cfg.WorktreeRoot(), "error", err)
	}
	m.loadRootGenerations(context.Background())
	m.recoverJobs(reclaimAll)
	m.reconcileStandbyReplenishments(context.Background())
	return m
}

// start は worker と周期処理を起動する。
// 起動より前に書いたフィールドだけが背景処理から安全に読めるため、呼んだ後は設定を変えない。
func (m *Manager) start() {
	m.wg.Add(4)
	go func() { defer m.wg.Done(); m.dispatchJobs() }()
	go func() { defer m.wg.Done(); m.maintainJobs() }()
	go func() { defer m.wg.Done(); m.maintainLifecycle() }()
	go func() { defer m.wg.Done(); m.maintainRootUsage() }()
}

func (m *Manager) Close() {
	m.closeDoneMu.Lock()
	if m.closeDone == nil {
		m.closeDone = make(chan struct{})
	}
	done := m.closeDone
	m.closeDoneMu.Unlock()
	m.closeOnce.Do(func() {
		m.jobQueue.close()
		m.backgroundMu.Lock()
		m.backgroundClosing = true
		m.backgroundMu.Unlock()
		m.mu.RLock()
		beforeRootClose := m.beforeRootClose
		m.mu.RUnlock()
		if beforeRootClose != nil {
			beforeRootClose()
		}
		m.beginRootClose()
		if m.cancel != nil {
			m.cancel()
		}
		m.wg.Wait()
		m.backgroundWG.Wait()
		m.closeRootHandles()
		close(done)
	})
	<-done
}

func (m *Manager) startBackground(fn func()) bool {
	m.backgroundMu.Lock()
	if m.backgroundClosing {
		m.backgroundMu.Unlock()
		return false
	}
	m.backgroundWG.Add(1)
	m.backgroundMu.Unlock()
	go func() {
		defer m.backgroundWG.Done()
		fn()
	}()
	return true
}

func (m *Manager) Config() config.Config { m.mu.RLock(); defer m.mu.RUnlock(); return m.cfg }

// currentTime は時間境界を測る時計を返す。通常は実時間を使い、境界テストだけ差し替える。
func (m *Manager) currentTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// sinceNow は currentTime を基準に経過時間を返す。開始時刻と判定時刻を同じ時計で揃える。
func (m *Manager) sinceNow(since time.Time) time.Duration {
	return m.currentTime().Sub(since)
}
