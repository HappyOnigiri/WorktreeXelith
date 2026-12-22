# セッションと復元

1. **貸出** — `wx claude`は起動場所のworkspace rootのworktree方針を先に解決し、worktreeを使う場合だけ`ensureDaemon`でdaemonの生存を確認して`ResolveAndLease`を呼ぶ。
   会話IDを指定した再開だけは方針の解決より先に会話を解決する（「再開」参照）。
   launchdでのkickstartは接続自体に失敗したときだけ行う。応答が遅いだけの生きたdaemonを再起動しないためである。
   daemonはcwdからworkspaceを解決し、要求OIDと準備条件が完全一致するREADY slotを優先する。
   一致候補がなく `workspace_defaults.reuse_standby`（または workspace 個別値）が有効なら更新適合なHot StandbyをUPDATEジョブへ予約し、無ければPREPAREジョブでCold Startする。
   更新適格の判定と不適格候補のSTALE化・補充は[daemonの補充と回収](daemon-maintenance.md)にある。

   完全一致しなかった候補は、UPDATE予約・STALE化・cold startへの後退のいずれでも理由をdaemon logへ残す（`internal/daemon/lease_mismatch.go`）。
   理由は比較したその場で組み立てる。予約後は`slot_repositories`が更新後の値へ入れ替わり、差を後から復元できないためである。
   この診断はUPDATEやcold startへ落ちた後だけ動かし、完全一致した貸出にはinclude内容のhashとGit起動を持ち込まない。

   cwdがwx管理外のlinked worktreeのとき、貸出はrepositoryのmain worktreeへ解決されるのでcwd側のHEADは反映されない。
   HEADが食い違う場合はclientが貸出の前に、main worktreeのHEADで借りてよいかをYes既定で確認する。
   確認を出せない起動（`--json`、端末が無い起動）はnoticeをstderrへ出して従来どおり続ける。
   fullscreenのagentが起動すると標準出力のnoticeは流れてしまうため、端末があるときは起動**前**の確認にする。
   wxが作ったslotは貸出とsnapshotでHEADが動くのが前提なので、この確認の対象にしない。

   branchを指定しない貸出では、明示された設定を最優先し、未設定ならGitの既定branchの参照とローカルの候補を順に検証して起点を決める。
   根拠が一つも成立しない場合は自動で選ばず、remoteの既定参照を設定するかbranchを明示するよう診断して停止する。
   設定を引くscopeは常にrepositoryのmain worktree（単一repository workspaceのroot）で、cwdがlinked worktreeでも同じ設定が当たる。
   解決した既定branchはworkspaceごとの所属（`workspace_repositories`・`session_repositories`）に保存する。
   `repositories`は複数workspaceが共有するため、そこへ書くと同じrepositoryを含む別workspaceの登録が先のworkspaceの起点を奪う。

2. **起動** — clientはleaseのpathをdescriptorとして開き、`internal/fdexec`経由でエージェントをそのdescriptorのディレクトリで起動する。
   子プロセスにはセッションID・token・daemon socketが渡り、以降のhookはこれらを持つ場合だけ動く。
   起動位置は`leasePath`が決めるslot側の起点（単一repositoryならslot内のworktree、それ以外はworkspace root）で、sourceのサブディレクトリから起動しても同じ位置になる。
   呼び出し時のcwdは`WX_SOURCE_CWD`にだけ入るので、同じ相対位置で実行したいコマンドは自分でcdする。
   multi-repository workspace の Codex 起動だけは、source workspace の明示的な `trusted` 設定を確認できた場合に限り、source と ephemeral lease root の trust をプロセス限定の `-c` override で継承する。
   設定を読めない、判定できない、または利用者が `--profile` / `-c` で trust に関わりうる指定をした場合は trust override を追加せず、Codex 本来の確認へ戻す。
   `--profile` で指定した Profile V2 がモデル・推論強度だけを設定する場合は trust を継承し、他の設定を含む場合や読めない場合は継承しない。
   slot の path は設定ファイルへ書き込まない。
   Codex は trust 継承の成否に関係なく、既定で共有 daemon を使わずに起動する。
   `agent.codex_no_daemon: false` を指定した workspace では Codex 自身の daemon 利用方針に戻す。

