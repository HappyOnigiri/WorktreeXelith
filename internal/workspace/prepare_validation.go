package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/discovery"
	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/gitx"
	"github.com/HappyOnigiri/WorktreeX/internal/state"
)

func (p *Preparer) validatePreparedTarget(ctx context.Context, repo discovery.Repository, target, oid, slotID string, phase preparePhase, lockedRoot *os.Root, relative, expected, stage string) error {
	if identityErr := p.verifyPreparedTargetIdentity(lockedRoot, relative, expected); identityErr != nil {
		return fmt.Errorf("%s: %w", stage, identityErr)
	}
	if validationErr := p.validateExistingWorktreeOwnedForPhase(ctx, repo, target, oid, slotID, phase); validationErr != nil {
		return validationErr
	}
	if identityErr := p.verifyPreparedTargetIdentity(lockedRoot, relative, expected); identityErr != nil {
		return fmt.Errorf("%s after validation: %w", stage, identityErr)
	}
	return nil
}

// interrupted は中断由来の失敗をそのまま返し、それ以外では nil を返す。
// HEAD の検査は Git の失敗内容を見ずに結論だけを返すため、中断を区別せずに畳むと cancel しただけの slot が
// WORKTREE_OWNERSHIP_UNCERTAIN で隔離される。呼び出し側は結論を組み立てる前にこれで中断を切り分ける。
func interrupted(err error) error {
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	return nil
}

func (p *Preparer) validateExistingWorktree(ctx context.Context, repo discovery.Repository, target, oid string) error {
	return p.validateExistingWorktreeOwnedForPhase(ctx, repo, target, oid, "", preparePhaseCreate)
}

func (p *Preparer) validateExistingWorktreeOwnedForPhase(ctx context.Context, repo discovery.Repository, target, oid, slotID string, phase preparePhase) error {
	slotStates, repositoryStates := preparationOwnershipStates(phase)
	return stateOwnershipFailure(p.validateExistingWorktreeOwnedForStates(ctx, repo, target, oid, slotID, slotStates, repositoryStates))
}

// stateOwnershipFailure は所有権証明の失敗を state.ErrOwnership に正規化する。
// 呼び出し元は sentinel だけでフェイルクローズを判定するため、包み忘れた失敗は CoW の auto fallback など良性の失敗の経路へ落ち、証明できないまま貸し出される。
// ctx の中断はそのまま返す。中断を所有権失敗に見せると、cancel しただけの slot を隔離してしまう。
func stateOwnershipFailure(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, state.ErrOwnership) {
		return err
	}
	return fmt.Errorf("%w: %w", state.ErrOwnership, err)
}

// ValidateSlotWorktreeOwnership は、prepare/restore job が slot state を commit する前に repository level だけ READY になった worktree を検証する。
// daemon crash でこの中間状態が残るため、slot 昇格前に READY row だけで済ませず、正確な slot/path/registration を証明する。
func (p *Preparer) ValidateSlotWorktreeOwnership(ctx context.Context, repo discovery.Repository, target, oid, slotID string) error {
	return p.validateSlotWorktreeOwnershipForPhase(ctx, repo, target, oid, slotID, preparePhaseCreate)
}

// ValidateRestoringSlotWorktreeOwnership は restore 中に durable に READY と記録された repository の replay 検査である。
// 関係する slot は RESTORING のままにし、無関係な lifecycle state まで証明範囲を広げない。
func (p *Preparer) ValidateRestoringSlotWorktreeOwnership(ctx context.Context, repo discovery.Repository, target, oid, slotID string) error {
	return p.validateSlotWorktreeOwnershipForPhase(ctx, repo, target, oid, slotID, preparePhaseRestore)
}

func (p *Preparer) validateSlotWorktreeOwnershipForPhase(ctx context.Context, repo discovery.Repository, target, oid, slotID string, phase preparePhase) error {
	if slotID == "" {
		return fmt.Errorf("%w: slot ID is required for replay validation", state.ErrOwnership)
	}
	slotStates, repositoryStates := preparationOwnershipStates(phase)
	// この crash-replay 境界では repository row はすでに READY だが、関係する slot はまだ phase state にある。
	// その durable な中間 state だけを許可し、無関係な lifecycle state は受け入れない。
	repositoryStates = append(repositoryStates, "READY")
	if err := p.validateExistingWorktreeOwnedForStates(ctx, repo, target, oid, slotID, slotStates, repositoryStates); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: validate replayed slot worktree: %w", state.ErrOwnership, err)
	}
	return nil
}

