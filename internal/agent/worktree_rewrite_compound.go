package agent

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// shellReservedWords は後ろに別のコマンドが続く予約語で、git worktree add の前に現れ得る。
var shellReservedWords = map[string]bool{
	"if": true, "then": true, "elif": true, "else": true, "while": true, "until": true, "do": true,
	"{": true, "!": true, "time": true, "fi": true, "done": true, "esac": true, "}": true,
}

// reservedPrefix は segment の先頭に並ぶ予約語の数を返す。
func reservedPrefix(segment []shellWord) int {
	index := 0
	for index < len(segment) && !segment[index].quoted && shellReservedWords[segment[index].value] {
		index++
	}
	return index
}

// worktreeAddText は引数の中に書かれた git worktree add らしい文字列を拾う。
var worktreeAddText = regexp.MustCompile(`worktree\s+add\b`)

// directorySet は、ある時点でコマンドが走り得るディレクトリの集合である。
// unknown は、静的に決められない場所で走る場合があることを表す。
type directorySet struct {
	paths   []string
	unknown bool
}

func (s directorySet) union(other directorySet) directorySet {
	out := directorySet{paths: slices.Clone(s.paths), unknown: s.unknown || other.unknown}
	for _, path := range other.paths {
		if !slices.Contains(out.paths, path) {
			out.paths = append(out.paths, path)
		}
	}
	return out
}

// worktreeAddFrame は 1 つの shell（最上位かサブシェル）の読みかけの状態である。
type worktreeAddFrame struct {
	directories directorySet
	// skipped は `&&` の連鎖が途中で切れた場合のディレクトリで、連鎖が終わると directories に加える。
	skipped directorySet
	// listStart は `;`・改行・`&` で始まる今の並びに入る前のディレクトリで、`&` の左側の cd を取り消すために使う。
	listStart directorySet
	words     []policyToken
	before    string
	// control・loops・cases は開いている制御構文の数で、loopEdits は最も外の繰り返しに入った時点の書き換えの数である。
	control, loops, cases, loopEdits int
	// array は配列の要素を読んでいること、process は閉じた後に外のコマンドの続きへ戻るプロセス置換であることを表す。
	array, process bool
}

type worktreeAddEdit struct {
	start, end int
	text       string
}

// worktreeAddWalker は command を先頭から読み、git worktree add ごとに実行先を確かめて置き換える。
type worktreeAddWalker struct {
	command  string
	location worktreeAddLocation
	frame    worktreeAddFrame
	stack    []worktreeAddFrame
	edits    []worktreeAddEdit
	leased   policyDirectories
	reason   string
	// lost は関数定義があり、どこで呼ばれるか分からない本文が続くことを表す。
	lost bool
	// redirected は export などが git の参照先を差し替えたことを表す。
	redirected bool
	// nestedShell と heredoc は、heredoc の本文が別の shell で実行され得るかの判定に使う。
	nestedShell, heredoc bool
	candidates           int
}

// rewriteWorktreeAdds は command の中の git worktree add を、すべてその場で wx new へ置き換える。
// allow で返す command に git worktree add が残らないよう、1 つでも置き換えられなければ全体を拒否する。
func rewriteWorktreeAdds(command string, location worktreeAddLocation) worktreeAddVerdict {
	tokens, ok := lexPolicyCommand(command)
	if !ok {
		return denyWorktreeAdd(denyReasonUnsupported)
	}
	walker := &worktreeAddWalker{command: command, location: location}
	walker.frame.directories = directorySet{paths: []string{location.cwd}}
	walker.frame.listStart = walker.frame.directories
	walker.walk(joinSubstitutions(tokens))
	if walker.reason == "" && walker.nestedShell && walker.heredoc && len(worktreeAddText.FindAllString(command, -1)) > walker.candidates {
		walker.deny(denyReasonWrapped)
	}
	switch {
	case walker.reason != "":
		return denyWorktreeAdd(walker.reason)
	case walker.candidates == 0:
		return denyWorktreeAdd(denyReasonUnsupported)
	case len(walker.edits) == 0:
		return ignoreWorktreeAdd()
	}
	var rewritten strings.Builder
	position := 0
	for _, edit := range walker.edits {
		rewritten.WriteString(command[position:edit.start])
		rewritten.WriteString(edit.text)
		position = edit.end
	}
	rewritten.WriteString(command[position:])
	return worktreeAddVerdict{decision: worktreeAddRewrite, command: rewritten.String(), leased: walker.leased}
}