3. **準備完了のゲート** — 準備が終わっていないworktreeでエージェントが動き出さない仕組みは2通りある。
   `repository_defaults.readiness.mode: early`では、hookが使える通常起動はGit登録と起動用ファイルの配置までを待って起動する。
   以降は全準備の完了までエージェントの操作を止める。
   Claude Codeはhookを30秒で打ち切り、打ち切りやエラー終了では操作を止めないため、hookの中で全準備を待ち切ることはできない。
   そこで待機はエージェント自身が実行する`wx wait-ready`へ移し、上限をBashツールの既定タイムアウトに収める。
   `user-prompt-submit`はhookの上限に収まる範囲だけ待ち、終わらなければ成功で終えて`wx wait-ready`の実行を案内する。
   `pre-tool-use`は待たずにslotの状態を見て、準備中なら`wx wait-ready`以外のツール呼び出しをdenyする。
   安全性はこのdenyで担保し、エージェントが案内を無視しても準備中のworktreeでツールは動かない。
   CodexのPreToolUseが全ツールで発火するかは確認できておらず、発火しないツールでは準備中のゲートが案内頼みになる。
   待った先で準備が失敗していても、エージェントは既にそのworktreeで作業しているため止めない。
   slotは隔離せず貸出のまま`LEASED`へ進め、失敗は`slots.failure_code`・`failure_detail_path`・`failure_phase`に残す。
   これは終了時の返却を`DRAINING`へ通し、作業をsnapshotへ届けるためである。
   返却が準備の失敗より先に着くとslotは`PREPARING`のままsessionだけ`RELEASING`になるので、失敗の記録はこの状態のownerも受ける。
   弾くと隔離へ倒れて返却済みの作業がsnapshotに届かない。準備完了の遷移が同じsession状態を見て`LEASED`ではなく`DRAINING`を選ぶ。
   失敗した事実は準備完了を観測した最初の`user-prompt-submit`または`wx wait-ready`のstdoutで1回だけエージェントへ伝え、消費済みは`sessions.prepare_notice_delivered_at`に残して再起動後の再送を防ぐ。
   稼働中の不完全さは`wx slots`のSTATE列と`--json`の`prepare_failure_*`、`wx doctor --probe`のfindingから読める。
   readinessのtimeoutとdaemon応答不能はこの扱いに含めない。準備がまだ書き込みを続けている可能性があり、貸出中のworktreeを書き換えないという不変条件に触れるためである。
   `repository_defaults.readiness.mode: full`またはhookが無い起動（`internal/hookconfig`が判定する）は、clientが起動前に全準備を待つ。
   modeとtimeoutは `workspaces.<root>.repository_defaults.readiness.*` または `workspaces.<root>.repositories.<relative>.readiness.*` で上書きできる。
   clientはrepositoryのmain pathを知らないため、daemonが貸出応答へ合成済みの実効値を載せる。
   RPC handlerの期限上限もこの実効値から要求ごとに解く。
   起動時の値で固めると、timeoutを増やす設定の再読込の後も旧上限が残り、広告した予算より先にhandlerが打ち切られる。
   合成はslot内のいずれかが`full`なら`full`、timeoutは最長を採る。`full`要求の早期起動は約束を破るが、`early`要求を待たせるのは遅いだけで、最短のtimeoutでは最も遅いrepositoryが必ず失敗するためである。
   checkout hookやprepare commandが起動用の設定・指示を生成・更新する運用では、先行配置がその生成物を含められないため`full`を使う。
   完全一致したwarm slotは両方式とも即時起動する。

   repository 個別設定に検査済み・辞退済みの記録がない対話起動は、貸出前に初回検査を行うか確認する。
   検査を選ぶと既存の READY standby を残したまま今回だけ cold start し、設定が early でも Full Ready まで待って貸出中の slot を読み取り検査する。
   結果は agent・shell・command の起動や path の出力より先に表示し、問題の有無にかかわらず通常の agent session へ渡す確認用プロンプトをメモリ上で生成する。
   利用者が結果を確認して続行を選ぶまで要求された処理を始めない。
   引数なしの agent 起動では、生成したプロンプトを初回入力としてセットアップを開始する選択肢も出す。
   プロンプトを一時ファイルへ保存して終了する選択肢は全経路で表示し、選ばれた場合だけ保存先と別sessionへの入力方法をstdoutへ出して貸出を返す。
   Full Ready 自体が失敗した場合は続行を選べない。
   起動した agent は貸出 worktree で build・test を行う。
   source main checkoutのtracked file・HEAD・indexは変更しないが、初回セットアップに必要な`.worktreelink`・`.worktreeinclude`・repository local excludeは、質問せず自動設定して再検査する。
   未追跡pathは共有を既定にして`.worktreelink`へ置き、main checkoutとの共有で競合・破損・意図しない状態伝播が起きるものだけ`.worktreeinclude`でslotごとに複製する。
   検査済みと今後の確認を辞退した時刻は repository 個別設定へ残す。一時スキップ、非対話起動、resume、`wx new --json` は無表示・無記録で従来の貸出へ進む。

   起動時に準備を待った場合、client は総括行へ実際に使った readiness（`ready` / `early` / `full`）を表示する。
   設定が`early`でも hook が未整備なら`full`へ後退するため、その理由と`wx setup`の案内を stderr へ表示する。
   `readiness.progress`が無効な場合や stderr が端末でない場合も、この案内だけは残す。
   再開、`wx shell` / `wx run` / `wx new`、`readiness.mode: full`による全準備待ちは意図した経路なので、hook の案内は出さない。
   daemon log には貸出時の実効 mode と、client が呼んだ`early` / `full`待機を記録する。
   fallback理由は client が hook の可否を判定するため client 側だけで表示し、旧 daemon との RPC 互換性を保つため要求パラメータへ追加しない。

   貸出付きのUPDATEは、全repositoryのcheckoutと配置、workspace rootの配置の同期を終えた時点でEarly Readyを公開する。
   checkout直後に出すと、変更された`CLAUDE.local.md`などのincludeが未配置のまま起動するためである。
   prepare commandの再実行・CoW・最終の検証はその後に走り、エージェントのツール呼び出しはFull Readyまで`pre-tool-use`が止めるので作業と重ならない。
   resume・restoreは全準備を待ち、UPDATE経路を使わない。
   起動前の待機中もheartbeat・終了要求・失敗時のReleaseを維持する。

   hookの登録は`wx setup`が行い、`internal/hookconfig`が判定と書き込みを同じ受理条件で持つ。
   受理条件は`<絶対パス> hook <event>`ちょうどの形なので、agent設定側に条件分岐ラッパーを挟んでも受理されない。
   `WX_SESSION_ID`の有無による素通りはwx側（`internal/agent/hook.go`）で判定するため、ラッパーはそもそも不要である。

   `pre-tool-use` hookは準備中のツール呼び出しを止めるほか、agentが実行しようとした`git worktree add`をツール入力の書き換えで`wx new --link <元のパス> --start-point <元の起点>`へ写す。
   素のworktreeはslotの準備も保存も返却も受けられないためで、安全に写せない形は写し方を案内して拒否する。
   判定はコマンド文字列の静的な解析だけで行い、候補を同定できない入力は通す。
   `nohup`・`env`・`xargs`・`eval`・`sh -c`などに包まれた形は、包むコマンドの先頭と中の`git worktree add`を同定できれば単独でも拒否する。
   写せないまま通すと、wxが管理しないworktreeが作られるためである。
   `git -C`だけは、値がworkspace内のrepositoryを指すかをファイルシステムで確かめ、そのディレクトリで`wx new`を実行する形へ写す。
   multi-repository workspaceの`repo=`セレクタへ写さないのは、slot内のディレクトリ名がsource側のrepository名と一致する保証がないためである。
   また`git -C`が作るのはそのrepository単独のworktreeで、repository内で実行した`wx new`も単独のrepositoryを貸し出すので意味が揃う。
   置き換えるのは`git worktree add`の範囲だけで、前後のコマンドとパス・起点の字句は原文のまま残す。
   元のパスが貸出先へのsymlinkになるので、後続のコマンドと別のツール呼び出しは元のパスを使い続けられる。
   起点は`wx new`が実行時に解決するため、変数やリビジョン式でも受け付ける。
   `--branch`へ写さないのは、remote追跡ブランチを指定しても古いローカルブランチが起点になり得るためである。
   `-b`のブランチは作らず、detachedのままであることとpushの方法をagentに伝える。
   前にある`cd`は追い、走り得るディレクトリのすべてがworkspace内のrepositoryに決まる場合だけ受け付ける。

   管理下のsessionでは、同じhookが`Agent(isolation="worktree")`を拒否し、wx管理外のworktreeがlink ruleの適用を受けずに残るのを防ぐ。
   `Agent(isolation="worktree")`はwxの外で起動したsessionでも、cwdのworkspaceの保存済み方針が`hot`か`cold`なら拒否する。
   wxの外のsessionは終了してもleaseを返さないため、案内には`wx new --json`のidを控えて`wx release`で返す手順を含める。
   `off` / `ask`ではwx newを使う前提が無いので素通しする。
   管理下のsessionでは、linked worktreeへブランチをattachする`checkout`・`switch`・`symbolic-ref`も原則として拒否し、slotをdetachedのまま保つ。
   このセッションに貸し出したworkspace内で、既存のローカルブランチを指定した`checkout`や`switch`の後に、同じ実行先でHEADのコミットだけを調べる`&&`連結が続く場合は、ブランチ先端へdetachedで切り替える。
   後続の調査はそのコミットを参照し、切り替えが失敗すれば`&&`で止まる。
   attachの判定はcdとサブシェルを追って各git呼び出しの実行先を決め、対象のgit呼び出しを含むのに実行先や引数を静的に決められない場合は見逃しを避けて拒否する。
   判定は1回のhookで1つだけ出し、`git worktree add`の書き換えを優先する。
   ただし書き換えはallowで返り、連結の残りもそのまま走るので、管理下のsessionでは書き換え後のcommandをattachの判定に通し、拒否ならそちらを出す。
   貸出先はまだ存在しないので、書き換えた`git worktree add`のパスをlinked worktreeとみなして判定する。
   拒否はdaemonを必要としないので準備完了を待たずに出し、書き換えだけを準備完了の後に出す。daemonに届かずhookが失敗で終わると、agentは操作を通してしまうためである。

   この書き換えは`wx -n`（`--no-worktree`）の直接起動でも効く。
   直接起動にはsessionが無いので、wxは書き換えの境界（起動元worktreeのtoplevel）と所有プロセスを環境変数で子へ渡し、hookはdaemonへ接続せず判定だけをその場で出す。
   有効にするのは`-n`を明示し、かつその workspace の保存済み方針が`hot`か`cold`のときに限る。`off` / `ask`では書き換え先の`wx new`自体がdaemonに拒否されるため、書き換えずに素通しする。
   境界にpolicy root（main worktree）ではなくcwd側のtoplevelを使うのは、linked worktreeやwxのslotで`-n`起動したときに前方一致が外れ、書き換えが無言で止まるのを避けるためである。
   保存済み方針が`off`で`-n`を付けていない起動は、従来どおり素通しする。

   `wx hook session-start`はエージェント側のネイティブなセッションIDをwxのセッションへ結び付ける。
   Claude Code の`/clear`や会話の再開では、同じwxセッションの紐付けを`SessionStart`が示すIDへ移す。
   別のwxセッションに紐付いているIDは使えず、会話の切り替えでは別のセッションが復元用に予約したIDも使えない。
   Codexのrewind / forkは、transcript metadataの`forked_from_id`とhook payloadの新IDを照合できた場合だけ旧IDから新IDへmappingを移管する。
   ACTIVEなroot sessionへCodexの別IDから`startup`または置換元を検証できない`fork`が届いた場合は、`btw`などが作る補助threadとして成功扱いにし、主threadのmappingを変更しない。
   RESTORING中に届いたIDは`pending_agent_session_id`として保持し、復元成功後に親から新しいセッションへ移譲する。

