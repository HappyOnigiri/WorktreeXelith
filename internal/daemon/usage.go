package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/archive"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
	"github.com/HappyOnigiri/WorktreeX/internal/workspace"
)

// rootUsageSample は daemon が background で測った root 1 世代分のディスク使用量。
// Status は要求のたびに測り直さず、この値と measuredAt をそのまま返す。
type rootUsageSample struct {
	bytes      int64
	allocated  int64
	unmanaged  int64
	shared     int64
	measuredAt time.Time
	err        string
}

// slotUsageSample は daemon が background で測った slot 1 個分の使用量と CoW 共有量。
// 貸出後の書き換えで共有が解けた分もここに現れるよう、準備時の記録ではなく毎回の実測で求める。
type slotUsageSample struct {
	usage      workspace.SlotUsage
	measuredAt time.Time
}

const (
	// rootUsageMeasurement は allocated_bytes の算出方法を表す。
	rootUsageMeasurement = "st_blocks_x_512"
	// rootUsagePendingMeasurement は最初の測定が終わる前の root を表す。bytes と allocated_bytes は 0 で、実際の使用量ではない。
	rootUsagePendingMeasurement = "pending"
	// slotSharingMeasurement は shared_bytes の算出方法を表す。先頭と末尾の物理 offset だけを比べるため上限側の推定になる。
	slotSharingMeasurement = "log2phys_first_last"
	// slotSharingUnsupported は CoW 共有を判定できない platform を表す。shared_bytes は 0 で、共有が無いことの証明ではない。
	slotSharingUnsupported = "unsupported"
)

// MeasurementPending は SlotView.Measurement と worktree root の measurement が、まだ最初の測定を終えていないことを表す値である。
// 消費側が測定済みの 0 と未測定を取り違えないよう、判定用の値をここで公開する。
const MeasurementPending = rootUsagePendingMeasurement

// MeasurementUnsupported は SlotView.Measurement が、この platform では CoW 共有を判定できないことを表す値である。
// shared_bytes の 0 を共有が無い証明として読ませないよう、判定用の値をここで公開する。
const MeasurementUnsupported = slotSharingUnsupported

// usageShare は slot 1 個（またはファイル 1 個で登録された snapshot 1 個）が root 合計へ入れている量である。
// slot 単位の測定と削除はこの量との差だけを root 合計へ足し引きするため、直前の全体 walk と二重に数えない。
type usageShare struct {
	root      string
	logical   int64
	allocated int64
	shared    int64
}

// snapshotUsageKey は workspace snapshot を slot と同じ表で扱うためのキーである。
// 綴りは state.SlotUsageLocations が対象一覧へ載せるキーと一致させる。
func snapshotUsageKey(sessionID string) string {
	return "snapshot:" + sessionID
}