// joinSubstitutions は、字句解析が別の token に分ける引用なしの `$(...)` を 1 つの語へまとめる。
func joinSubstitutions(tokens []policyToken) []policyToken {
	var out []policyToken
	for index := 0; index < len(tokens); index++ {
		token := tokens[index]
		if token.kind != policyTokenOpen || token.operator != "$(" || len(out) == 0 {
			out = append(out, token)
			continue
		}
		depth, end := 1, index+1
		for ; end < len(tokens); end++ {
			if tokens[end].kind == policyTokenOpen {
				depth++
			} else if tokens[end].kind == policyTokenClose {
				depth--
			}
			if depth == 0 {
				break
			}
		}
		if end == len(tokens) {
			return append(out, tokens[index:]...)
		}
		// 直前の token は必ず `$` で終わる語である。
		word := &out[len(out)-1]
		word.word.substitutions = append(slices.Clone(word.word.substitutions), joinSubstitutions(tokens[index+1:end]))
		word.end = tokens[end].end
		if end+1 < len(tokens) && tokens[end+1].kind == policyTokenWord && tokens[end+1].start == word.end {
			end++
			word.word.value += tokens[end].word.value
			word.word.quoted = word.word.quoted || tokens[end].word.quoted
			word.word.globbed = word.word.globbed || tokens[end].word.globbed
			word.word.substitutions = append(word.word.substitutions, tokens[end].word.substitutions...)
			word.end = tokens[end].end
		}
		index = end
	}
	return out
}

func (w *worktreeAddWalker) deny(reason string) {
	if w.reason == "" {
		w.reason = reason
	}
}

func (w *worktreeAddWalker) walk(tokens []policyToken) {
	redirectTarget := false
	for index, token := range tokens {
		switch token.kind {
		case policyTokenWord:
			for _, body := range token.word.substitutions {
				if substitutionAddsWorktree(body) {
					w.deny(denyReasonWrapped)
				}
			}
			if redirectTarget {
				redirectTarget = false
				continue
			}
			w.frame.words = append(w.frame.words, token)
		case policyTokenRedirect:
			redirectTarget = true
			w.heredoc = w.heredoc || strings.HasPrefix(token.operator, "<<")
		case policyTokenOpen:
			w.open(index+1 < len(tokens) && tokens[index+1].kind == policyTokenClose, redirectTarget, token)
			redirectTarget = false
		case policyTokenClose:
			w.close()
		case policyTokenSeparator:
			w.finish(token.operator)
		case policyTokenPipe:
			w.finish("|")
		case policyTokenBackground:
			w.finish("&")
		}
	}
	w.finish("")
	if len(w.stack) > 0 {
		w.deny(denyReasonUnsupported)
	}
}

func (w *worktreeAddWalker) open(empty, process bool, token policyToken) {
	array := false
	if !process {
		if words := w.frame.words; len(words) > 0 {
			last := words[len(words)-1]
			array = last.end == token.start && strings.HasSuffix(last.word.value, "=")
			w.lost = w.lost || (empty && !array)
		}
		w.finish("(")
	}
	directories := w.frame.directories
	w.stack = append(w.stack, w.frame)
	w.frame = worktreeAddFrame{directories: directories, listStart: directories, array: array, process: process}
}

func (w *worktreeAddWalker) close() {
	w.finish(";")
	if w.frame.cases > 0 {
		// case のパターンを閉じる括弧で、サブシェルの終わりではない。
		return
	}
	if len(w.stack) == 0 {
		w.deny(denyReasonUnsupported)
		return
	}
	process := w.frame.process
	w.frame = w.stack[len(w.stack)-1]
	w.stack = w.stack[:len(w.stack)-1]
	if !process {
		w.frame.before = ")"
	}
}

