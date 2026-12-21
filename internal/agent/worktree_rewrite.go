package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// preToolUsePayload は pre-tool-use payload のうち判定に使う部分だけを持つ。
// tool_input は未知フィールドを落とさずに書き戻すため、生の JSON のまま保持する。
// HookInput は比較可能である必要があるため（hook_fuzz_test.go の `!=`）、map を足さず型を分ける。
type preToolUsePayload struct {
	CWD       string                     `json:"cwd"`
	ToolInput map[string]json.RawMessage `json:"tool_input"`
}

// preToolUseHookSpecificOutput は Claude Code と Codex が共通で解釈する PreToolUse の応答である。
// updatedInput は文字列の command を持たないと Codex がエラーにするため、deny では省略する。
type preToolUseHookSpecificOutput struct {
	HookEventName            string                     `json:"hookEventName"`
	PermissionDecision       string                     `json:"permissionDecision"`
	PermissionDecisionReason string                     `json:"permissionDecisionReason"`
	AdditionalContext        string                     `json:"additionalContext,omitempty"`
	UpdatedInput             map[string]json.RawMessage `json:"updatedInput,omitempty"`
}

type preToolUseHookOutput struct {
	HookSpecificOutput         preToolUseHookSpecificOutput `json:"hookSpecificOutput"`
	SystemMessage              string                       `json:"systemMessage,omitempty"`
	denyAttachOnReadinessError bool
	// leased は書き換え後の command が貸出先として参照するパスで、ブランチ attach の判定に渡す。
	leased policyDirectories
}

const (
	rewriteSystemMessage = "wx rewrote git worktree add as wx new --link."
	denySystemMessage    = "wx blocked git worktree add; use wx new."
	rewriteReason        = "wx leases prepared worktrees, so git worktree add is replaced with wx new."
)

// rewriteContext は書き換えを受けた agent が次に何をすべきかを伝える。
const rewriteContext = `wx replaced git worktree add with wx new --link, which leases a workspace that wx prepares, tracks and returns.
- The path in the original command works as is: it is a symlink to the leased workspace, whose real path wx new prints.
- The workspace is detached, and a branch named with -b or -B was not created. Commit on the detached HEAD and publish with "git push origin HEAD:refs/heads/<name>".
- No need to run git worktree remove or wx release: when this session ends, wx saves the work, returns the lease and removes the symlink.
- wx new can take a while when no prepared slot is standing by.`

// deny の理由は、拒否された形を agent が理由の文だけで特定できるよう、形ごとに分ける。
const (
	denyReasonWrapped           = "git worktree add runs inside another shell, a wrapper command, a command substitution, an array or a heredoc, where wx cannot replace it."
	denyReasonOtherRepository   = "--git-dir, --work-tree, --namespace or a GIT_* style variable points git at a repository wx cannot verify."
	denyReasonDirectory         = "git -C does not name a repository inside this workspace, and wx leases only repositories of this workspace here."
	denyReasonExpandedDirectory = "The git -C value uses a variable or command substitution, so wx cannot tell which repository it names."
	denyReasonWorkingDirectory  = "wx cannot confirm that git worktree add runs in a repository of this workspace: the current directory, or an earlier cd, pushd, eval, source or function in the same call, leads elsewhere or cannot be resolved."
	denyReasonOrphan            = "--orphan starts a branch without a commit, while wx new leases a detached workspace at a commit."
	denyReasonUnsupported       = "wx cannot rewrite this form of git worktree add without guessing what it means."
)

// newCommandGuidance は wx new を直接実行する案内で、複数の理由が共有する。
const newCommandGuidance = "run `wx new --link <path> --start-point <rev>` in the repository; <path> becomes a symlink to the detached workspace that wx leases."