func (p *Preparer) validateExistingWorktreeOwnedForStates(ctx context.Context, repo discovery.Repository, target, oid, slotID string, slotStates, repositoryStates []string) error {
	return p.validateExistingWorktreeOwned(ctx, repo, target, oid, slotID, slotStates, repositoryStates, false)
}

// validateExistingWorktreeOwned は requireRecordedIdentity のとき、open した identity を証明に渡して記録の欠落も失敗にする。
// 偽のときは空の record を完了前に中断した run として許し、retry で収束させる。
func (p *Preparer) validateExistingWorktreeOwned(ctx context.Context, repo discovery.Repository, target, oid, slotID string, slotStates, repositoryStates []string, requireRecordedIdentity bool) error {
	root, err := config.ExpandHome(p.Config.WorktreeRoot())
	if err != nil {
		return err
	}
	target = filepath.Clean(target)
	if !domain.IsWithin(root, target) {
		return errors.New("worktree target is outside wx ownership root")
	}
	owner, relativeTarget, closeOwner, err := p.openOwnedRoot(root, target)
	if err != nil {
		return fmt.Errorf("open worktree ownership root: %w", err)
	}
	defer closeOwner()
	if err := ValidateOwnershipMarkerAt(owner, root, target, p.markerIdentity(repo, slotID), string(repo.CommonDir)); err != nil {
		return err
	}
	ownedTarget, targetIdentity, err := domain.OpenDirectoryAt(owner, relativeTarget)
	if err != nil {
		return fmt.Errorf("worktree target is not physical: %w", err)
	}
	targetRoot := ownedTarget
	defer func() { _ = targetRoot.Close() }()
	gitMarker, err := owner.Lstat(filepath.Join(relativeTarget, ".git"))
	if err != nil || gitMarker.Mode()&os.ModeSymlink != 0 {
		return errors.New("missing or unsafe .git marker")
	}
	// Git の worktree registry は add/lock/unlock/remove が同じ common directory の
	// 管理情報を書き換える。検証だけを lock 外で行うと、list が worktrees/*/locked
	// を読む途中で entry の更新を跨ぎ、存在しない locked を読んで所有権不明にする。
	return p.Git.WithCommonDirLock(ctx, string(repo.CommonDir), func(lockCtx context.Context) error {
		// HEAD と登録情報は同じロック内で独立に読める。SQLite との照合は両方が揃ってから行う。
		if err := runChecksInOrder(lockCtx, []func(context.Context) error{
			func(ctx context.Context) error { return p.validateGitIdentity(ctx, targetRoot, repo, oid) },
			func(ctx context.Context) error {
				return ValidateRegisteredWorktreeAt(ctx, p.Git, string(repo.MainPath), owner, root, relativeTarget, targetIdentity, slotID, slotID != "")
			},
		}); err != nil {
			return err
		}
		if slotID == "" {
			return nil
		}
		if requireRecordedIdentity {
			return p.validateStateOwnershipWithIdentity(lockCtx, repo, target, slotID, targetIdentity, slotStates, repositoryStates)
		}
		proof, err := p.stateOwnershipProof(lockCtx, repo, target, slotID, slotStates, repositoryStates)
		if err != nil {
			return err
		}
		// 記録済み identity は実際に open した directory と一致しなければならない。空 record は完了前に中断した run を示すため retry で収束できる。
		// 異なる record は marker と Git metadata が再現されていても wx が prepare した directory ではないことを示す。
		if proof.DirIdentity != "" && proof.DirIdentity != targetIdentity {
			return fmt.Errorf("%w: worktree directory identity does not match the SQLite record", state.ErrOwnership)
		}
		return nil
	})
}