// finish は区切り after の手前までのコマンドを読み、後続が走り得るディレクトリを更新する。
func (w *worktreeAddWalker) finish(after string) {
	frame := &w.frame
	tokens := frame.words
	frame.words = nil
	if len(tokens) > 0 {
		w.simpleCommand(tokens, frame.before, after)
	} else if after == "\n" && (frame.before == "&&" || frame.before == "||" || frame.before == "|") {
		// 演算子の直後の改行は同じ連結を続ける。
		return
	}
	switch after {
	case "(":
		return
	case "&&", "|":
	case "&":
		frame.directories, frame.skipped = frame.listStart, directorySet{}
	default:
		frame.directories, frame.skipped = frame.directories.union(frame.skipped), directorySet{}
	}
	if after == ";" || after == "\n" || after == "&" {
		frame.listStart = frame.directories
	}
	frame.before = after
}

func (w *worktreeAddWalker) simpleCommand(tokens []policyToken, before, after string) {
	words := make([]shellWord, 0, len(tokens))
	for _, token := range tokens {
		words = append(words, w.shellWord(token))
	}
	if w.frame.array {
		if addsWorktree(words) {
			w.deny(denyReasonWrapped)
		}
		return
	}
	for _, word := range words[:reservedPrefix(words)] {
		w.reserved(word.value)
	}
	first := reservedPrefix(words)
	words, tokens = words[first:], tokens[first:]
	if len(words) == 0 {
		return
	}
	if !words[0].quoted {
		// これらの後ろはコマンドではなく、変数名や値やパターンの並びである。
		switch words[0].value {
		case "for", "select", "case":
			w.reserved(words[0].value)
			return
		case "function":
			w.lost = true
			if addsWorktree(words) {
				w.deny(denyReasonWrapped)
			}
			return
		}
	}
	if candidate, ok := gitWorktreeAddArguments(words); ok {
		w.candidates++
		w.rewrite(candidate, tokens)
		return
	}
	if wrapsWorktreeAdd(words) {
		w.deny(denyReasonWrapped)
	}
	w.nestedShell = w.nestedShell || slices.ContainsFunc(words, func(word shellWord) bool { return nestedShellNames[filepath.Base(word.value)] })
	w.follow(words, before, after)
}

// reserved は制御構文の開閉を数える。
func (w *worktreeAddWalker) reserved(word string) {
	frame := &w.frame
	switch word {
	case "for", "select", "while", "until":
		if frame.loops == 0 {
			frame.loopEdits = len(w.edits)
		}
		frame.loops++
		frame.control++
	case "if", "{":
		frame.control++
	case "case":
		frame.cases++
		frame.control++
	case "done":
		frame.loops--
		frame.control--
	case "esac":
		frame.cases--
		frame.control--
	case "fi", "}":
		frame.control--
	}
}

// follow は git worktree add 以外のコマンドを読み、後続の実行先や参照先を変えるものだけを追う。
func (w *worktreeAddWalker) follow(words []shellWord, before, after string) {
	index := 0
	for index < len(words) && isAssignmentWord(words[index].value) {
		index++
	}
	exports := index == len(words)
	if !exports {
		switch words[index].value {
		case "export", "declare", "typeset":
			exports = true
		}
	}
	if exports {
		for _, word := range words {
			if name, _, assigned := strings.Cut(word.value, "="); assigned && strings.HasPrefix(name, "GIT_") {
				w.redirected = true
			}
		}
		return
	}
	for index < len(words)-1 && (words[index].value == "command" || words[index].value == "builtin") {
		index++
		for index < len(words)-1 && (words[index].value == "-p" || words[index].value == "--") {
			index++
		}
	}
	switch words[index].value {
	case "cd":
		w.changeDirectory(words[index+1:], before, after)
	case "eval", "source", ".", "pushd", "popd":
		w.frame.directories = directorySet{unknown: true}
	}
}

