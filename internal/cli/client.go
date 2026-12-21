package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/HappyOnigiri/WorktreeX/internal/config"
	"github.com/HappyOnigiri/WorktreeX/internal/daemon"
	"github.com/HappyOnigiri/WorktreeX/internal/diag"
	"github.com/HappyOnigiri/WorktreeX/internal/domain"
	"github.com/HappyOnigiri/WorktreeX/internal/fdexec"
	"github.com/HappyOnigiri/WorktreeX/internal/hookconfig"
	"github.com/HappyOnigiri/WorktreeX/internal/i18n"
	"github.com/HappyOnigiri/WorktreeX/internal/launchd"
	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
	"github.com/HappyOnigiri/WorktreeX/internal/tui"
)

type Client struct {
	RPC           rpc.Client
	Config        config.Config
	forceWorktree bool
	pullRequests  []string
	// startPoint と leaseLink は wx new --start-point / --link の値で、nil なら指定がない。
	startPoint, leaseLink *string
	// daemonGate は同一起動内の接続確認を一度にまとめる。
	// Client は値で複製されるため、複製をまたいで共有できるようポインタで持つ。nil の Client は毎回確認する。
	daemonGate *daemonGate

	// beforeAgentStart は lease directory descriptor を開いた後に lexical root を置換する test 用 barrier。
	// production client では nil のままにし、子 process は fdexec 経由で起動する。
	beforeAgentStart func()
}

// defaultDiscoveryBudget は config.Defaults().System.Discovery.Timeout と同じ値。
// config.Load を経ない呼び出しでも discovery RPC を固定の短い client timeout に落とさないための下限である。
const defaultDiscoveryBudget = 30 * time.Second

// daemonKickstartTimeout と daemonKickstartPoll は launchd 起動後の確認予算と間隔である。
// duration の単位を直接書き、測定対象に含まれない算術で待機時間を組み立てない。
const (
	daemonKickstartTimeout time.Duration = 3_000_000_000
	daemonKickstartPoll    time.Duration = 50_000_000
)

// discoveryTimeout は repository discovery を行う RPC の制限時間を返す。
// daemon の discovery.timeout に余裕を足し、予定どおり進む大規模 root の探索を client 側で中断しない。
func (c Client) discoveryTimeout() time.Duration {
	budget := c.Config.System.Discovery.Timeout.Duration
	if budget <= 0 {
		budget = defaultDiscoveryBudget
	}
	return budget + 10*time.Second
}

func New(cfg config.Config) (Client, error) {
	socket, err := config.SocketPath()
	if err != nil {
		return Client{}, err
	}
	// この client の RPC は再起動をまたぐ lease、agent 登録、heartbeat、release に使う。
	// ConnectRetry は送信前の接続失敗だけを再試行するため、実行中の要求は重複しない。予算は hook と同じ 2 秒である。
	return Client{RPC: rpc.Client{Socket: socket, Timeout: 5 * time.Second, ConnectRetry: 2 * time.Second}, Config: cfg, daemonGate: &daemonGate{}}, nil
}

// daemonGate は接続確認の結果を Client の複製をまたいで共有する。
// policy 起動・RunAgent・RunResume・scope 解決が重なっても、同じ起動では確認を一度だけ行う。
type daemonGate struct {
	once sync.Once
	err  error
}

// ensureDaemon は daemon への接続を確認し、未待受時だけ launchd で起動する。
// 同じ起動での2回目以降は最初の結果をそのまま返し、確認済みの接続を再検査しない。
func (c Client) ensureDaemon(ctx context.Context) error {
	if c.daemonGate == nil {
		return c.checkDaemon(ctx)
	}
	c.daemonGate.once.Do(func() { c.daemonGate.err = c.checkDaemon(ctx) })
	return c.daemonGate.err
}