// measureRootUsage は root ごとの使用量を測り直して cache へ載せ替える。
// 走査量は root 配下の総ファイル数に比例するため、要求経路では呼ばず周期 walk と明示の測り直しだけが更新する。
// ctx が切れた回は cache を据え置き、部分的な測定値で既存の値を壊さない。
// 戻り値は walk の間に対象一覧（登録と準備中かどうか）が変わったかで、変わった回は合計が途中の状態を混ぜているので呼び出し側が測り直す。
// commentlint:allow-long -- 戻り値で測り直しを求める理由を、呼び出し側が読む位置に示す
func (m *Manager) measureRootUsage(ctx context.Context) bool {
	roots := m.knownRoots(ctx)
	targetsAt := time.Now().UTC()
	targets, preparing, err := m.slotUsageTargets(ctx)
	if err != nil {
		m.log.Warn("list managed usage locations", "error", err)
		return false
	}
	concurrency := m.usageScanConcurrency()
	samples := make(map[string]rootUsageSample, len(roots))
	slots := map[string]slotUsageSample{}
	shares := map[string]usageShare{}
	caches := make(map[string]workspace.SharedFileCache, len(roots))
	for root := range roots {
		usage, cache, err := m.rootDirectoryUsage(ctx, root, targets[root], m.sharedFileCache(root), concurrency)
		if ctx.Err() != nil {
			return false
		}
		measuredAt := time.Now().UTC()
		sample := rootUsageSample{bytes: usage.LogicalBytes, allocated: usage.AllocatedBytes, unmanaged: usage.UnmanagedBytes, shared: usage.SharedBytes, measuredAt: measuredAt}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			sample.err = err.Error()
		}
		samples[root] = sample
		caches[root] = cache
		if sample.err != "" {
			continue
		}
		for slotID, slot := range usage.Slots {
			// 準備中の slot も root 合計には入っているので、寄与量は公開の有無と関係なく walk で数えた値にする。
			// 準備完了後の slot 単位の測定は、この寄与量との差だけを足して二重に数えない。
			shares[slotID] = usageShare{root: root, logical: slot.LogicalBytes, allocated: slot.AllocatedBytes, shared: slot.SharedBytes}
			// 準備中の slot は書き込みの途中を歩いているので、その途中経過をその slot の使用量として名乗らない。
			// root 合計には配下の実体として数えたままにし、登録外の実体と読み違えられないようにする。
			if preparing[slotID] {
				continue
			}
			slots[slotID] = slotUsageSample{usage: slot, measuredAt: measuredAt}
		}
	}
	m.mu.Lock()
	// 対象一覧を撮った後に測った slot はこの回の walk より新しい。
	// 上書きすると slot 単位の測定結果が消えて次の周期まで pending へ戻るため、より新しい実測を残し、root 合計もその値へ揃える。
	for slotID, sample := range m.slotUsage {
		if !sample.measuredAt.After(targetsAt) {
			continue
		}
		slots[slotID] = sample
		root := ""
		if share, walked := shares[slotID]; walked {
			root = share.root
		} else if previous, known := m.usageShares[slotID]; known {
			root = previous.root
		}
		if rootSample, measured := samples[root]; measured && rootSample.err == "" {
			samples[root], shares[slotID] = applyUsageShare(rootSample, shares[slotID], root, sample.usage)
		}
	}
	m.rootUsage, m.slotUsage, m.sharedFiles, m.usageShares = samples, slots, caches, shares
	m.mu.Unlock()
	after, preparingAfter, err := m.slotUsageTargets(ctx)
	if err != nil || ctx.Err() != nil {
		return false
	}
	return usageTargetsSignature(targets, preparing) != usageTargetsSignature(after, preparingAfter)
}

// usageTargetsSignature は対象一覧を、walk の前後で比べられる 1 本の文字列にする。
// 登録・削除・準備状態の変化だけを拾えればよいので、repository の内訳は含めない。
func usageTargetsSignature(targets map[string][]workspace.SlotUsageTarget, preparing map[string]bool) string {
	entries := []string{}
	for root, list := range targets {
		for _, target := range list {
			entries = append(entries, fmt.Sprintf("%s\x00%s\x00%s\x00%t", root, target.SlotID, target.RelPath, preparing[target.SlotID]))
		}
	}
	sort.Strings(entries)
	return strings.Join(entries, "\n")
}

// forgetSlotUsage は削除の終わった slot（または snapshot）の実測を外し、寄与量を root 合計から引いて次の周期 walk まで Disk に残さない。
// 実体はもう無いので測り直さずに引くだけとし、root の他の部分の鮮度を偽らないよう測定時刻は据え置く。
// 寄与量を消してから引くので、同じキーを何度呼んでも 2 回目以降は何も引かない。
func (m *Manager) forgetSlotUsage(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.slotUsage, key)
	share, contributed := m.usageShares[key]
	delete(m.usageShares, key)
	if !contributed {
		return
	}
	rootSample, known := m.rootUsage[share.root]
	if !known || rootSample.err != "" {
		return
	}
	rootSample.bytes = subtractUsage(rootSample.bytes, share.logical)
	rootSample.allocated = subtractUsage(rootSample.allocated, share.allocated)
	rootSample.shared = subtractUsage(rootSample.shared, share.shared)
	m.rootUsage[share.root] = rootSample
}

// subtractUsage は差し引きの結果を 0 で止める。測定後に増えた slot を引くと負になり得るためである。
func subtractUsage(total, removed int64) int64 {
	if removed >= total {
		return 0
	}
	return total - removed
}