// changeDirectory は cd の行き先を、cd が走らない場合や失敗した場合の実行先と合わせて記録する。
func (w *worktreeAddWalker) changeDirectory(args []shellWord, before, after string) {
	frame := &w.frame
	for len(args) > 1 && (args[0].value == "--" || args[0].value == "-P" || args[0].value == "-L") {
		args = args[1:]
	}
	previous := frame.directories
	next := directorySet{unknown: true}
	if len(args) == 1 && !strings.HasPrefix(args[0].value, "-") {
		next = w.resolve(args[0], previous)
	}
	switch {
	case before == "||":
		// 前の cd が失敗した場合にだけ走ることがあり、相対パスの起点が決まらない。
		next = next.union(previous)
		next.unknown = next.unknown || !filepath.IsAbs(args[0].value)
	case before == "|" || after == "|" || frame.control > 0:
		// パイプの中の cd が後続に効くかは shell により、制御構文の中の cd は走るとは限らない。
		next = next.union(previous)
	case before == "&&":
		frame.skipped = frame.skipped.union(previous)
	}
	frame.directories = next
	if frame.loops > 0 && len(w.edits) > frame.loopEdits && !w.runsInRepository(next) {
		// 次の繰り返しでは、読み終えた git worktree add がこの行き先で走る。
		w.deny(denyReasonWorkingDirectory)
	}
}

func (w *worktreeAddWalker) resolve(target shellWord, bases directorySet) directorySet {
	out := directorySet{unknown: bases.unknown && !filepath.IsAbs(target.value)}
	paths := bases.paths
	if len(paths) == 0 {
		paths = []string{""}
	}
	for _, base := range paths {
		resolved := ""
		if base != "" || filepath.IsAbs(target.value) || target.tilde {
			resolved = w.leased.resolve(target.policyWord(), base)
		}
		if resolved == "" {
			out.unknown = true
			continue
		}
		out = out.union(directorySet{paths: []string{resolved}})
	}
	return out
}