4. **返却** — `wx hook session-end`が`Release`を呼ぶ。
   hook payloadのネイティブなセッションIDが現在の紐付けと一致するときだけ返却へ進む。
   この照合により、Codexの補助threadやClaude Codeの`/clear`で紐付けを移した旧IDの終了通知は貸出に影響しない。
   ただしsession-end hookはエージェント本体より先に走ることがあるため、clientまたはエージェントのプロセスが生きている間は返却しない。
   前面clientの終了通知か、daemonのorphan reconcileが「もう書き手がいない」ことを確認してから先へ進む。

   `wx new --link`のsymlinkは貸出と寿命を揃え、返却時にdaemonが消す。
   返却後のslotは再開で再び貸し出されることがあり、残したsymlinkは他のsessionの作業場所を指し得るためである。
   後始末は返却の確定後、snapshotのジョブを積む前に行う。親のworktreeの中に作られたsymlinkを、親のsnapshotへ入れないためである。
   確定の直後にdaemonが止まると再起動後のジョブが先に走り得るので、snapshotの側でも配下のsymlinkが消えたことを確かめ、消せない間は待つ。
   失敗しても返却は進め、記録を残して周期処理が再試行する。削除してよい条件は[所有権証明](ownership.md)にある。
   作成はclientが担うため、準備中に親が終了すると後始末が作成より先に終わり得る。
   clientは作成後に貸出が使用中であることをdaemonへ確認し、返却済みなら自分で消す。