// addUsageDelta は root 合計へ差分を足し、0 で止める。
// 寄与量は直前の walk の値なので、その後に消えた分を引く差分は合計を負にし得る。
func addUsageDelta(total, previous, next int64) int64 {
	if next >= previous {
		return total + (next - previous)
	}
	return subtractUsage(total, previous-next)
}

// applyUsageShare は slot 1 個の新しい実測を、その slot の寄与量との差分として root 合計へ反映する。
// root の measuredAt は全体 walk の鮮度だけを表すため動かさない。
func applyUsageShare(rootSample rootUsageSample, previous usageShare, root string, usage workspace.SlotUsage) (rootUsageSample, usageShare) {
	rootSample.bytes = addUsageDelta(rootSample.bytes, previous.logical, usage.LogicalBytes)
	rootSample.allocated = addUsageDelta(rootSample.allocated, previous.allocated, usage.AllocatedBytes)
	rootSample.shared = addUsageDelta(rootSample.shared, previous.shared, usage.SharedBytes)
	return rootSample, usageShare{root: root, logical: usage.LogicalBytes, allocated: usage.AllocatedBytes, shared: usage.SharedBytes}
}

// recordUsageLocked は slot 単位の測定結果を公開し、root 合計を寄与量との差分で更新する。
// root がまだ一度も測れていないか直前の walk が失敗した回は、合計に触らず寄与量も据え置く。次の walk が両方を作り直す。
// 呼び出し側が m.mu を書き込みで持つ。
func (m *Manager) recordUsageLocked(key, root string, usage workspace.SlotUsage, measuredAt time.Time) {
	m.slotUsage[key] = slotUsageSample{usage: usage, measuredAt: measuredAt}
	rootSample, known := m.rootUsage[root]
	if !known || rootSample.err != "" {
		return
	}
	if m.usageShares == nil {
		m.usageShares = map[string]usageShare{}
	}
	m.rootUsage[root], m.usageShares[key] = applyUsageShare(rootSample, m.usageShares[key], root, usage)
}

// scheduleSlotUsageMeasurement は slot の中身が変わった直後に、その slot だけを background で測り、root 合計を差分で追随させる。
// 貸出の応答へ走査時間を持ち込まないため同期では測らず、停止中で受け付けられない場合は周期 walk へ委ねる。
// 並列度は予約した時点の設定で決め、background から設定を読み直さない。
func (m *Manager) scheduleSlotUsageMeasurement(slotID string) {
	concurrency := m.usageScanConcurrency()
	m.startBackground(func() {
		m.measureSlotUsage(m.ctx, slotID, concurrency)
	})
}

// scheduleReturnUsageMeasurement は返却の保存が終わった slot と、その保存で増えた workspace snapshot を background で測る。
// snapshot を持たない返却では sessionID を空にする。
func (m *Manager) scheduleReturnUsageMeasurement(slotID, sessionID string) {
	concurrency := m.usageScanConcurrency()
	m.startBackground(func() {
		m.measureSlotUsage(m.ctx, slotID, concurrency)
		if sessionID != "" {
			m.measureSnapshotUsage(m.ctx, sessionID)
		}
	})
}

// remeasureRootUsage は root 全体の測り直しを1本へ畳んで background へ回す。
// slot 単位では測れない登録外の実体が変わった `wx clear --unmanaged` の後にだけ要求する。
// 走っている間に届いた要求は落とさずに畳み、続けて追加の1巡を行う。
func (m *Manager) remeasureRootUsage() {
	if !m.claimRootUsageMeasurement() {
		return
	}
	started := m.startBackground(m.sweepRootUsageClaimed)
	if !started {
		// 停止中は測り直せないので実行権を手放し、次の起動後の周期 walk へ委ねる。
		m.usageMu.Lock()
		m.usageRunning, m.usageDirty = false, false
		m.usageMu.Unlock()
	}
}

// sweepRootUsage は周期 walk 1 回分を、明示の測り直しと同じ実行権の下で走らせる。
// 既に走っていれば dirty を立てて戻り、走っている側が続けてもう 1 巡する。
func (m *Manager) sweepRootUsage() {
	if !m.claimRootUsageMeasurement() {
		return
	}
	m.sweepRootUsageClaimed()
}