// denyGuidance は deny の理由ごとに、agent が次に実行できる形を案内する。
var denyGuidance = map[string]string{
	denyReasonWrapped:           "Run git worktree add directly as its own command, or " + newCommandGuidance,
	denyReasonOtherRepository:   "Drop the option or variable, cd into the repository, and " + newCommandGuidance,
	denyReasonDirectory:         "For a repository of this workspace, cd into its directory here and " + newCommandGuidance,
	denyReasonExpandedDirectory: "Write the git -C directory literally, or cd into it in a separate tool call and " + newCommandGuidance,
	denyReasonWorkingDirectory:  "Write the directory literally with git -C or cd, or cd into the repository in a separate tool call and " + newCommandGuidance,
	denyReasonOrphan:            "Instead, " + newCommandGuidance,
	denyReasonUnsupported:       "Instead, " + newCommandGuidance,
}

type worktreeAddDecision int

const (
	worktreeAddIgnore worktreeAddDecision = iota
	worktreeAddRewrite
	worktreeAddDeny
)

// worktreeAddVerdict の command と leased は書き換えのときだけ入る。
type worktreeAddVerdict struct {
	decision worktreeAddDecision
	command  string
	reason   string
	leased   policyDirectories
}

func ignoreWorktreeAdd() worktreeAddVerdict {
	return worktreeAddVerdict{decision: worktreeAddIgnore}
}

func denyWorktreeAdd(reason string) worktreeAddVerdict {
	return worktreeAddVerdict{decision: worktreeAddDeny, reason: reason}
}

// worktreeAddHookOutput は pre-tool-use payload を読み、git worktree add を wx new へ写す。
// 候補を同定できない入力は fail-open で通し、候補を 1 つでも見つけた後は fail-closed で deny に倒す。
// hook は迂回できる UX であって強制境界ではないため、誤った deny の代償のほうが素通しより大きい。
// 第 2 戻り値が false のときは何も出力せず、従来どおり readiness 待ちだけで抜ける。
// commentlint:allow-long -- fail-open と fail-closed を切り替える根拠を残す
func worktreeAddHookOutput(payload []byte, workspaceRoot string) (preToolUseHookOutput, bool) {
	// 全ツール呼び出しで走るため、関係しない payload は JSON を解く前に落とす。
	if !strings.Contains(string(payload), "worktree") {
		return preToolUseHookOutput{}, false
	}
	var decoded preToolUsePayload
	if json.Unmarshal(payload, &decoded) != nil {
		return preToolUseHookOutput{}, false
	}
	raw, exists := decoded.ToolInput["command"]
	if !exists {
		return preToolUseHookOutput{}, false
	}
	var command string
	if json.Unmarshal(raw, &command) != nil {
		return preToolUseHookOutput{}, false
	}
	if !commandRunsInWorkspace(decoded.CWD, workspaceRoot) {
		return preToolUseHookOutput{}, false
	}
	verdict := classifyWorktreeAddCommand(command, worktreeAddLocation{cwd: decoded.CWD, root: workspaceRoot})
	switch verdict.decision {
	case worktreeAddRewrite:
		return preToolUseHookOutput{
			HookSpecificOutput: preToolUseHookSpecificOutput{
				HookEventName:            "PreToolUse",
				PermissionDecision:       "allow",
				PermissionDecisionReason: rewriteReason,
				AdditionalContext:        rewriteContext,
				UpdatedInput:             updatedCommandInput(decoded.ToolInput, verdict.command),
			},
			SystemMessage: rewriteSystemMessage,
			leased:        verdict.leased,
		}, true
	case worktreeAddDeny:
		return denyPreToolUse(verdict.reason+" "+denyGuidance[verdict.reason], denySystemMessage), true
	case worktreeAddIgnore:
		return preToolUseHookOutput{}, false
	}
	return preToolUseHookOutput{}, false
}

func updatedCommandInput(input map[string]json.RawMessage, command string) map[string]json.RawMessage {
	encoded, _ := json.Marshal(command)
	updated := maps.Clone(input)
	updated["command"] = encoded
	return updated
}