5. **アーカイブ** — SNAPSHOTジョブが2種類のスナップショットを取る。
   リポジトリごとのHEAD・index・worktreeは**ソースリポジトリ側の**保護オブジェクトとrefになる。
   snapshotで新しく現れたLFS objectは、worktree実体とのOID・サイズ検証を通したCoW共有の対象になる（[worktreeのコピーとリンク](worktree-copy.md)）。
   multi-repository workspaceではさらに、workspace root自体のtarをwxのworktree root配下へ書き、`workspace_snapshots`行が指す。
   rootのtarから落とすのはslot内でsymlinkだったpathだけで、実体のある作業はruleの変更にかかわらずtarへ入る。

   refの公開はDB行の永続化の後に行う。逆順だと、reconcileから見て正常なアーカイブが素性不明のrefに見える窓が開く。

   停止中merge/rebase/cherry-pickなどの進行情報はtreeにもindexにも現れないため、worktree専用gitdirの制御ファイルを別のrefで保存する。
   ファイル内容を持つtreeと、復元後のHEADから到達できないcommit（`orig-head`・`onto`・`stopped-sha`など）を親に並べたcommitを1本作り、他のrecovery refと同じ経路で保護・回収する。
   `rebase -i`のedit停止はworking treeがcleanなので、この保存はclean短絡の側でも行う。
   未解消indexを伴う停止では、stage 1/2/3を`stages/<stage>/`へ、`AUTO_MERGE`のtreeを`auto-merge/`へ畳んだ衝突artifactも別のrefで保存する。
   index treeには未解消pathを入れず、復元の全検証が終わった最後にstageを積み直すことで、返却前と同じ解消待ち状態を再現する。

   submoduleは子1件を1本のcommitへ畳んで保存し、公開先だけが親と違う（[worktreeのコピーとリンク](worktree-copy.md)）。
   保存できた子は未保全の記録から外れるため、`unsaved_submodules`に残るのは「wxが保存できない条件」だけになる。
   子の未解消 index は capsule の対象外で、`UNMERGED_INDEX` の未保全理由として slot を自動回収から保護する。

   indexに`skip-worktree`か`assume-unchanged`が付いたpathはsnapshotの対象外で、HEADの内容として記録する（[所有権証明](ownership.md)）。
   hookが個人版の設定や認証情報をslotごとに置き換える運用ではこれらのflagが常時立つため、clean短絡が効かなくなる。
   flag付きpathへの編集は保存されないが、両flagは「このファイルのローカル差分を見ない」という宣言なので、その責任は立てた側にある。

   sparse範囲外に現れた実体は、このflag方針の例外としてsnapshotに含める。
   範囲外のtracked pathは実体を持たないので編集しようがなく、保存されるのは範囲外に新しく作られたものだけで、flag付きpathの扱いとは競合しない。
   resumeはsparse条件を保ったまま戻すので、範囲外でもHEADと差の無いpathは実体を持たないままになる。