// sweepRootUsageClaimed は実行権を取った状態で walk を回し、畳まれた要求が無くなったら実行権を手放す。
// walk の間に対象一覧が変わった回は、合計が途中の状態を混ぜているので 1 度だけ続けて測り直す。
// 登録の変化が続く間に walk を回し続けないよう、この測り直しは要求 1 本につき 1 回に限る。
func (m *Manager) sweepRootUsageClaimed() {
	retried := false
	for {
		changed := m.measureRootUsage(m.ctx)
		if changed && !retried && m.ctx.Err() == nil {
			retried = true
			continue
		}
		if !m.nextRootUsageMeasurement() {
			return
		}
		retried = false
	}
}

// claimRootUsageMeasurement は測り直しの実行権を取る。既に走っていれば dirty を立てて false を返す。
func (m *Manager) claimRootUsageMeasurement() bool {
	m.usageMu.Lock()
	defer m.usageMu.Unlock()
	if m.usageRunning {
		m.usageDirty = true
		return false
	}
	m.usageRunning = true
	return true
}

// nextRootUsageMeasurement は畳まれた要求が残っていれば実行権を保ったまま true を返し、なければ手放す。
func (m *Manager) nextRootUsageMeasurement() bool {
	m.usageMu.Lock()
	defer m.usageMu.Unlock()
	if m.usageDirty {
		m.usageDirty = false
		return true
	}
	m.usageRunning = false
	return false
}

// maintainRootUsage は root 全体の walk を `storage.usage_scan_interval` ごとに走らせる常駐処理である。
// reconcile の周期とは独立させ、変化の契機は slot 単位の差分に任せて、全体 walk は貸出中の増分などを拾い直すためだけに残す。
// 起動直後に 1 度測るのは、Status を pending のまま長く出さないためである。
// 周期は前回の walk の終了時刻から数え、reload で周期が変わったときは待ちを作り直す。
// commentlint:allow-long -- reconcile と周期を分けた理由と、待ちの起点を 1 か所で示す
func (m *Manager) maintainRootUsage() {
	m.sweepRootUsage()
	last := time.Now()
	for {
		interval := usageScanInterval(m.Config().System.Storage.UsageScanInterval.Duration)
		if m.rootUsageNeedsRetry() {
			// 測れなかった root は差分更新も削除の差し引きも受け付けないため、周期を待たずに早めに測り直す。
			interval = min(interval, usageScanRetryInterval)
		}
		timer := time.NewTimer(time.Until(last.Add(interval)))
		select {
		case <-m.ctx.Done():
			timer.Stop()
			return
		case <-m.usageReloads:
			timer.Stop()
			continue
		case <-timer.C:
			m.sweepRootUsage()
			last = time.Now()
		}
	}
}

// usageScanRetryInterval は walk が失敗した後の測り直しの間隔の上限である。
const usageScanRetryInterval = time.Minute

// rootUsageNeedsRetry は直前の walk がどの root も測れなかったか、失敗を記録した root があるかを返す。
func (m *Manager) rootUsageNeedsRetry() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.rootUsage) == 0 {
		return true
	}
	for _, sample := range m.rootUsage {
		if sample.err != "" {
			return true
		}
	}
	return false
}

// usageScanInterval は検証を経ていない 0 以下の周期を既定値へ寄せる。0 のまま timer を作ると walk を回し続けるためである。
func usageScanInterval(interval time.Duration) time.Duration {
	if interval <= 0 {
		return time.Hour
	}
	return interval
}

// usageScanConcurrency は使用量の測定に渡す並列度を返す。1 未満は workspace 側で 1 に丸める。
func (m *Manager) usageScanConcurrency() int {
	return m.Config().System.Storage.UsageScanConcurrency
}