// checkDaemon は副作用のない Ping で応答を確かめ、接続確立に失敗したときだけ launchd で起動する。
// 応答遅延・未知 method・RPC error を未待受と見なすと、他 session を処理中の daemon を終了させるため、再起動を促すエラーにする。
func (c Client) checkDaemon(ctx context.Context) error {
	var pong map[string]any
	err := c.RPC.Call(ctx, "Ping", struct{}{}, &pong)
	if err == nil {
		return nil
	}
	if !rpc.IsConnectError(err) {
		return i18n.WrapError(err, "cli.daemon.request_incomplete", map[string]any{"Error": err.Error()})
	}
	if err := launchd.Kickstart(ctx); err != nil {
		return daemonRecoveryError("cli.daemon.unavailable", err)
	}
	deadline := time.Now().Add(daemonKickstartTimeout)
	for time.Now().Before(deadline) {
		if err := c.RPC.Call(ctx, "Ping", struct{}{}, &pong); err == nil {
			return nil
		}
		time.Sleep(daemonKickstartPoll)
	}
	return daemonRecoveryError("cli.daemon.not_ready", nil)
}

// daemonRecoveryError は通常は doctor を案内し、現在の executable と plist が不一致なら daemon install を案内する。
// plist を検査できなくても、元の接続失敗を別の失敗に置き換えない。
func daemonRecoveryError(reasonID string, cause error) error {
	hint := i18n.Message{ID: "cli.daemon.hint_doctor"}
	if status, err := launchd.CurrentPlistStatus(); err == nil && status == launchd.PlistStale {
		hint = i18n.Message{ID: "cli.daemon.hint_install"}
	}
	reason := i18n.Message{ID: reasonID}
	if cause != nil {
		return i18n.WrapError(cause, "cli.daemon.recovery", map[string]any{
			"Reason": reason, "Error": cause.Error(), "Hint": hint,
		})
	}
	return i18n.NewError("cli.daemon.recovery_no_cause", map[string]any{"Reason": reason, "Hint": hint})
}

func (c Client) runAgent(ctx context.Context, agent string, args, branches []string, fresh bool, explicitResume string) int {
	return c.runAgentFrom(ctx, agent, args, branches, fresh, explicitResume, "")
}

func (c Client) runAgentFrom(ctx context.Context, agent string, args, branches []string, fresh bool, explicitResume, sourceCWD string) int {
	return c.runAgentResolved(ctx, agent, args, branches, fresh, explicitResume, sourceCWD, nil, false, false)
}