// writeUnmanagedPreToolUseDecision は wx 外の session の判定を 1 つだけ stdout へ書く。
// pre-tool-use の stdout は JSON として解釈されるため、判定が無いときは何も書かない。
// directRoot は wx -n の直接起動でだけ渡る書き換えの境界で、git worktree add の書き換えを優先する。
func writeUnmanagedPreToolUseDecision(ctx context.Context, payload []byte, directRoot string) {
	if directRoot != "" {
		if output, ok := preToolUseDecision(ctx, payload, directRoot, false); ok {
			writePreToolUseOutput(output)
			return
		}
	}
	if output, ok := unmanagedSubagentIsolationHookOutput(ctx, payload, configuredWorktreeMode); ok {
		writePreToolUseOutput(output)
	}
}

// writePreToolUseOutput は判定済みの 1 つの JSON を stdout へ書く。
func writePreToolUseOutput(output preToolUseHookOutput) {
	encoded, err := json.Marshal(output)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(os.Stdout, string(encoded))
}

// preToolUseDecision は git worktree add の書き換えを優先し、判定を 1 つだけ選ぶ。
// ここでの SubAgent の isolation とブランチ attach の判定は管理下 session（WX_SESSION_ID あり）に限る。
// wx 外の session の isolation は writeUnmanagedPreToolUseDecision が保存済み方針を引いて判定する。
// 書き換えは allow で返り連結の残りも判定を通らないため、管理下では書き換え後の command をブランチ attach の判定に通す。
// commentlint:allow-long -- 書き換え後にも attach の判定を通す理由を残す
func preToolUseDecision(ctx context.Context, payload []byte, workspaceRoot string, managed bool) (preToolUseHookOutput, bool) {
	if len(payload) == 0 {
		return preToolUseHookOutput{}, false
	}
	if output, ok := worktreeAddHookOutput(payload, workspaceRoot); ok || !managed {
		if ok && managed && output.HookSpecificOutput.UpdatedInput != nil {
			rewritten := rewrittenPayload(payload, output.HookSpecificOutput.UpdatedInput)
			// 貸出先がまだ存在しないため、書き換え後の連結では attach の拒否だけを判定する。
			if denied, deny := branchAttachHookOutput(ctx, rewritten, "", output.leased); deny {
				return denied, true
			}
		}
		return output, ok
	}
	if output, ok := subagentIsolationHookOutput(payload); ok {
		return output, true
	}
	return branchAttachHookOutput(ctx, payload, workspaceRoot, policyDirectories{})
}

// rewrittenPayload は payload の tool_input を書き換え後の入力へ差し替える。組み立てに失敗すれば元の payload を返す。
func rewrittenPayload(payload []byte, updated map[string]json.RawMessage) []byte {
	var decoded map[string]json.RawMessage
	if json.Unmarshal(payload, &decoded) != nil {
		return payload
	}
	toolInput, err := json.Marshal(updated)
	if err != nil {
		return payload
	}
	decoded["tool_input"] = toolInput
	rebuilt, err := json.Marshal(decoded)
	if err != nil {
		return payload
	}
	return rebuilt
}

// commandRunsInWorkspace は cwd がこの session へ貸し出した workspace の配下かを判定する。
// 別の session の workspace で走る呼び出しを書き換えないための判定で、配下の入れ子 clone は区別しない。
// どの repository への git worktree add かはコマンド文字列からは決まらないためである。
func commandRunsInWorkspace(cwd, workspaceRoot string) bool {
	// cwd を載せない agent があるため、cwd が無いことだけを理由に判定を諦めない。
	if cwd == "" {
		return true
	}
	if workspaceRoot == "" {
		return false
	}
	root := filepath.Clean(workspaceRoot)
	target := filepath.Clean(cwd)
	return target == root || strings.HasPrefix(target, root+string(filepath.Separator))
}

// classifyWorktreeAddCommand は Bash の command 文字列を静的に読み、3 通りの判定を返す。
// 候補を同定できなければ通し、1 つでも見つけたら command 全体を読んで書き換えるか拒否する。
func classifyWorktreeAddCommand(command string, location worktreeAddLocation) worktreeAddVerdict {
	segments, wellFormed := lexShellCommand(command)
	found := false
	for _, segment := range segments {
		if _, ok := gitWorktreeAddArguments(segment[reservedPrefix(segment):]); ok {
			found = true
			break
		}
	}
	switch {
	case !found && nestedWorktreeAdd(segments):
		// 包まれた形は wx new へ写せず、通すと wx が管理しない worktree が作られる。変数や heredoc を経由する形は塞がない。
		return denyWorktreeAdd(denyReasonWrapped)
	case !found:
		return ignoreWorktreeAdd()
	case !wellFormed:
		return denyWorktreeAdd(denyReasonUnsupported)
	}
	return rewriteWorktreeAdds(command, location)
}