// measureSlotUsage は slot 1 個だけを測って cache へ載せ、root 合計を寄与量との差分で更新する。
// root 全体の walk を待たせずに方式と使用量を出すためだけの処理なので、失敗しても準備や貸出の結果は変えず記録に留める。
func (m *Manager) measureSlotUsage(ctx context.Context, slotID string, concurrency int) {
	locations, err := m.store.SlotUsageLocationsForSlot(ctx, slotID)
	if err != nil {
		m.log.Warn("list slot usage location", "slot_id", slotID, "error", err)
		return
	}
	if len(locations) == 0 {
		return
	}
	// 書き込みの途中にある slot を測ると途中経過を載せてしまうため、準備が終わった後の測定に任せる。
	if slotUsageUnderWrite(locations[0].SlotState) {
		return
	}
	target := workspace.SlotUsageTarget{SlotID: slotID, RelPath: locations[0].RelPath, Repositories: map[string]string{}}
	for _, location := range locations {
		target.Repositories[location.DirName] = location.MainPath
	}
	root := filepath.Clean(locations[0].RootPath)
	owner, release, err := m.usageRootDescriptor(root)
	if err != nil {
		m.log.Warn("open root for slot usage", "slot_id", slotID, "root", root, "error", err)
		return
	}
	defer release()
	usage, cache, err := workspace.MeasureSlotUsage(ctx, owner, target, m.sharedFileCache(root), concurrency)
	if err != nil {
		// 返却直後に削除が走る設定では、測る前に slot が消えるのは通常の順序である。
		if slotUsageErrorShouldBeLogged(ctx) && !errors.Is(err, os.ErrNotExist) {
			m.log.Warn("measure slot usage", "slot_id", slotID, "error", err)
		}
		return
	}
	m.mu.Lock()
	m.recordUsageLocked(slotID, root, usage, time.Now().UTC())
	// 公開済みの cache は measureRootUsage が previous として読むため、書き換えずに差し替える。
	// 部分走査した slot の prefix だけは結果で置き換え、検証できなかった古い entry を残さない。
	m.sharedFiles[root] = mergeSlotSharedFileCache(m.sharedFiles[root], cache, target.RelPath)
	m.mu.Unlock()
	// 削除と並走して forget の後にこの結果を載せると、消えた slot が寄与量ごと root 合計へ戻る。
	// 載せた後に登録を引き直し、回収済みなら引き直す。forget は冪等なので、先に forget 済みでも二重には引かない。
	if remaining, err := m.store.SlotUsageLocationsForSlot(ctx, slotID); err == nil && len(remaining) == 0 {
		m.forgetSlotUsage(slotID)
	}
}

// measureSnapshotUsage は返却で保存した workspace snapshot 1 個を測り、root 合計を寄与量との差分で更新する。
// snapshot はファイル 1 個なので fstatat だけで済み、root 全体は歩かない。
func (m *Manager) measureSnapshotUsage(ctx context.Context, sessionID string) {
	key := snapshotUsageKey(sessionID)
	snapshot, found, err := m.store.WorkspaceSnapshot(ctx, sessionID)
	if err != nil {
		m.log.Warn("read workspace snapshot for usage", "session_id", sessionID, "error", err)
		return
	}
	if !found {
		return
	}
	root := filepath.Clean(strings.TrimSuffix(snapshot.ArchivePath, string(filepath.Separator)+snapshot.RelPath))
	owner, release, err := m.usageRootDescriptor(root)
	if err != nil {
		m.log.Warn("open root for snapshot usage", "session_id", sessionID, "root", root, "error", err)
		return
	}
	defer release()
	usage, err := workspace.MeasureUsageFile(owner, snapshot.RelPath)
	if err != nil {
		if slotUsageErrorShouldBeLogged(ctx) && !errors.Is(err, os.ErrNotExist) {
			m.log.Warn("measure snapshot usage", "session_id", sessionID, "error", err)
		}
		return
	}
	m.mu.Lock()
	m.recordUsageLocked(key, root, usage, time.Now().UTC())
	m.mu.Unlock()
	// GC と並走して削除後に載せた値を残さないよう、slot と同じく登録を引き直す。
	if _, still, err := m.store.WorkspaceSnapshot(ctx, sessionID); err == nil && !still {
		m.forgetSlotUsage(key)
	}
}

// slotUsageErrorShouldBeLogged はキャンセルを通常の測定失敗として警告しない。
// daemon の停止時に、意図したキャンセルを障害としてログへ残さないための判定である。
func slotUsageErrorShouldBeLogged(ctx context.Context) bool {
	return ctx.Err() == nil
}