// detached HEAD は --symbolic-full-name で HEAD 自身に解決される。
// パスに改行が含まれても取り違えないよう、既知の OID と HEAD を末尾から照合する。
// 未作成の HEAD や曖昧な ref 名では個別に問い合わせ、common directory の不一致を先に報告する。
func (p *Preparer) validateGitIdentity(ctx context.Context, targetRoot *os.File, repo discovery.Repository, oid string) error {
	metadata, err := p.runGitInDirectory(ctx, targetRoot, "rev-parse", "--path-format=absolute", "--git-common-dir", "HEAD", "--symbolic-full-name", "HEAD")
	if interrupt := interrupted(err); interrupt != nil {
		return interrupt
	}
	commonPath, matched := strings.CutSuffix(metadata.Stdout, "\n"+oid+"\nHEAD\n")
	matched = matched && err == nil && metadata.Stderr == ""
	if !matched {
		common, err := p.runGitInDirectory(ctx, targetRoot, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return err
		}
		commonPath = strings.TrimSuffix(common.Stdout, "\n")
	}
	expectedCommon, err := filepath.EvalSymlinks(string(repo.CommonDir))
	if err != nil {
		return err
	}
	actualCommon, err := filepath.EvalSymlinks(commonPath)
	if err != nil || actualCommon != expectedCommon {
		return errors.New("common Git directory does not match")
	}
	if matched {
		return nil
	}
	head, err := p.runGitInDirectory(ctx, targetRoot, "rev-parse", "HEAD")
	if interrupt := interrupted(err); interrupt != nil {
		return interrupt
	}
	detached := false
	if err == nil {
		_, detachedErr := p.runGitInDirectory(gitx.WithExpectedExitCodes(ctx, 1), targetRoot, "symbolic-ref", "-q", "HEAD")
		if interrupt := interrupted(detachedErr); interrupt != nil {
			return interrupt
		}
		var gitErr *gitx.Error
		detached = errors.As(detachedErr, &gitErr) && gitErr.Result.ExitCode == 1
	}
	if err != nil || strings.TrimSpace(head.Stdout) != oid || !detached {
		return errors.New("HEAD is not the expected detached commit")
	}
	return nil
}

// ValidateReady は READY の所有権を確認してから、index を更新し得る git status を実行する。
func (p *Preparer) ValidateReady(ctx context.Context, repo discovery.Repository, target, oid string) error {
	if err := p.ValidateReadyOwnership(ctx, repo, target, oid); err != nil {
		return err
	}
	return p.ValidateTrackedClean(ctx, target)
}

// ValidateReadyOwnership は READY の marker・HEAD・lock reason 付き登録・記録済み identity を照合する。
// 貸出にはこの検査の後に ValidateTrackedClean も必要になる。
func (p *Preparer) ValidateReadyOwnership(ctx context.Context, repo discovery.Repository, target, oid string) error {
	root, err := config.ExpandHome(p.Config.WorktreeRoot())
	if err != nil {
		return err
	}
	common, err := filepath.EvalSymlinks(string(repo.CommonDir))
	if err != nil {
		return err
	}
	slotID, err := p.validateRemovalOwnership(repo, root, target, common)
	if err != nil {
		return err
	}
	return stateOwnershipFailure(p.validateExistingWorktreeOwned(ctx, repo, target, oid, slotID, []string{"READY"}, []string{"READY"}, true))
}

// ValidateRetainedWorktree は保存時の HEAD と登録済みの slot・worktree の同一性を照合する。
func (p *Preparer) ValidateRetainedWorktree(ctx context.Context, repo discovery.Repository, target, oid, slotID string) error {
	return p.validateExistingWorktreeOwned(ctx, repo, target, oid, slotID, []string{"SNAPSHOTTED"}, []string{"READY"}, true)
}