// worktreeAddDroppableFlags は wx new へ写すときに落としてよい git worktree add のフラグである。
// 未知の `-*` は deny に倒し、将来の git が足したフラグを黙って落とさない。
var worktreeAddDroppableFlags = map[string]bool{
	"-f": true, "--force": true, "-d": true, "--detach": true, "--checkout": true, "--no-checkout": true,
	"-q": true, "--quiet": true, "--track": true, "--no-track": true, "--guess-remote": true, "--no-guess-remote": true,
	"--relative-paths": true, "--no-relative-paths": true,
}

// worktreeAddArguments は git worktree add のパスと起点の語である。起点の省略時は startPoint.source が空になる。
type worktreeAddArguments struct {
	path, startPoint shellWord
	help             bool
}

// parseWorktreeAddArguments は `add` 以降の引数を読む。issue が空でなければ deny の理由である。
// -b と -B はブランチ名ごと読み飛ばす。ブランチを作らないことは rewriteContext が agent に伝える。
// 引用されていない展開が空や複数語になると git 側では位置引数がずれるが、書かれた位置どおりに読む。
func parseWorktreeAddArguments(arguments []shellWord) (parsed worktreeAddArguments, issue string) {
	var positional []shellWord
	positionalOnly := false
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		value := argument.value
		name, _, _ := strings.Cut(value, "=")
		switch {
		case positionalOnly || !strings.HasPrefix(value, "-") || value == "-":
			positional = append(positional, argument)
		case value == "-b" || value == "-B":
			index++
		case strings.HasPrefix(value, "-b") || strings.HasPrefix(value, "-B"):
		case argument.expanded:
			return worktreeAddArguments{}, denyReasonUnsupported
		case value == "--":
			positionalOnly = true
		case value == "-h" || value == "--help":
			// usage は git 自身に出させる。worktree は作られない。
			return worktreeAddArguments{help: true}, ""
		case name == "--orphan":
			return worktreeAddArguments{}, denyReasonOrphan
		case !worktreeAddDroppableFlags[name]:
			return worktreeAddArguments{}, denyReasonUnsupported
		}
	}
	switch len(positional) {
	case 1:
		return worktreeAddArguments{path: positional[0]}, ""
	case 2:
		return worktreeAddArguments{path: positional[0], startPoint: positional[1]}, ""
	default:
		return worktreeAddArguments{}, denyReasonUnsupported
	}
}

// gitRepositoryOptions は git 自身に別リポジトリを見せる大域オプションである。
// -C だけは worktreeAddCandidate.directories へ取り出し、workspace 内の repository を指すかを別に判定する。
var gitRepositoryOptions = map[string]bool{
	"--git-dir": true, "--work-tree": true, "--namespace": true,
}

// gitGlobalOptionsWithValue は次の語を値として取る大域オプションである。
var gitGlobalOptionsWithValue = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true, "--exec-path": true,
}

// worktreeAddCandidate は git worktree add と同定した segment の中身である。
// assignments は先頭の環境変数の指定、arguments は `add` 以降の引数、directories は git -C の値で、issue は候補ではあるが書き換えられない理由である。
type worktreeAddCandidate struct {
	assignments, arguments, directories []shellWord
	issue                               string
}

// repositoryVariable は、git の参照先か wx new 自身の動作を差し替える環境変数かを返す。
func repositoryVariable(name string) bool {
	switch name {
	case "HOME", "PATH", "PWD", "CDPATH":
		return true
	default:
		return strings.HasPrefix(name, "GIT_") || strings.HasPrefix(name, "WX_")
	}
}