// runAgentResolved は再開先を解決済みで受け取れる起動経路である。
// resolved が nil のときだけここで resolveResume を呼ぶ。起動場所の policy より先に会話を解決した経路は、
// 同じ問い合わせを二度行わず、picker の再表示も起こさないよう解決済みの結果を渡す。
func (c Client) runAgentResolved(ctx context.Context, agent string, args, branches []string, fresh bool, explicitResume, sourceCWD string, resolved *resumeTarget, skipOnboarding, forceSetupCheck bool) int {
	intent := parseResumeIntent(agent, args)
	if len(c.pullRequests) > 0 && (fresh || explicitResume != "" || resolved != nil || intent.Kind != resumeIntentNone || intent.Notice) {
		return c.rejectPullRequestOptions()
	}
	if err := c.ensureDaemon(ctx); err != nil {
		cliError(c, err)
		return 1
	}
	cwd, err := os.Getwd()
	if err != nil {
		cliError(c, err)
		return 1
	}
	if sourceCWD != "" {
		cwd = sourceCWD
	}
	if err := validateResumeOptions(intent, explicitResume, fresh, branches); err != nil {
		cliError(c, err)
		return 2
	}
	if explicitResume == "" && intent.Notice {
		fmt.Fprintln(os.Stderr, cliLocalizer(c).Localize("cli.notice.codex_exec_resume", nil))
	}
	var target resumeTarget
	resuming := resolved != nil
	if resolved != nil {
		target = *resolved
	} else if target, resuming, err = c.resolveResume(ctx, agent, cwd, intent, explicitResume); err != nil {
		cliError(c, err)
		return 1
	}
	plan := launchPlan{agent: agent, args: args, branches: branches, pullRequests: c.pullRequests, cwd: cwd, explicitResume: explicitResume, intentKind: intent.Kind, intentPrefix: intent.Prefix, intentRest: intent.Rest, intentCodexExec: intent.CodexExec, target: target, resuming: resuming, fresh: fresh}
	plan.skipOnboarding = skipOnboarding
	plan.forceSetupCheck = forceSetupCheck
	if forceSetupCheck && (resuming || skipOnboarding) {
		return c.rejectSetupCheck()
	}
	if resuming {
		if target.WXSessionID != "" {
			var status resumeStatus
			if err := c.RPC.Call(ctx, "ResumeStatus", map[string]string{"wx_session_id": target.WXSessionID}, &status); err != nil {
				cliError(c, err)
				return 1
			}
			// wx resume は会話の再開なので、agent を持たない貸出 session は受け付けない。
			if leaseAgentKind(status.Agent) {
				localizer := cliLocalizer(c)
				fmt.Fprintln(os.Stderr, localizer.Localize("cli.error_prefix", nil),
					localizer.Localize("cli.resume.lease_not_agent", map[string]any{"SessionID": target.WXSessionID}))
				return 2
			}
			plan.fork = resumeSourceInUse(status.State)
			if plan.agent == "" {
				plan.agent = status.Agent
			} else if plan.fork && status.Agent != plan.agent {
				cliError(c, i18n.NewError("cli.fork.agent_mismatch", nil))
				return 1
			}
			if err := checkResumeIdentity(plan.target, status); err != nil {
				cliError(c, err)
				return 1
			}
			if explicitResume != "" && plan.agent == "codex" {
				// agent 省略の wx resume は初回解析時に種別が分からないため、status 解決後に Codex の形を確定する。
				resolvedIntent := parseCodexResumeIntent(plan.args)
				plan.intentKind = resolvedIntent.Kind
				plan.intentPrefix = resolvedIntent.Prefix
				plan.intentRest = resolvedIntent.Rest
				plan.intentCodexExec = resolvedIntent.CodexExec
			}
			plan.target.Agent = plan.agent
			if plan.target.AgentSessionID == "" {
				plan.target.AgentSessionID = status.AgentSessionID
			}
			if !c.applyResumeStatus(ctx, &plan, status) {
				return 1
			}
		} else if target.CWD == "" {
			localizer := cliLocalizer(c)
			fmt.Fprintln(os.Stderr, localizer.Localize("cli.error_prefix", nil), localizer.Localize("cli.no_working_directory", nil))
			return 1
		}
	}
	plan.hooksReady = hookconfig.Available(plan.agent)
	// 復元できない worktree と、作り直せば済む worktree の失敗だけ 1 度だけやり直す。
	// 2 度目の結果は成否にかかわらずそのまま返し、再試行を繰り返さない。
	exit, relaunch := c.launch(ctx, plan)
	if plan.fork && relaunch != nil {
		// 返却と競合した fork は、通常の復元が持つ fresh の再試行枠を消費しない。
		exit, relaunch = c.launch(ctx, *relaunch)
	}
	if relaunch == nil {
		return exit
	}
	exit, _ = c.launch(ctx, *relaunch)
	return exit
}