// mergeSlotSharedFileCache は他 slot の cache を保ったまま、測定対象 slot の entry を今回の結果へ差し替える。
// source の消失や symlink 化で今回の cache に現れない path は、次回に古い判定を再利用しないよう除外する。
func mergeSlotSharedFileCache(previous, measured workspace.SharedFileCache, relPath string) workspace.SharedFileCache {
	prefix := path.Clean(filepath.ToSlash(relPath))
	merged := make(workspace.SharedFileCache, len(previous)+len(measured))
	for name, shared := range previous {
		clean := path.Clean(filepath.ToSlash(name))
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			continue
		}
		merged[name] = shared
	}
	for name, shared := range measured {
		merged[name] = shared
	}
	return merged
}

// slotUsageTargets は測定対象の slot を root ごとにまとめる。
// DB を読めない回は前回値を維持し、管理対象を登録外の容量へ誤分類しない。
func (m *Manager) slotUsageTargets(ctx context.Context) (map[string][]workspace.SlotUsageTarget, map[string]bool, error) {
	locations, err := m.store.SlotUsageLocations(ctx)
	if err != nil {
		return nil, nil, err
	}
	targets := map[string][]workspace.SlotUsageTarget{}
	preparing := map[string]bool{}
	indexes := map[string]int{}
	for _, location := range locations {
		if slotUsageUnderWrite(location.SlotState) {
			preparing[location.SlotID] = true
		}
		root := filepath.Clean(location.RootPath)
		key := root + "\x00" + location.SlotID
		index, known := indexes[key]
		if !known {
			index = len(targets[root])
			indexes[key] = index
			targets[root] = append(targets[root], workspace.SlotUsageTarget{SlotID: location.SlotID, RelPath: location.RelPath, Repositories: map[string]string{}, File: location.File})
		}
		targets[root][index].Repositories[location.DirName] = location.MainPath
	}
	return targets, preparing, nil
}

// usageNamespaces は root 直下で走査してよい wx の予約 namespace を返す。
// 綴りは作成側の定数を出所にし、測定側が wx の layout を覚え直さなくて済むようにする。
func usageNamespaces() []workspace.UsageNamespace {
	return []workspace.UsageNamespace{
		{Path: unboundNamespace},
		{Path: archive.WorkspaceSnapshotDirectory, Files: true},
	}
}

// slotUsageUnderWrite は worktree を書いている最中の slot state を判定する。
// この間の実体は準備の途中経過でしかなく、完成後の使用量やコピー方式を表さない。
func slotUsageUnderWrite(slotState string) bool {
	switch slotState {
	case "ALLOCATING", "REGISTERING", "PREPARING":
		return true
	}
	return false
}

func (m *Manager) sharedFileCache(root string) workspace.SharedFileCache {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sharedFiles[filepath.Clean(root)]
}

func (m *Manager) rootDirectoryUsage(ctx context.Context, root string, targets []workspace.SlotUsageTarget, previous workspace.SharedFileCache, concurrency int) (workspace.RootUsage, workspace.SharedFileCache, error) {
	// root の旧 identity に依存せず、削除と同じ登録 path の現在の実体を測る。
	owner, err := os.OpenRoot(root)
	if err != nil {
		return workspace.RootUsage{}, nil, err
	}
	defer func() { _ = owner.Close() }()
	return workspace.MeasureRootUsage(ctx, owner, targets, usageNamespaces(), previous, concurrency)
}

// usageRootDescriptor は測定用に root を pin し、path 名ではなく descriptor で走査できるようにする。
// path walk では reload 後の置換 directory へ渡り得るため、使用量も pin 済み descriptor 経由で測る。
func (m *Manager) usageRootDescriptor(root string) (*os.Root, func(), error) {
	root = filepath.Clean(root)
	m.mu.RLock()
	_, known := m.roots[root]
	m.mu.RUnlock()
	if !known {
		return nil, nil, fmt.Errorf("%w: root is not registered", state.ErrOwnership)
	}
	_, release, err := m.existingRootDescriptor(root)
	if err != nil {
		return nil, nil, err
	}
	owner := m.rootHandleForRoot(root)
	if owner == nil {
		release()
		return nil, nil, fmt.Errorf("%w: root descriptor is unavailable", state.ErrOwnership)
	}
	if err := verifyRootDescriptorPath(root, owner); err != nil {
		release()
		return nil, nil, err
	}
	return owner, release, nil
}