// gitWorktreeAddArguments は segment が git worktree add かを判定し、`add` 以降の引数を返す。
// argv[0] が git であることを必ず条件にするので、`echo "git worktree add"` や grep は通過する。
// issue が空でなければ呼び出し側が deny に使う。
func gitWorktreeAddArguments(segment []shellWord) (candidate worktreeAddCandidate, ok bool) {
	index := 0
	issue := ""
	// 先頭の `NAME=value` は環境変数の指定で、git の参照先を差し替え得る。
	for index < len(segment) && isAssignmentWord(segment[index].value) {
		if name, _, _ := strings.Cut(segment[index].value, "="); repositoryVariable(name) {
			issue = denyReasonOtherRepository
		}
		index++
	}
	assignments := segment[:index]
	if index >= len(segment) || filepath.Base(segment[index].value) != "git" {
		return worktreeAddCandidate{}, false
	}
	index++
	var directories []shellWord
	for index < len(segment) && strings.HasPrefix(segment[index].value, "-") {
		name := segment[index].value
		if name == "-C" && index+1 < len(segment) {
			directories = append(directories, segment[index+1])
			index += 2
			continue
		}
		if position := strings.Index(name, "="); position > 0 {
			name = name[:position]
		} else if gitGlobalOptionsWithValue[name] {
			index++
		}
		if issue == "" {
			issue = denyReasonUnsupported
			if gitRepositoryOptions[name] {
				issue = denyReasonOtherRepository
			}
		}
		index++
	}
	if index+1 >= len(segment) || segment[index].value != "worktree" || segment[index+1].value != "add" {
		return worktreeAddCandidate{}, false
	}
	return worktreeAddCandidate{assignments: assignments, arguments: segment[index+2:], directories: directories, issue: issue}, true
}

func isAssignmentWord(word string) bool {
	index := strings.Index(word, "=")
	if index <= 0 {
		return false
	}
	for _, char := range []byte(word[:index]) {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '_':
		default:
			return false
		}
	}
	return true
}

var nestedShellNames = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true}

// commandWrappers は、後ろの引数を別のコマンドとして実行するコマンドである。
// grep や git commit のように引数を文字列として扱うコマンドは、誤って拒否しないよう含めない。
var commandWrappers = map[string]bool{
	"builtin": true, "caffeinate": true, "command": true, "env": true, "exec": true, "nice": true, "nohup": true,
	"setsid": true, "stdbuf": true, "sudo": true, "time": true, "timeout": true, "xargs": true,
}

// nestedWorktreeAdd は、別の shell やコマンドに包まれて実行される git worktree add があるかを返す。
func nestedWorktreeAdd(segments [][]shellWord) bool {
	return slices.ContainsFunc(segments, func(segment []shellWord) bool {
		segment = segment[reservedPrefix(segment):]
		if _, ok := gitWorktreeAddArguments(segment); ok {
			return true
		}
		for len(segment) > 0 && isAssignmentWord(segment[0].value) {
			segment = segment[1:]
		}
		return wrappedWorktreeAdd(segment)
	})
}

// wrappedWorktreeAdd は、包むコマンドで始まる segment の中を調べる。
// 最初に見つけた shell か eval の結果で決めるのは、入れ子を何度も読み直さないためである。
func wrappedWorktreeAdd(segment []shellWord) bool {
	for index, word := range segment {
		name := filepath.Base(word.value)
		switch {
		case name == "eval":
			var script strings.Builder
			for _, argument := range segment[index+1:] {
				script.WriteString(argument.value + " ")
			}
			inner, _ := lexShellCommand(script.String())
			return nestedWorktreeAdd(inner)
		case nestedShellNames[name]:
			return shellScriptAddsWorktree(segment[index+1:])
		case index == 0 && !commandWrappers[name]:
			return false
		case name == "git":
			if _, ok := gitWorktreeAddArguments(segment[index:]); ok {
				return true
			}
		}
	}
	return false
}