// interruptibleSetup は貸出の取得と worktree の準備待ちの間だけ signal を捕まえる ctx を返す。
// 既定の disposition のままだと Ctrl-C で client が即死し、返却の defer が走らないまま貸出が残る。
// 返した stop は agent の起動前に呼び、以降の signal 中継は startAgent の Notify へ渡す。
func interruptibleSetup(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// interruptedDuringSetup は待機が呼び出し側の cancel ではなく signal で終わったかを返す。
func interruptedDuringSetup(ctx, setupCtx context.Context) bool {
	return setupCtx.Err() != nil && ctx.Err() == nil
}

// launch は lease を取り、worktree の準備を待って agent を起動する。
// やり直す価値のある失敗で終わったときだけ、やり直しに使う plan を返す。
func (c Client) launch(ctx context.Context, plan launchPlan) (int, *launchPlan) {
	// 新しいリリースの案内は進捗表示より前の 1 行にする。daemon の記録を読むだけで、失敗しても起動は続く。
	c.announceUpdate(ctx)
	// 貸出前に確認する。cancel されたら slot を作らずに終える。
	if !c.confirmLinkedWorktreeBase(ctx, plan.leaseBaseCWD(), true) {
		fmt.Fprintln(os.Stderr, cliLocalizer(c).Localize("cli.launch_cancelled", nil))
		return 1, nil
	}
	if !plan.setupResolved && !plan.resuming {
		var decision setupOnboardingDecision
		var cancelled bool
		var setupErr error
		if plan.forceSetupCheck {
			decision, setupErr = c.resolveForcedSetup(ctx, plan.cwd)
		} else {
			decision, cancelled, setupErr = c.resolveInitialSetup(ctx, plan.cwd, !plan.skipOnboarding)
		}
		if setupErr != nil {
			cliError(c, setupErr)
			return 1, nil
		}
		if cancelled {
			return 1, nil
		}
		plan.setupResolved = true
		plan.setupCheckRepositories = decision.Repositories
		plan.forceCold = decision.ForceCold
	}
	var lease daemon.Lease
	method, params := c.launchLeaseRequest(plan)
	operationKey, err := domain.NewID()
	if err != nil {
		reportStepError(cliLanguage(c), "cli.step.create_identity", err)
		return 1, nil
	}
	// ResolveAndLease と Resume は daemon 側で repository discovery を同期実行する。
	// cold な複数 repository root でも、discovery.timeout 内の探索を client 側の既定 timeout で中断しない。
	budget := c.discoveryTimeout()
	if method == "Resume" && c.Config.MaxReadinessTimeout() > 0 {
		budget = c.Config.MaxReadinessTimeout()
	}
	// 貸出から準備待ちまでは signal を捕まえ、中断でも返却の defer を走らせてから終える。
	setupCtx, stopSetupSignals := interruptibleSetup(ctx)
	defer stopSetupSignals()
	leaseCtx, cancelLease := context.WithTimeout(setupCtx, budget)
	defer cancelLease()
	// 準備の待機は無表示だと cold start と待機枠更新の区別が付かない。
	// 確認や結果の出力より前に必ず消す必要があるため、失敗経路でも都度 finish する。
	waiting := c.startLeaseProgress()
	defer waiting.finish()
	var forkReply daemon.ForkLeaseReply
	var result any = &lease
	if plan.fork {
		result = &forkReply
	}
	if err := c.RPC.CallWithKey(leaseCtx, method, "launch:"+operationKey, params, result); err != nil {
		waiting.finish()
		if interruptedDuringSetup(ctx, setupCtx) {
			fmt.Fprintln(os.Stderr, cliLocalizer(c).Localize("cli.interrupted", nil))
			return 1, nil
		}
		if plan.fork && rpc.IsUnknownMethod(err) {
			cliError(c, i18n.NewError("cli.fork.update_daemon", nil))
			return 1, nil
		}
		if relaunch := c.relaunchPlan(ctx, plan, err); relaunch != nil {
			return 1, relaunch
		}
		cliError(c, err)
		return 1, nil
	}
	if plan.fork {
		if forkReply.SourceReleased {
			waiting.finish()
			return 1, c.resumeAfterForkRelease(setupCtx, plan)
		}
		lease = forkReply.Lease
	}
	setupCheck := plan.setupCheckRepositories
	readiness := readinessForLease(c.Config, lease, plan.resuming, plan.leaseKind, plan.hooksReady, len(setupCheck) > 0)
	waiting.setReadiness(readiness.Mode)
	if readiness.Reason == readinessReasonHooksUnavailable {
		waiting.line(cliLocalizer(c).Localize("cli.readiness.hooks_missing", nil))
	}
	if !lease.ReadinessProgress {
		// readiness.progress は repository 文脈を daemon だけが解決できるため、
		// global 設定で仮表示した resolving 行も lease 応答後に消す。
		waiting.finish()
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.RPC.CallWithKey(releaseCtx, "Release", "release:"+lease.SessionID+":client-exit", map[string]any{"session_id": lease.SessionID, "token": lease.Token, "reason": "client-exit"}, nil)
	}()
	// wx clear --all の終了要求は heartbeat と agent 登録の応答で届く。
	// 要求を受けたら agent の process group へ一度だけ SIGTERM を送り、停止を確認してから daemon へ応答する。
	terminator := &agentTerminator{}
	heartbeatDone := make(chan struct{})
	go c.watchTermination(ctx, lease, terminator, heartbeatDone)
	defer close(heartbeatDone)
	defer terminator.confirm(c, lease)
	args := plan.args
	if plan.resuming && plan.leaseKind == "" {
		args = plan.resumeLaunchArgs(lease.Path)
	}
	// 複数 repository の workspace では CWD が repository の親になるため、配下の agent 資産は --add-dir でしか読まれない。
	// 貸出コマンドは agent ではなく、この引数の作法を持たない。
	if plan.leaseKind == "" {
		args = addDirArgs(leaseAddDirs(c.Config, lease), args)
	}
	envOverrides := []string{"WX_SESSION_ID=" + lease.SessionID, "WX_SESSION_TOKEN=" + lease.Token, "WX_DAEMON_SOCKET=" + c.RPC.Socket, "WX_WORKSPACE_ROOT=" + lease.Path, "WX_SOURCE_WORKSPACE=" + lease.SourceWorkspace, "WX_READINESS_TIMEOUT=" + leaseReadinessTimeout(c.Config, lease).String(), "WX_SOURCE_CWD=" + plan.cwd}
	if plan.fork {
		envOverrides = append(envOverrides, "WX_FORK_SOURCE_ID="+plan.target.AgentSessionID)
	} else if plan.fresh {
		envOverrides = append(envOverrides, "WX_RECOVERY_DISCARDED=1")
	}
	env := childEnvironment(os.Environ(), envOverrides)
	// 通常起動も先行配置を待つ。hook が使える Early Ready だけ残りの準備と重ねる。
	// 会話の再開は復元と ID の移譲を完了してから agent を起動する。
	if !lease.Ready {
		readinessTimeout := leaseReadinessTimeout(c.Config, lease)
		waitCtx, cancel := context.WithTimeout(setupCtx, readinessTimeout)
		waiting.watch(waitCtx, c.RPC, lease)
		err = c.RPC.Call(waitCtx, readiness.WaitMethod, map[string]any{"session_id": lease.SessionID, "token": lease.Token, "timeout_ms": int(readinessTimeout.Milliseconds())}, nil)
		waiting.finish()
		cancel()
		if err != nil {
			if interruptedDuringSetup(ctx, setupCtx) {
				fmt.Fprintln(os.Stderr, cliLocalizer(c).Localize("cli.interrupted_preparing", nil))
				return 1, nil
			}
			if relaunch := c.relaunchPlan(ctx, plan, err); relaunch != nil {
				return 1, relaunch
			}
			if len(setupCheck) > 0 {
				stage := newProbeStage(probeStageFullReady, err)
				c.finishInitialSetupCheck(setupCtx, lease, setupCheck, []diag.Finding{probePrepareProblem(lease.SourceWorkspace, lease.Path, stage)}, false, false)
			}
			reportStepError(cliLanguage(c), "cli.workspace_preparation", err)
			return 1, nil
		}
	}
	waiting.finish()
	// 起動前・準備待ちの間に終了要求が届いていたら、agent を起動せずにそのまま応答する。
	if terminator.requested() {
		fmt.Fprintln(os.Stderr, cliLocalizer(c).Localize("cli.clear_stop", nil))
		return 1, nil
	}
	if len(setupCheck) > 0 {
		_, findings := c.inspectLeasedWorkspace(setupCtx, lease.SourceWorkspace, lease.SessionID, lease.Path, true)
		completion := c.finishInitialSetupCheck(setupCtx, lease, setupCheck, findings, true, plan.canStartInitialSetup())
		if completion.Action == setupCompletionCancel {
			return 1, nil
		}
		if completion.Action == setupCompletionSave {
			return 0, nil
		}
		if completion.Action == setupCompletionStart {
			args = append(args, initialSetupPromptArgs(completion.Prompt)...)
		}
	}
	// Codex の multi-repository 起動だけ、source workspace の明示的 trust を lease root へ渡す。
	// config.toml の読み取りは readiness 完了後に行い、起動直前の設定を反映する。
	args = codexTrustArgs(plan.agent, plan.leaseKind, lease, args)
	if plan.leaseKind == "" {
		args = codexNoDaemonArgs(plan.agent, c.Config.CodexNoDaemonForWorkspace(lease.SourceWorkspace), args)
	}
	if plan.fork {
		fmt.Fprintln(os.Stderr, cliLocalizer(c).Localize("cli.fork.launch", map[string]any{"Path": lease.Path}))
	}
	// ここから先の signal は agent へ中継するので、準備待ち用の捕捉は返す。
	stopSetupSignals()
	exit := c.startAgent(ctx, plan.agent, lease, args, env, terminator)
	if plan.fork && exit != 0 {
		fmt.Fprintln(os.Stderr, cliLocalizer(c).Localize("cli.fork.agent_failed", map[string]any{"Agent": plan.agent, "Code": exit}))
	}
	return exit, nil
}

// startAgent は lease の inode に束縛した CWD で agent を起動し、終了 status を返す。
func (c Client) startAgent(ctx context.Context, agent string, lease daemon.Lease, args, env []string, terminator *agentTerminator) int {
	leaseDirectory, err := openLeaseDirectory(c.Config, lease)
	if err != nil {
		reportStepError(cliLanguage(c), "cli.step.pin_cwd", err)
		return 1
	}
	defer func() { _ = leaseDirectory.Close() }()
	if c.beforeAgentStart != nil {
		c.beforeAgentStart()
	}
	// descriptor-bound trampoline は子 process の exec(2) 直前に fchdir(2) する。
	// lexical wx root が rename・symlink・実体置換されても agent CWD は lease inode を指す。
	helper, helperErr := os.Executable()
	if helperErr != nil {
		reportStepError(cliLanguage(c), "cli.step.locate_helper", helperErr)
		return 1
	}
	cmd, err := fdexec.Start(ctx, helper, leaseDirectory, env, append([]string{agent}, args...)...)
	if err != nil {
		reportStepError(cliLanguage(c), "cli.step.prepare_agent", err)
		return 1
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	foreground := configureAgentProcess(cmd, int(os.Stdin.Fd()))
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		cliError(c, err)
		return 1
	}
	if foreground {
		defer restoreForeground(int(os.Stdin.Fd()))
	}
	registerCtx, registerCancel := context.WithTimeout(context.Background(), 2*time.Second)
	var registered terminationEnvelope
	registerErr := c.RPC.CallWithKey(registerCtx, "RegisterAgentProcess", "agent-process:"+lease.SessionID+":"+strconv.Itoa(cmd.Process.Pid), map[string]any{"session_id": lease.SessionID, "token": lease.Token, "agent_pid": cmd.Process.Pid}, &registered)
	registerCancel()
	if registerErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		reportStepError(cliLanguage(c), "cli.step.register_agent", registerErr)
		return 1
	}
	terminator.adopt(cmd)
	terminator.request(registered.Terminate)
	go func() { done <- cmd.Wait() }()
	var runErr error
	select {
	case runErr = <-done:
	case sig := <-signals:
		forwardAgentSignal(cmd, sig)
		runErr = <-done
	}
	if runErr == nil {
		return 0
	}
	if code, ok := childExitCode(runErr); ok {
		return code
	}
	cliError(c, runErr)
	return 1
}

