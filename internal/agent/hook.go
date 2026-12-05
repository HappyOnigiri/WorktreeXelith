package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/HappyOnigiri/WorktreeX/internal/rpc"
)

type HookInput struct {
	SessionID      string `json:"session_id"`
	Source         string `json:"source"`
	CWD            string `json:"cwd"`
	TranscriptPath string `json:"transcript_path"`
}

// newHookClient は hook の接続待機と RPC 読み書きの予算を分けて設定する。
// 固定値を呼び出し側から観測できる形にし、再起動中の retry 予算を誤って失わない。
func newHookClient(socket string) rpc.Client {
	return rpc.Client{Socket: socket, Timeout: 3 * time.Second, ConnectRetry: 2 * time.Second}
}

func RunHook(ctx context.Context, event string, input io.Reader) error {
	wxID := os.Getenv("WX_SESSION_ID")
	token := os.Getenv("WX_SESSION_TOKEN")
	socket := os.Getenv("WX_DAEMON_SOCKET")
	if wxID == "" && token == "" {
		// wx 外の起動（wx -n の直接起動を含む）には session が無く、daemon へ接続する相手もいない。
		// 判定だけをその場で出し、判定できない入力は素通しさせる。
		if event == "pre-tool-use" {
			writeUnmanagedPreToolUseDecision(ctx, readHookPayload(input), os.Getenv("WX_DIRECT_ROOT"))
		}
		return nil
	}
	if wxID == "" || token == "" || socket == "" {
		return errors.New("incomplete wx hook environment")
	}
	recoveryDiscarded, err := modeFlag("WX_RECOVERY_DISCARDED")
	if err != nil {
		return err
	}
	var payload HookInput
	var toolPayload []byte
	var toolDecision preToolUseHookOutput
	var toolDecided bool
	switch event {
	case "session-start", "session-end":
		payload, err = decodeHookPayload(input)
		if err != nil {
			return err
		}
	case "pre-tool-use":
		// stdin は daemon への問い合わせより先に読み切る。読まずに待つと、command が大きいときに
		// agent 側の write が pipe buffer で止まり、双方が待ち合って deadlock する。
		toolPayload = readHookPayload(input)
		// deny は daemon を必要としないので readiness を確かめずに出す。
		// daemon に届かず hook が失敗で終わると agent は操作を通すため、その場合にも deny を失わないようにする。
		toolDecision, toolDecided = preToolUseDecision(ctx, toolPayload, os.Getenv("WX_WORKSPACE_ROOT"), true)
		if toolDecided && toolDecision.HookSpecificOutput.PermissionDecision == "deny" {
			writePreToolUseOutput(toolDecision)
			return nil
		}
	}
	// hook の失敗は agent 操作を止めるため、binary 置換後の再起動中も接続を再試行する。
	// 空の DB では最短 22ms だが、launchd の遅延、migration、復旧 job、root descriptor を考慮して予算は 2 秒とする。
	client := newHookClient(socket)
	switch event {
	case "session-start":
		if payload.SessionID == "" {
			return errors.New("hook payload does not contain session_id")
		}
		replacesAgentSessionID := codexForkParent(payload.TranscriptPath, payload.SessionID)
		var response struct {
			PreviousWorktree string `json:"previous_worktree"`
		}
		// Codex は compact 後にも同じ session_id で SessionStart を送り、source だけが変わる。
		// payload 全体に対する冪等キーなので source と fork の置換元もキーに含める。
		idempotencyKey := "bind:" + wxID + ":" + payload.SessionID + ":" + payload.Source
		if replacesAgentSessionID != "" {
			idempotencyKey += ":" + replacesAgentSessionID
		}
		if payload.Source == "resume" {
			// 同じ会話に戻るたびに紐付けを見直し、この呼び出し内の通信再試行だけ結果を再利用する。
			idempotencyKey = "bind-resume:" + rand.Text()
		}
		params := map[string]any{"session_id": wxID, "token": token, "agent_session_id": payload.SessionID, "source": payload.Source}
		if replacesAgentSessionID != "" {
			params["replaces_agent_session_id"] = replacesAgentSessionID
		}
		forkSource := os.Getenv("WX_FORK_SOURCE_ID")
		if forkSource != "" {
			params["fork_source_id"] = forkSource
			idempotencyKey += ":fork:" + forkSource
		}
		if err := client.CallWithKey(ctx, "BindAgentSession", idempotencyKey, params, &response); err != nil {
			return err
		}
		if !isInitialSessionStart(payload.Source) && !(payload.Source == "fork" && forkSource != "") {
			return nil
		}
		writeWorkspaceNotice()
		if response.PreviousWorktree != "" && payload.Source == "resume" {
			previous := strings.NewReplacer("\n", " ", "\r", " ").Replace(response.PreviousWorktree)
			cwd := strings.NewReplacer("\n", " ", "\r", " ").Replace(payload.CWD)
			_, _ = fmt.Fprintf(os.Stdout, "wx notice: the previous wx lease used %s. The workspace is now %s. Do not use the old path.\n", previous, cwd)
		}
		if recoveryDiscarded {
			writeRecoveryDiscardedNotice()
		}
		return nil
	case "user-prompt-submit":
		budget, err := readinessBudget(userPromptReadinessBudget)
		if err != nil {
			return err
		}
		notice, pending, err := waitReady(ctx, client, wxID, token, budget)
		if err != nil {
			return err
		}
		if pending {
			// 期限切れを失敗で返すと agent は案内を受け取らずにプロンプトを処理する。
			// exit 0 の stdout は context に入るので、待機をエージェント自身のコマンドへ引き継がせる。
			_, _ = fmt.Fprintln(os.Stdout, userPromptPendingNotice)
			return nil
		}
		if notice != "" {
			_, _ = fmt.Fprintln(os.Stdout, notice)
		}
		return nil
	case "pre-tool-use":
		// hook は 30 秒で cancel され、cancel は操作を止めない。待たずに判定し、準備中は deny で止める。
		if isWaitReadyInvocation(toolPayload) {
			return nil
		}
		var progress struct {
			State string `json:"state"`
		}
		if err := client.Call(ctx, "LeaseProgress", map[string]any{"session_id": wxID, "token": token}, &progress); err != nil {
			// hook がエラーで終わると、書き換え前の attach が実行され得る。
			if toolDecision.denyAttachOnReadinessError {
				writePreToolUseOutput(denyPreToolUse(branchAttachReason, branchAttachSystemMessage))
				return nil
			}
			return err
		}
		if !fullyReady(progress.State) {
			writePreToolUseOutput(denyPreToolUse(fmt.Sprintf(preparingDenyReason, progress.State), preparingDenySystemMessage))
			return nil
		}
		// 書き換えは readiness の後に出す。書き換え先の wx new は準備の終わった workspace からしか貸し出せない。
		if toolDecided {
			writePreToolUseOutput(toolDecision)
		}
		return nil
	case "session-end":
		if payload.SessionID == "" {
			return errors.New("hook payload does not contain session_id")
		}
		releaseCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		// 会話を切り替えたときと終了したときで、同じ ID の通知が届く。
		return client.CallWithKey(releaseCtx, "Release", "release-hook:"+rand.Text(), map[string]any{
			"session_id": wxID, "token": token, "reason": "session-end-hook", "agent_session_id": payload.SessionID,
		}, nil)
	default:
		return fmt.Errorf("unknown hook event %q", event)
	}
}