// shellScriptAddsWorktree は shell の引数のうち、`-c` や `-lc` に続くスクリプトを調べる。
func shellScriptAddsWorktree(arguments []shellWord) bool {
	for index := 0; index+1 < len(arguments); index++ {
		option := arguments[index].value
		if !strings.HasPrefix(option, "-") || strings.HasPrefix(option, "--") || !strings.HasSuffix(option, "c") {
			continue
		}
		if inner, _ := lexShellCommand(arguments[index+1].value); nestedWorktreeAdd(inner) {
			return true
		}
	}
	return false
}

// shellWord は 1 つの語と、その語が受ける shell の解釈を持つ。
// expanded は変数展開・コマンド置換を含むこと、quoted は引用か `\` を含むことを表す。
// globbed は引用されていない `*` `?` `[` を含むこと、tilde は引用されていない `~` で始まることを表す。
// 後ろの 3 つは git -C の値を resolvePolicyDirectory で解決するときにだけ使う。
// commentlint:allow-long -- 各フラグの意味と、使う場面を残す
type shellWord struct {
	value                            string
	expanded, quoted, globbed, tilde bool
	// source は command に書かれた原文で、lexPolicyCommand の語から作ったときだけ入る。
	source string
	// relocatable が偽の語は、cd の後で展開すると値が変わり得る。source と同じときだけ意味を持つ。
	relocatable bool
}

// shellSeparators は segment を切る shell の演算子とリダイレクトである。
const shellSeparators = ";&|\n\r()<>"

// lexShellCommand は command を shell の演算子で segment へ分け、各 segment を語へ分解する。
// 引用が閉じない場合も途中までの語を返して ok=false とし、候補を見つけた側が deny に倒せるようにする。
// 厳密な shell の解釈ではなく、単一の simple command かどうかを見分けるのに足りる近似である。
// 最初の `<<` で読むのをやめ、heredoc の本文を語彙解析へ入れない。
// 終端語を同定しないのは、引用形・`<<-`・複数 heredoc・未終端を取り違えると
// 本文の範囲が伸び縮みし、近似の穴が増えるためである。候補が減る方向にしか効かないので、
// 本文の後ろに書いた `git worktree add` は素通しになる（`<<<` も本文とみなす）。
// commentlint:allow-long -- 終端語を見ない選択と、その代償である素通しを残す
func lexShellCommand(command string) (segments [][]shellWord, ok bool) {
	var segment []shellWord
	var word strings.Builder
	var quote byte
	started, escaped := false, false
	var current shellWord
	wellFormed := true
	flushWord := func() {
		if started {
			current.value = word.String()
			segment = append(segment, current)
			word.Reset()
			started, current = false, shellWord{}
		}
	}
	flushSegment := func() {
		flushWord()
		if len(segment) > 0 {
			segments = append(segments, segment)
			segment = nil
		}
	}
scan:
	for index := 0; index < len(command); index++ {
		char := command[index]
		switch {
		case escaped:
			word.WriteByte(char)
			escaped, started = false, true
		case quote != 0:
			switch {
			case char == quote:
				quote = 0
				started = true
			case quote == '"' && char == '\\':
				escaped = true
			case quote == '"' && (char == '$' || char == '`'):
				current.expanded, started = true, true
				word.WriteByte(char)
			default:
				word.WriteByte(char)
				started = true
			}
		case char == '\\':
			escaped, started, current.quoted = true, true, true
		case char == '\'' || char == '"':
			quote, started, current.quoted = char, true, true
		case char == ' ' || char == '\t':
			flushWord()
		case char == '<' && index+1 < len(command) && command[index+1] == '<':
			break scan
		case strings.IndexByte(shellSeparators, char) >= 0:
			flushSegment()
		case char == '$' || char == '`':
			current.expanded, started = true, true
			word.WriteByte(char)
		default:
			current.globbed = current.globbed || char == '*' || char == '?' || char == '['
			current.tilde = current.tilde || (char == '~' && !started)
			word.WriteByte(char)
			started = true
		}
	}
	if quote != 0 || escaped {
		wellFormed = false
	}
	flushSegment()
	return segments, wellFormed
}