// ValidateOwnership は index や working tree の clean を要求せず、physical および Git-administrative ownership invariant を検証する。
// 復元した leased session には archived user の tracked changes が意図的に含まれる。
func (p *Preparer) ValidateOwnership(ctx context.Context, repo discovery.Repository, target, oid string) error {
	if err := p.validateExistingWorktree(ctx, repo, target, oid); err != nil {
		return err
	}
	root, err := config.ExpandHome(p.Config.WorktreeRoot())
	if err != nil {
		return err
	}
	common, err := filepath.EvalSymlinks(string(repo.CommonDir))
	if err != nil {
		return err
	}
	slotID, err := p.validateRemovalOwnership(repo, root, target, common)
	if err != nil {
		return err
	}
	owner, relativeTarget, closeOwner, openErr := p.openOwnedRoot(root, target)
	if openErr != nil {
		return openErr
	}
	defer closeOwner()
	directory, targetIdentity, openErr := domain.OpenDirectoryAt(owner, relativeTarget)
	if openErr != nil {
		return openErr
	}
	if closeErr := directory.Close(); closeErr != nil {
		return closeErr
	}
	// 所有権検査の worktree registry 読み取りも、prepare/remove の Git 更新と同じ
	// common-directory lock 下で行う。検査中に lock ファイルが更新されると、Git の
	// list が一時的な registry を読み、正しい worktree を所有権不明として扱う。
	if err := p.Git.WithCommonDirLock(ctx, string(repo.CommonDir), func(lockCtx context.Context) error {
		return ValidateRegisteredWorktreeAt(lockCtx, p.Git, string(repo.MainPath), owner, root, relativeTarget, targetIdentity, slotID, true)
	}); err != nil {
		return err
	}
	return p.validateStateOwnershipWithIdentity(ctx, repo, target, slotID, targetIdentity, allOwnershipSlotStates, allOwnershipRepositoryStates)
}

func (p *Preparer) validateRemovalOwnership(repo discovery.Repository, root, target, common string) (string, error) {
	owner, _, closeOwner, err := p.openOwnedRoot(root, target)
	if err != nil {
		return "", err
	}
	defer closeOwner()
	return ValidateRemovalOwnershipAt(owner, root, target, p.markerIdentity(repo, ""), common)
}

// ValidateRestoringOwnership は restore lock の保持中に使う slot-bound ownership 検査である。
// この検査で slot ID を保持し、同じ path にある別の wx lock reason を restore handoff が受け入れることを防ぐ。
func (p *Preparer) ValidateRestoringOwnership(ctx context.Context, repo discovery.Repository, target, oid, slotID string) error {
	return p.validateExistingWorktreeOwnedForPhase(ctx, repo, target, oid, slotID, preparePhaseRestore)
}

var (
	allOwnershipSlotStates       = []string{"PREPARING", "RESTORING", "READY", "LEASED", "DRAINING", "SNAPSHOTTING", "SNAPSHOTTED", "ARCHIVED", "REMOVING", "RETIRING"}
	allOwnershipRepositoryStates = []string{"PREPARING", "PREPARE_RUNNING", "UPDATE_PENDING", "UPDATE_RUNNING", "RESTORING", "RESTORE_RUNNING", "READY", "LEASED", "RETIRING"}
)

func preparationOwnershipStates(phase preparePhase) ([]string, []string) {
	if phase == preparePhaseRestore {
		return []string{"RESTORING"}, []string{"RESTORING", "RESTORE_RUNNING"}
	}
	if phase == preparePhaseUpdate {
		return []string{"PREPARING"}, []string{"UPDATE_RUNNING"}
	}
	return []string{"PREPARING"}, []string{"PREPARING", "PREPARE_RUNNING"}
}

func (p *Preparer) validateStateOwnership(ctx context.Context, repo discovery.Repository, target, slotID string, slotStates, repositoryStates []string) error {
	_, err := p.stateOwnershipProof(ctx, repo, target, slotID, slotStates, repositoryStates)
	return err
}

// stateOwnershipProof は proof を返す validateStateOwnership であり、記録済み identity を自分で比較する caller が使う。
func (p *Preparer) stateOwnershipProof(ctx context.Context, repo discovery.Repository, target, slotID string, slotStates, repositoryStates []string) (state.WorktreeOwnership, error) {
	if slotID == "" {
		return state.WorktreeOwnership{}, nil
	}
	if p.Ownership == nil {
		return state.WorktreeOwnership{}, fmt.Errorf("%w: state-backed worktree ownership validator is required", state.ErrOwnership)
	}
	dirName, err := p.worktreeDirName(target)
	if err != nil {
		return state.WorktreeOwnership{}, err
	}
	proof, err := p.Ownership.ValidateWorktreeOwnership(ctx, state.WorktreeOwnershipRequest{
		SlotID:       slotID,
		RepositoryID: string(repo.ID),
		WorkspaceID:  "",
		RootID:       p.RootID,
		SlotRelPath:  p.SlotRelPath,
		DirName:      dirName,
		// DirIdentity は意図的に空のままにする。この helper は worktree directory の作成前後で実行されるため identity を保証できない。
		// descriptor を保持する caller は validateStateOwnershipWithIdentity で渡し、record だけを比較する caller は返された proof から読む。
		CommonDir:               string(repo.CommonDir),
		AllowedSlotStates:       slotStates,
		AllowedRepositoryStates: repositoryStates,
	})
	return proof, stateOwnershipFailure(err)
}