func configureAgentProcess(cmd *exec.Cmd, ttyFD int) bool {
	foreground := tui.IsTerminal(ttyFD)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Foreground: foreground, Ctty: ttyFD}
	return foreground
}

func forwardAgentSignal(cmd *exec.Cmd, sig os.Signal) {
	if cmd.Process == nil {
		return
	}
	unixSignal, ok := sig.(syscall.Signal)
	if !ok || syscall.Kill(-cmd.Process.Pid, unixSignal) != nil {
		_ = cmd.Process.Signal(sig)
	}
}

func restoreForeground(ttyFD int) {
	// TIOCSPGRP は background process group に SIGTTOU を送り、wx 自身を停止させ得る。
	// signal.Ignore は Reset 後も残るため使わず、Notify/Stop で ioctl 中だけ受信し、channel は読まない。
	sigttou := make(chan os.Signal, 1)
	signal.Notify(sigttou, syscall.SIGTTOU)
	_ = unix.IoctlSetPointerInt(ttyFD, unix.TIOCSPGRP, syscall.Getpgrp())
	signal.Stop(sigttou)
}

func openLeaseDirectory(cfg config.Config, lease daemon.Lease) (*os.File, error) {
	root, err := config.ExpandHome(cfg.WorktreeRoot())
	if err != nil {
		return nil, err
	}
	if lease.RootPath != "" {
		// daemon は root reload 後も旧 root の slot を寿命まで貸し出す。所有 root を現行設定で
		// 決め打つと、その貸出は起動前に ownership root 外として拒否される。応答が root 世代を
		// 示したときはそれを起点にし、実体の正しさは従来どおり RootIdentity の照合で確かめる。
		// commentlint:allow-long -- 現行設定ではなく貸出応答の root を採る理由を保守時に確認できるようにする
		root = filepath.Clean(lease.RootPath)
	}
	if !domain.IsWithin(root, lease.Path) && lease.RootIdentity == "" {
		// 旧 test/in-process RPC handler は daemon の durable inode identity を持たない。
		// この互換経路も symlink 成分を拒否し、Darwin の /tmp alias を canonicalize 後に root descriptor 経由で開く。
		canonical, err := domain.Canonicalize(lease.Path)
		if err != nil {
			return nil, err
		}
		volumeRoot := filepath.VolumeName(string(canonical)) + string(filepath.Separator)
		directory, _, err := domain.OpenOwnedDirectory(volumeRoot, string(canonical))
		if err != nil {
			return nil, err
		}
		return directory, nil
	}
	directory, identity, err := domain.OpenOwnedDirectory(root, lease.Path)
	if err != nil {
		return nil, err
	}
	if lease.RootIdentity != "" && identity != lease.RootIdentity {
		_ = directory.Close()
		return nil, i18n.NewError("cli.lease_root_identity", map[string]any{"Expected": lease.RootIdentity, "Actual": identity})
	}
	return directory, nil
}