6. **再開** — `wx resume`、`claude --resume`、`codex resume`、`codex exec resume`は client が会話を解決し、daemon に状態を問い合わせる。
   使用中の会話は `ForkLease` で起動し、返却・保存中の会話は保存を待って復元する。
   一覧からの選択や `--continue` / `--last` も同じ判定に合流する。

   `ForkLease` は予約時に会話 ID と使用状態を照合し、登録済み workspace の起点から新しい slot を準備する。
   元の会話との関係は agent が持つ履歴に限り、wx では分岐先を独立した貸出として保存する。
   初回の `SessionStart` で fork 元の ID を照合に使い、分岐先には新しい native ID を登録する。

   保持期限内の worktree は、最後に使った session の保存内容と一致すれば、新しい session へ再貸出する。
   同じ実体を使うため、Git が無視するファイルや worktree 固有の設定も引き継ぐ。
   保存後の変更を検出した slot は自動回収から外し、理由とパスを daemon log に残す。

   新しい worktree へ復元するときは、リポジトリごとに利用者向け実行枠を取って並列に処理する。
   hook がリポジトリの復元順に依存する workspace は、`resume.parallel_repositories: false` で直列に戻せる。
   全リポジトリと workspace root の復元が済んだ時点で貸し出す。

   会話IDを指定した再開は、worktreeを使うかを起動場所ではなく会話の側で決める。
   記録済みsessionの復元先は当時のworkspaceで起動場所と無関係なので、起動場所の方針は判断材料にならない。
   `-w` / `-n` / `-s`を明示した起動だけはその指定を優先し、この判定へ入らない。
   wx管理外の会話は、会話に記録されたcwdのworkspaceの方針で決める。
   判定を`WorktreePolicy`としてdaemonへ置くのは、畳まれたslotのpathを登録済みのworkspace rootへ読み替えられるのがdaemonだけだからである。
   worktreeを作らない方針のときと、cwdもworkspaceも解決できないときは、worktree無しで会話だけ再開しnoticeで理由と`wx config --workspace <root> worktree cold`を伝える。
   会話の再開自体はcwdに依存しないので、ここで失敗にはしない。
   起動場所の方針で決め続けると、巨大なmulti-repository workspaceのcwdを持つ会話を再開しただけでそこにworktreeを作ることになる。

   wxもagentの履歴も引けないIDは、新しい会話の開始として扱わずworktree無しでagentへ渡す。
   履歴の走査はagentの記録形式に依存し、実在する会話を取りこぼし得るのでwx側で「存在しない」と断定しない。
   実在すれば再開でき、実在しなければagent自身が理由を示して非0で終わる。どちらもworktreeを消費しない。

   当時のworktreeを復元できないときは会話の再開を優先し、新しいworktreeで再開してよいかをYes既定で確認して`--fresh`と同じ経路へ倒す。
   復元不能はdaemonが`recovery=unavailable`を失敗メッセージに載せて伝え、clientはRESTORE系のfailure codeとEXPIRED snapshotの両方をこの確認に集約する。
   確認は`resume.auto_fresh`が真なら省き、端末がなければnoticeを出して再開を続ける。
   やり直しは繰り返さず、新しいworktreeでの失敗はそのまま返す。

   再開でない起動が、Early Readyより前の待機枠の更新に固有の失敗で終わったときは、daemonが`cold_start=retryable`を載せてClient側の作り直しを許す。
   まだ誰にも渡していないworktreeなので失われるものがなく、確認を出さずにCold Startで1度だけ起動し直す。
   隔離したslotには触れず、新しい貸出を取り直すだけである。失敗の可視化は`wx doctor`の隔離検査が担う。

   復元はsubmoduleを親より先に戻す。親のsnapshotは子の移動後HEADをgitlinkとして持つため、後に回すと親の一致検証が必ず不一致になる。
   子の復元失敗は復元全体の失敗として扱い、原因を隔離に残す。中途半端に戻した子を黙って抱えるより、利用者が気づける方を選ぶ。

   再開前の`ResumeStatus`はarchive本文までは検証せず、`integrity`に`not_checked`を返す。
   archive本文の SHA-256 は再貸出の照合時、または復元 worker が新しい worktree に書き込む前に検証する。
   復元 worker は検証済み descriptor をそのまま展開へ渡す。
   破損・置換・読み取り障害は`SNAPSHOT_CORRUPT`で隔離する。
   これは`recovery=unavailable`を伴わないため、`resume.auto_fresh`や非端末でも新しいworktreeへ自動では倒れない。

   ネイティブresumeは遅延バインドや`_unbound` slotを新規生成せず、clientが準備完了を前面で待ってから起動する。

   停止中の操作の制御ファイルは、HEAD・index・worktreeの一致検証をすべて終えた最後に書き戻す。
   先に書くと、その後に走るresume prepareとtree一致検証が操作進行中のリポジトリを相手にすることになる。
   書き戻しの前には対象pathを必ず削除するので、再利用されたslotが前の貸出の進行情報を引き継がない。

   復元後のworktreeはtracked changesを含むため、貸出前の検査はcleanなworking treeを要求しない`ValidateOwnership`を使う。
   READY slotの再利用側は`ValidateReady`で、こちらはtracked cleanまで求める。

   clean baseを作る`post-checkout` hookが`skip-worktree`・`assume-unchanged`を付ける場合があるが、復元先のindex flagは外さず、2本の`read-tree`で消えた分を立て直すだけにする。
   外すとgitがflag付きの実ファイルをtreeの内容で上書きし、hookが置いたslot側の個人設定を失う。
   snapshotがflag付きpathをHEADの内容で記録しているためentryは一致し、flagを保ったままの`read-tree --reset -u`も拒否されない。
   ただし`assume-unchanged`の実ファイルは、flagを保っていても`read-tree --reset -u`がtreeの内容で書き戻す（git側の仕様でwxからは防げない）。

   sparse範囲外の作業だけは、flagを外して実体を書き出す。
   対象はsnapshotのworktree treeがHEADと差を持つpathに限るので、範囲外でも作業の無いpathはflagを保ち実体を持たない。
   書き出せるのはindexがsnapshotのworktree treeを指す間だけなので、2本の`read-tree`の間で行う。