// validateStateOwnershipWithIdentity は caller が worktree directory を open した後に使う fail-closed 形式である。
// identity を提示することで、SQLite record の欠落を暗黙の成功ではなく失敗にする。
func (p *Preparer) validateStateOwnershipWithIdentity(ctx context.Context, repo discovery.Repository, target, slotID, dirIdentity string, slotStates, repositoryStates []string) error {
	if slotID == "" {
		return nil
	}
	if p.Ownership == nil {
		return fmt.Errorf("%w: state-backed worktree ownership validator is required", state.ErrOwnership)
	}
	if dirIdentity == "" {
		return fmt.Errorf("%w: worktree directory identity is unavailable", state.ErrOwnership)
	}
	dirName, err := p.worktreeDirName(target)
	if err != nil {
		return err
	}
	_, err = p.Ownership.ValidateWorktreeOwnership(ctx, state.WorktreeOwnershipRequest{
		SlotID:                  slotID,
		RepositoryID:            string(repo.ID),
		RootID:                  p.RootID,
		SlotRelPath:             p.SlotRelPath,
		DirName:                 dirName,
		DirIdentity:             dirIdentity,
		CommonDir:               string(repo.CommonDir),
		AllowedSlotStates:       slotStates,
		AllowedRepositoryStates: repositoryStates,
	})
	return stateOwnershipFailure(err)
}

// validateTrackedCleanOwned は tracked status の前後で worktree の所有権を確認し、stage を失敗の文脈として使う。
func (p *Preparer) validateTrackedCleanOwned(ctx context.Context, target string, lockedRoot *os.Root, relative, identity, stage string) error {
	if err := p.verifyPreparedTargetIdentity(lockedRoot, relative, identity); err != nil {
		return fmt.Errorf("wx worktree ownership changed before %s: %w", stage, err)
	}
	if err := p.ValidateTrackedClean(ctx, target); err != nil {
		return err
	}
	if err := p.verifyPreparedTargetIdentity(lockedRoot, relative, identity); err != nil {
		return fmt.Errorf("wx worktree ownership changed during %s: %w", stage, err)
	}
	return nil
}

// ErrTrackedChanges は worktree の tracked file に変更が残っていることを示す。
// 再試行しても内容は変わらないため、貸出が READY standby をこの理由で棄却したら、
// 呼び出し元は slot を READY のまま残さず回収して補充へ回す。
var ErrTrackedChanges = errors.New("prepared worktree has tracked changes")

// ValidateTrackedClean は所有権を確認済みの worktree で追跡対象に変更がないかを調べる。
func (p *Preparer) ValidateTrackedClean(ctx context.Context, target string) error {
	root, err := config.ExpandHome(p.Config.WorktreeRoot())
	if err != nil {
		return err
	}
	owner, relative, closeOwner, err := p.openOwnedRoot(root, target)
	if err != nil {
		return err
	}
	defer closeOwner()
	directory, _, err := domain.OpenDirectoryAt(owner, relative)
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	// `--ignore-submodules=untracked` は親の `submodule.<name>.ignore` と `diff.ignoreSubmodules` を上書きし、
	// 利用者が `all` や `dirty` を設定していても子の tracked 変更・gitlink のずれを報告させる。
	// 値を `none` にしないのは、親側の `--untracked-files=no` と揃えて子の untracked file を許すためである。
	// commentlint:allow-long -- ユーザー設定で dirty な子が READY へ抜ける経路を塞ぐ指定なので、値の選択理由を残す
	status, err := p.Git.RunAt(ctx, directory, nil, nil, "status", "--porcelain=v1", "--untracked-files=no", "--ignore-submodules=untracked")
	if err != nil {
		return err
	}
	if strings.TrimSpace(status.Stdout) != "" {
		return ErrTrackedChanges
	}
	return nil
}