const workspaceNotice = "wx workspace notice:\n" +
	"- This is a wx-managed detached worktree. Its HEAD, index, and tracked files are isolated from the source checkout. Keep HEAD detached; to publish, run `git branch <name> HEAD` and push.\n" +
	"- Paths materialized by wx link rules are symlinks to the source workspace. Changes through them affect the source immediately and are not included in wx snapshots.\n"

func isInitialSessionStart(source string) bool {
	return source == "startup" || source == "resume"
}

func writeWorkspaceNotice() {
	_, _ = fmt.Fprint(os.Stdout, workspaceNotice)
}

const maxCodexTranscriptRead = 1 << 20

type codexTranscriptMetaEnvelope struct {
	Type    string `json:"type"`
	Payload struct {
		ID           string `json:"id"`
		SessionID    string `json:"session_id"`
		ForkedFromID string `json:"forked_from_id"`
	} `json:"payload"`
}

// codexForkParent は transcript の session metadata が hook payload と一致する直接 fork の親を返す。
// transcript は agent から渡される外部入力なので、先頭の 1MiB だけを読み、検証できない場合は通常 bind に戻す。
func codexForkParent(transcriptPath, sessionID string) string {
	if transcriptPath == "" || sessionID == "" {
		return ""
	}
	file, err := os.Open(transcriptPath)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(io.LimitReader(file, maxCodexTranscriptRead))
	scanner.Buffer(make([]byte, 4096), maxCodexTranscriptRead)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var envelope codexTranscriptMetaEnvelope
		if json.Unmarshal([]byte(line), &envelope) != nil || envelope.Type != "session_meta" {
			return ""
		}
		metadataID := envelope.Payload.ID
		if metadataID == "" {
			metadataID = envelope.Payload.SessionID
		} else if envelope.Payload.SessionID != "" && envelope.Payload.SessionID != metadataID {
			return ""
		}
		if metadataID != sessionID || envelope.Payload.ForkedFromID == "" || envelope.Payload.ForkedFromID == sessionID {
			return ""
		}
		return envelope.Payload.ForkedFromID
	}
	return ""
}

// decodeHookPayload は lifecycle hook の標準入力を読む。
// agent が渡す payload は信頼できない外部入力なので、読み取りを 1MiB で打ち切り、空白のみの入力は空の HookInput として扱う。
func decodeHookPayload(input io.Reader) (HookInput, error) {
	data, err := io.ReadAll(io.LimitReader(input, 1<<20))
	if err != nil {
		return HookInput{}, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return HookInput{}, nil
	}
	var payload HookInput
	if err := json.Unmarshal(data, &payload); err != nil {
		return HookInput{}, fmt.Errorf("decode hook payload: %w", err)
	}
	return payload, nil
}

// readHookPayload は pre-tool-use hook の標準入力を読む。
// 判定に使えない入力（読み取り失敗・空）は nil を返し、readiness の判定だけを行う形に倒す。
func readHookPayload(input io.Reader) []byte {
	data, err := io.ReadAll(io.LimitReader(input, 1<<20))
	if err != nil {
		return nil
	}
	return data
}

func modeFlag(name string) (bool, error) {
	value := os.Getenv(name)
	switch value {
	case "":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("invalid %s hook mode flag", name)
	}
}

func writeRecoveryDiscardedNotice() {
	_, _ = fmt.Fprintln(os.Stdout, "wx recovery notice: this conversation is running from the current base branch; prior uncommitted local workspace state was not restored.")
}