貸出からsnapshot・復元までGit状態が保たれることは、`internal/daemon`の[`TestLeaseArchiveAndRestorePreservesGitState`](../internal/daemon/resume_integration_test.go)が固定している。

## エージェント起動以外への貸出

`wx shell` / `wx run` / `wx new`はagentを起動せずにworktreeを借りる。
貸出の性質は`sessions.lease_kind`で表し、session stateは`STARTING` / `ACTIVE`のままとする。
新しいstateを作ると返却の分岐やorphan判定をはじめ`state IN (...)`を持つ全SQLを一斉に触ることになり、返却が保存経路から外れる危険があるためである。
`agent_kind`にはwx自身を表す値を入れ、`wx slots`の表示と`--resume`の照合に使う。

`wx shell`と`wx run`はagent起動と同じ`internal/cli/client.go`の`launch`を共有するので、`defer Release`やheartbeatといった返却の仕掛けが分岐しない。
実行するプログラムを`RegisterAgentProcess`で`agent_pid`に登録するので、snapshot前の生存確認も同じに効く。
`wx new`だけはプロセスに随伴せず、`client_pid`を持たずheartbeatも張らない。
`wx -n`の中から呼ばれたときだけ、起動元プロセスを`client_pid`ではなく`sessions.lease_owner_pid`へ記録する。
`client_pid`は「終了要求に応答できる随伴client」を意味し、`wx clear --all`の即時返却・`wx release <id>`の拒否・`lease.ttl`掃引の見送りがそれに依存しているためである。
そのため`Store.OrphanCandidates`は`lease_kind`が`path`の行を除外する。
除外を忘れると`wx new`のworktreeはheartbeat切れとして保存・返却されGCの対象になるため、ここがこの経路で最も静かに壊れる箇所である。