// runsInRepository は、走り得るディレクトリがすべて workspace 内のリポジトリか、貸出先にあるかを返す。
// 実在を確かめられない cwd は、hook が commandRunsInWorkspace で workspace の配下と判定済みなので受け付ける。
func (w *worktreeAddWalker) runsInRepository(directories directorySet) bool {
	if directories.unknown {
		return false
	}
	return !slices.ContainsFunc(directories.paths, func(path string) bool {
		if isLeasedDirectory(path) {
			return false
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || path == "" {
			return path != w.location.cwd
		}
		return !w.location.containsRepository(resolved)
	})
}

// executionDirectory は git worktree add を実行するディレクトリを返す。
// relocated は git -C のために cd が必要なこと、空の directory は 1 か所に決まらないことを表す。
func (w *worktreeAddWalker) executionDirectory(options []shellWord) (directory string, relocated bool, issue string) {
	current := w.frame.directories
	if len(options) == 0 {
		if w.lost || !w.runsInRepository(current) {
			return "", false, denyReasonWorkingDirectory
		}
		if len(current.paths) == 1 {
			directory = current.paths[0]
		}
		return directory, false, ""
	}
	if len(options) > 1 {
		return "", false, denyReasonUnsupported
	}
	bases := slices.Clone(current.paths)
	if current.unknown || w.lost {
		bases = append(bases, "")
	}
	for _, base := range bases {
		if isLeasedDirectory(base) {
			base = ""
		}
		resolved, issue := worktreeAddLocation{cwd: base, root: w.location.root}.repositoryDirectory(options[0])
		if issue != "" {
			return "", false, issue
		}
		if directory != "" && directory != resolved {
			return "", false, denyReasonWorkingDirectory
		}
		directory = resolved
		if physical, err := filepath.EvalSymlinks(base); err != nil || physical != resolved {
			relocated = true
		}
	}
	return directory, relocated, ""
}

// rewrite は git worktree add 1 つの範囲だけを wx new へ置き換える編集を加える。
// パスと起点は原文のまま渡し、展開を shell に任せる。
func (w *worktreeAddWalker) rewrite(candidate worktreeAddCandidate, tokens []policyToken) {
	if w.redirected {
		w.deny(denyReasonOtherRepository)
	}
	if candidate.issue != "" {
		w.deny(candidate.issue)
		return
	}
	arguments, issue := parseWorktreeAddArguments(candidate.arguments)
	if arguments.help {
		return
	}
	if issue != "" {
		w.deny(issue)
		return
	}
	directory, relocated, issue := w.executionDirectory(candidate.directories)
	if issue != "" {
		w.deny(issue)
		return
	}
	var environment strings.Builder
	for _, assignment := range candidate.assignments {
		environment.WriteString(assignment.source + " ")
	}
	path, startPoint := arguments.path.source, arguments.startPoint.source
	if startPoint == "" {
		startPoint = "HEAD"
	}
	setup := ""
	if relocated && !(arguments.path.relocatable && (arguments.startPoint.source == "" || arguments.startPoint.relocatable)) {
		// `$PWD` やコマンド置換、ワイルドカードは cd の前に展開しないと、元のコマンドと違う値になる。
		setup = "set -- " + path + " " + startPoint + "; "
		path, startPoint = `"$1"`, `"$2"`
	}
	text := environment.String() + "wx new --link " + path + " --start-point " + startPoint
	if relocated {
		// サブシェルにするのは、cd を後続のコマンドと次のツール呼び出しへ持ち越させないためである。
		text = "(" + setup + "cd " + shellSingleQuote(directory) + " && " + text + ")"
	}
	// 語の間に書かれたリダイレクトは、置き換えた後ろへ残す。
	for index := 1; index < len(tokens); index++ {
		between := strings.ReplaceAll(w.command[tokens[index-1].end:tokens[index].start], "\\\n", " ")
		if between = strings.TrimSpace(between); between != "" {
			text += " " + between
		}
	}
	w.edits = append(w.edits, worktreeAddEdit{start: tokens[0].start, end: tokens[len(tokens)-1].end, text: text})
	w.leased.add(arguments.path.policyWord(), directory)
}

func (w *worktreeAddWalker) shellWord(token policyToken) shellWord {
	word := policyShellWord(token.word)
	word.source = w.command[token.start:token.end]
	word.relocatable = len(token.word.substitutions) == 0 && !word.globbed && !(word.expanded && strings.Contains(word.value, "PWD")) && !strings.HasPrefix(word.value, "~+") && !strings.HasPrefix(word.value, "~-")
	return word
}

// wrapsWorktreeAdd は、別のコマンドの引数に git worktree add が渡されているかを返す。
func wrapsWorktreeAdd(words []shellWord) bool {
	switch filepath.Base(words[0].value) {
	case "echo", "printf":
		return false
	}
	if addsWorktree(words) {
		return true
	}
	executes := slices.ContainsFunc(words, func(word shellWord) bool {
		name := filepath.Base(word.value)
		return nestedShellNames[name] || name == "eval" || name == "xargs"
	})
	return executes && slices.ContainsFunc(words, func(word shellWord) bool { return worktreeAddText.MatchString(word.value) })
}

func addsWorktree(words []shellWord) bool {
	for index := 0; index+1 < len(words); index++ {
		if words[index].value == "worktree" && words[index+1].value == "add" {
			return true
		}
	}
	return false
}

// substitutionAddsWorktree は置換の本文に git worktree add があるかを、入れ子の置換まで調べる。
func substitutionAddsWorktree(tokens []policyToken) bool {
	var words []shellWord
	for _, token := range tokens {
		if token.kind != policyTokenWord {
			if len(words) > 0 && wrapsWorktreeAdd(words) {
				return true
			}
			words = nil
			continue
		}
		if slices.ContainsFunc(token.word.substitutions, substitutionAddsWorktree) {
			return true
		}
		words = append(words, policyShellWord(token.word))
	}
	return len(words) > 0 && wrapsWorktreeAdd(words)
}

func policyShellWord(word commandWord) shellWord {
	return shellWord{value: word.value, expanded: word.expanded, quoted: word.quoted, globbed: word.globbed, tilde: word.tilde}
}

func (w shellWord) policyWord() commandWord {
	return commandWord{value: w.value, expanded: w.expanded, quoted: w.quoted, globbed: w.globbed, tilde: w.tilde}
}