// envDirectRoot と envDirectOwnerPID は wx -n が直接起動する agent にだけ渡す。
// envDirectRoot は git worktree add を wx new へ書き換える境界（起動元 worktree の toplevel、repository 外の multi-repository workspace では起動ディレクトリ）で、
// envDirectOwnerPID はその貸出の返却契機になる wx 自身の PID である。
const (
	envDirectRoot     = "WX_DIRECT_ROOT"
	envDirectOwnerPID = "WX_DIRECT_OWNER_PID"
)

var wxChildEnvironmentKeys = map[string]struct{}{
	"WX_SESSION_ID":         {},
	"WX_SESSION_TOKEN":      {},
	"WX_DAEMON_SOCKET":      {},
	"WX_WORKSPACE_ROOT":     {},
	"WX_SOURCE_WORKSPACE":   {},
	"WX_READINESS_TIMEOUT":  {},
	"WX_SOURCE_CWD":         {},
	"WX_RECOVERY_DISCARDED": {},
	"WX_FORK_SOURCE_ID":     {},
	envDirectRoot:           {},
	envDirectOwnerPID:       {},
}

func childEnvironment(base, overrides []string) []string {
	// 容量は子 process へ渡す環境の契約ではなく、長さの算術をここで維持する理由はない。
	env := make([]string, 0)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, internal := wxChildEnvironmentKeys[key]; internal {
				continue
			}
		}
		env = append(env, entry)
	}
	return append(env, overrides...)
}