3つとも、貸出の取得から準備待ちの間だけ`signal.NotifyContext`で中断signalを捕まえる。
既定のdispositionのままCtrl-Cで即死すると、返却の`defer`が走らないまま貸出だけがdaemonに残るためである。
捕捉はagentの起動直前に返し、以降のsignalは従来どおりagentへ中継する。

client側の捕捉が効かない中断（`kill -9`・端末ごとの消滅）に備えて、daemon側でも`path`貸出だけを回収する。
`internal/rpc`は接続ごとに切断通知をhandler ctxへ載せ（`rpc.PeerClosed`）、`Handler.waitReady`はREADY前に接続が切れたら待機を打ち切って返却する。
対象を`path`に絞るのは、他の貸出は`client_pid`とheartbeatで回収できるのに対し、`wx new`だけがpathを渡す前の未受領のまま誰にも返されずに残るためである。

`wx new`の返却契機は4つで、`wx release --discard`を除きどれも既存の返却経路（session `RELEASING`→slot `DRAINING`→SNAPSHOTジョブ）へ載る。
どれも利用者へpathを渡せた後の話で、渡す前に中断された貸出は上の2経路がその場で返す。

1. 親sessionの終了。`WX_SESSION_ID` / `WX_SESSION_TOKEN`を持つ環境からの要求は`sessions.lease_owner_session_id`へ親を記録し、親が使用中でなくなると`Store.OrphanedChildLeases`が拾う。
   resume chain専用の`parent_session_id`は流用しない。`internal/state/standby.go`が「親がEXPIRED」を条件にしているため、流用すると子貸出のstandby補充成功記録が親の終了まで入らない。
2. `wx release <id>`の明示指定。session tokenを持たない経路なので、生きたclient / agentを持つ貸出は拒否する。
   `--discard`だけは例外で、`Store.ReleaseDiscardingWithOutcome`が返却と同じtransactionでSNAPSHOTを積まずREMOVEを積む（session `EXPIRED`→slot `REMOVING`）。
   保存を待たずに1回で削除が予約されるので、再実行の案内も workspace の `retention.ended_worktree` の猶予も無い。slotが`PREPARING`で予約できないときだけ、通常の返却と同じく保存経路へ載る。
   `wx release`は返却の受付と保存・削除の完了が別で、既定では受付だけを返す。`--wait`を指定すると、その返却で積まれた保存または削除の完了まで待てる。
3. `-n`起動元プロセスの終了。`wx -n`が渡した`WX_DIRECT_OWNER_PID`を`sessions.lease_owner_pid`へ記録し、`Store.PIDBoundPathLeases`が拾う。
   PIDの再利用は「早すぎる回収」ではなく「返らない貸出」へ倒れる（`processAlive`はEPERMも生存扱い）ので、上限は`lease.ttl`が受け持つ。
   wxのPIDはagentの寿命そのものではない。`wx -n`がSIGKILLされるとagentは生き残るため、編集中のworktreeがsnapshotされて返却され得る。
4. 設定`lease.ttl`の経過。`Store.ExpiredLeaseCandidates`が拾う。

期限が来ても保存されてから返却され、返却後も workspace の `retention.ended_worktree` の間は実体が残り`wx shell --resume <id>`で復元できる。
ただしsnapshot後の編集は保存されない。
`Manager.snapshotSession`の`processAlive(AgentPID)`ガードは`path`貸出では効かないため、期限到来時にSubAgentがまだ編集中のworktreeのsnapshotを取ることは起こり得る。
`wx new`の主返却契機は親sessionの終了に置き、終わったら`wx release`で返す。

この経路の要は[`TestPathLeaseSurvivesOrphanReconcileAndExpiresThroughSnapshot`](../internal/daemon/leasekind_test.go)である。
`wx new`の貸出がorphan回収を生き延び、期限到来で保存経路を通ることを固定している。
