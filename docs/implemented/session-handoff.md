# 本机与 maimai 运维及开发交接

> Type: `implemented`
> Updated: `2026-12-04`
> Summary: 补充飞书后续投递成功恢复网关健康及 PATCH 诊断日志的实现边界；不新增 2200 重试。

## 1. 接续时先读

这是交接入口，不是升级指令。**先读第 10 节的当前接续状态**；第 9 节记录已完成的 maimai 部署，第 8 节记录展示修正，第 2—7 节主要保留 2026-12-02 的历史快照。不要因为重开会话重启或重新部署。

1. 进入 `~/projects/codex-remote-feishu`，读本文件与该工作树的 `AGENTS.md`。
2. 执行 `git status --short`、`bash scripts/dev/worktree-facts.sh`；版本和 PID 都是快照，需要时只读复核。
3. 按第 10 节区分运行程序、源码 HEAD、PR 和历史验收；未获新任务，只读确认接续，不额外升级、调整网络、同步上游或切换业务会话。

当前唯一源码目录是 `~/projects/codex-remote-feishu`，已恢复为普通 Git 工作树。本地仅保留 `master`（跟踪 `upstream/master`）和 `feat/feishu-fast-status`（跟踪同名 origin 分支）；日常开发使用后者。原 `-fast`、`-v2.1.3` 工作树及两个失效临时 worktree 记录已清理。12 月 3 日已获后续授权，将 maimai 对齐本机展示修正版本，两机运行状态以第 9 节为准。各自配置、运行数据和独立诊断服务分别保留；分支不按机器划分。

下表为 12 月 2 日的历史基线，当前部署见第 9 节。

| 对象 | 已核对的值 |
| --- | --- |
| 当前源码分支 | `feat/feishu-fast-status` |
| 部署源码提交 | `d9b8d096a348b67a4b25c286ecb5a0ef7a95b4fe` |
| 已推送位置 | `origin/feat/feishu-fast-status`，用户 fork `TwinsLee/codex-remote-feishu` |
| 二进制构建身份 | `fix/prediction-pac-proxy@d9b8d096`，版本标签仍为 `dev` |
| 两机同一二进制 SHA-256 | `08fc878c2ebafe562f5f9f8ddd9100bc9a6ed0c8d927eb42448ae2b309fdc964` |
| 实测的 Remote 托管官方 Codex | `codex-cli 0.173.0` |

本文件的后续文档提交会让源码 HEAD 领先部署提交；仅测试或文档变化不需要重建或重启。不要只凭 `dev` 标签判断二进制版本，也不要把终端 npm Codex、桌面内置 Codex 与 Remote 托管 Codex 混为一谈。

## 2. 用户要求与操作边界

- 全部操作默认后台 CLI/API，不操纵前台浏览器或应用，不影响用户使用本机。
- 升级按严格二进制替换处理：保留配置、凭据、CLI 选择、安装元数据、LaunchAgent plist 以及实际加载环境。普通安装脚本可能重写 PATH，不能把重新安装当作等价操作。
- 先核对主机、运行身份和空闲；活跃/排队 turn、待输入/确认、headless 过渡等都要检查。不得打断业务，禁止同一 daemon 重叠 stop/start/bootstrap。
- 不改全局 Codex 配置、`respect_system_proxy`、CC Switch、系统代理、PAC、VPN、隧道或其他服务。网络变化必须先向用户说明并取得对应授权。
- 本机网络说明的历史路径为 `~/.openclaw/workspace/notes/projects/本机稳定翻墙方案.md`；2026-12-04 只读核对时该文件已不存在。后续网络任务需先确认新的权威入口，不照旧路径操作、不猜替代位置，也不把问题简化成只支持一种 PAC。
- maimai 的卡顿取证、队列/steer 日志、网络抓包需要保留；不能拿本机 plist/配置覆盖 maimai。
- 用户两机都会切换两个 GPT 账号，希望两账号的下一句建议设置一致；本轮未写这些偏好。未来核对必须按 native 当前身份和桌面 owner 绑定，不能把某个账号缓存套给另一账号。
- 建议功能除飞书展示/编辑层外，遵循官方桌面保存的开关、官方提示词、模型/effort、采样率和 policy。不自拟提示词、不强制生成、不自建替代推理 turn。
- 不为验收切换承载当前对话的 workspace；切走会断开本会话。独立测试使用隔离临时线程，真实飞书点击验收需标明目标对话。
- 仅在明确要求时创建 Codex Goal；交接和制定计划不构成授权。

## 3. 本轮问题与最终实现

### 3.1 飞书长连接：不是普通回复丢失

用户提供的 maimai 平台记录：同一事件 `dcc14c3f67106bd8544975772bd4c9e3` 在 2026-12-02 14:16:11 和 14:16:26 两次失败，耗时 5/6 ms，`errorInfo="app not online"`、`httpCode=0`；14:21:26 第二次重试成功。

这两次失败发生在平台认为应用离线的投递阶段，不能解释成 Codex 已执行、仅回复发送失败。平台详情也不能单独证明每次离线的唯一成因。

`1a62c457` 修复了本地长连接没有及时识别失联的路径：

- 建连立即发协议 ping，写入和等待回应有界；有效响应/事件确认可达，业务 handler 与协议接收解耦。
- 串行业务分发队列跨传输重连保留；失联只关闭当前 WebSocket，由既有重试流程重连。
- 不重建 gateway generation，不重置 lane/dedupe，不清 workspace/thread/queue/claim。
- 补充 `received`、分发和 ACK 诊断关联；旧连接未开始处理的帧不 ACK，交由飞书正常重试。

行为基线见 [远程面状态机 §2.4](../general/remote-surface-state-machine.md#24-飞书长连接活性与-surface-生命周期分离)。修复不能改变平台已排定的重试时间，也不主动拉历史或重放命令。以后仍需按平台事件与本机 received/ACK 对照，不能仅凭 `connected` 宣称消息送达。

### 3.2 下一句建议：两个准备 HTTP 请求没有跟上系统网络

普通 Codex turn 走官方 native CLI；建议准备还要请求 `/wham/predictions/config` 与 `/wham/statsig/bootstrap`。旧 Go HTTP/macOS 代理解析路径拒绝 PAC，且只选择一个代理，无法完整保留系统回退链，所以可能普通会话正常、建议失败。

`d9b8d096` 的最终改动只涉及 wrapper 网络实现、相应测试与协议文档：

- macOS 使用系统自带 `/usr/bin/osascript` + JXA/Foundation `NSURLConnectionDataDelegate`；系统负责固定代理、PAC、排除项、直连和回退。其他平台仍用原 Go HTTP 客户端。
- 不自行解析代理、不新增选路/重试策略，不设三秒 PAC 查询上限。
- 公开 delegate 拒绝重定向并保留原始状态/响应体；默认 TLS 校验，关闭共享 cookie/cache/已保存 HTTP 凭据。
- 认证数据仅经私有 stdin/stdout 传递，不写 argv、环境、临时文件或错误日志。取消会终止所拥有的 helper。
- 原官方提示词、偏好、sampling、moderation 与 `thread/sample` 生成路径未替换。

当前源码：`internal/app/wrapper/prediction_system_proxy.go`、`prediction_system_proxy_test.go`、`prediction_system_proxy_darwin_test.go`。规范见 [relay 协议 §5.4.3](../general/relay-protocol-spec.md)。

### 3.3 与师兄实现、桌面依赖的关系

- 用户提供的师兄反馈：旧下一句建议 PR 因与 macOS 绑定过多而关闭，师兄另做了平台通用实现。
- 本轮已对照其实现结构；检查时其采样使用项目内提示词，不满足用户要求的官方动态 prompt/prefs。没有静默替换为该路径。若未来合并上游，必须重新检查差异。
- 实测时官方稳定 `0.173.0` 和当时桌面 alpha 的完整 `thread/prediction/request` 尚不可用；不能声称现在已能直接借道完整官方预测服务。
- 当前不要求桌面进程保持运行，但既有的桌面安装元数据和保存的偏好依赖仍在；不能宣传为完全不需要安装桌面。

## 4. 两机部署与验收快照

均已完成本次升级。maimai 首次等待 30 分钟仍忙，安全退出且未替换；随后独立后台 monitor 等待空闲，再捕获当时会话选择并升级，避免使用等待前的旧快照。maimai 在北京时间 **18:22:28** 完成 workflow 和建议复测。

| 项目 | 本机 twinslee | maimai |
| --- | --- | --- |
| 最后只读复核 | 2026-12-02 18:25:56 | 2026-12-02 18:25:57 |
| daemon PID（快照） | `35185` | `2907` |
| binary / running fingerprint | 均匹配上述 SHA | 均匹配上述 SHA |
| gateway | 4/4 connected | 8/8 connected |
| 原选择恢复 | 2 个 surface | 3 个 surface |
| 健康端点 | 通过 | 通过 |
| 部署后建议隔离测试 | exit 0 | exit 0 |
| 稳定性观察 | 150 秒通过 | 150 秒通过 |

两机 `verification.json` 七项检查均为 true：文件匹配候选、新 PID、运行身份匹配、config/plist/install metadata 未变、加载环境未变、诊断服务 PID 未变、健康/连接/选择恢复。另有全局 Codex 配置与系统代理未变检查均为 true。

部署后再次用相同托管 Codex `0.173.0` 在隔离线程验证官方 config/bootstrap、原生 sample 和非空建议，配置散列未变。不是伪造飞书回调；不等于在本轮重新逐一点击了所有飞书功能。此前用户已实机验收建议卡采用、编辑、发送链路；本轮网络修复未改变该链路。

后台等待/部署任务已结束并自行卸载：`com.twinslee.prediction-native-maimai-idle-20261202` 和先前 `com.twinslee.prediction-native-maimai-20261202` 均不存在。不要再启动这些任务。

## 5. 持久证据与取证入口

私有证据已从可能清理的临时目录归档到本机：

`~/.local/share/codex-remote/handoffs/2026-12-02-native-prediction/`

- `manifest.json`：候选/前版本 SHA、源码提交、构建分支。
- `local-acceptance-and-live.json`、`maimai-acceptance-and-live.json`：部署原始验收报告与最后只读核对的精简状态。
- `local-verification.json`、`local-post-deploy-prediction.json`：本机部署/建议报告。
- `pre-deployment-verification.json`：**部署前**测试结果，里面 `deployed=false` 是当时快照，不能覆盖最终报告。
- `test-evidence-summary.txt`：原测试日志末尾及日志 SHA，不将凭据或业务对话写入仓库。
- `deploy-local.py`、`deploy-maimai.py`、`upgrade-workflow.py`、`wait-maimai-idle.py`：本轮私有部署工具，仅为取证保留，**不可直接重跑**。
- `archive-sha256.json`：归档文件散列索引。

maimai 的原始备份/完整部署报告仍在远端：

`~/.local/share/codex-remote/upgrade-backups/prediction-native-idle-20261202-641e9c0f/`

`verification.json`、`post-deploy-prediction.json`、`workflow.json`、`idle-monitor.json` 分别证明部署、建议测试、流程与等待器最终状态。旧未部署尝试在同级 `prediction-native-20261202-15e325ad`，不要把它的 busy/停止状态误当最新结果。

原本机临时目录仅为补充，不是交接的唯一依赖：

`/var/folders/4d/yts0kbn91h76yg0bl1b2nqxc0000gn/T/prediction-pac-20261202-mpua4u9g`

该目录可能含私有配置备份/日志，禁止整目录提交、公开或作为同事安装包。

读取运行状态默认仅用无代理 localhost GET `/healthz`、`/v1/status` 和 `~/.local/state/codex-remote/codex-remote-relayd.identity.json`。不要输出完整 status、token 或业务消息；先过滤身份、连接数、活动数。maimai 用 SSH alias `maimai`，先核对主机身份。

## 6. 测试、审阅与边界

部署源码已完成的验证：

- 原生 HTTP focused tests、wrapper 包测试、301 跳转与同账号 token refresh 测试通过。
- 覆盖字节/状态保留、301/302/303/307/308 不跟随、Bearer/no-challenge 401 不额外重发、同账号刷新、cookie/cache 隔离、取消回收 helper、不可信 TLS 拒绝。
- Linux amd64 交叉编译通过，部署前 `pre-commit` 通过；独立 review model 审阅结论 PASS。
- 初次 `go test -p 2 ./...` 只有 daemon 的 `TestAdminRuntimeRequirementsFailWhenCodexPointsBackToCurrentBinary` 失败：测试进程 PATH 含真实 `~/.opencode/bin`，与用例的隔离预期冲突。其他包通过；仅从测试进程 PATH 排除 OpenCode 后 daemon 包通过。没有为此修改源码、全局 PATH 或服务环境。不能写成“原环境完整套件一次全绿”。
- 两机升级前后真实隔离建议测试均通过；本机为实际 PAC 环境，maimai 为当时系统直连环境。没有切换用户全局网络来做矩阵测试。

仍然存在、不是本轮未收尾 bug 的边界：

- `NSURLConnection` 是公开但已弃用 API，未来 macOS/SDK 变化需要复核。
- 仅支持官方 ChatGPT Bearer 准备请求；Basic/Digest 认证挑战可能导致系统重发，不能用作通用 HTTP auth 客户端。
- 系统负责 PAC/回退，不承诺“绝不直连”。已有 NSURLSession 模拟回退实验仅是辅助证据，不能冒充当前 NSURLConnection 的完整端到端回退验收。
- 当时部署只移植 live 完成后的建议入口；catch_up 后续源码实现见第 10.7 节，尚未部署，new-thread 仍未接。saved preferences 不等于桌面内存配置实时全同步，官方采样/过滤也可能正常返回空建议。
- 单独发图片/文件目前先暂存，同一用户随后文字才绑定执行；排队 reaction 也可能表示媒体暂存，`/steerall` 不能把尚未绑定的媒体当文本队列。附件“本轮实际收到”的轻量回执此前只是提议，**未实施**。
- 桌面持有同一 thread writer 时，Remote 可能报 `already has an active writer`；用户已实测退出桌面后恢复。不要为这个预期互斥擅自杀桌面或改所有权。

## 7. 保留的功能与下一次工作

当前部署提交包含既有建议卡、会话恢复、卡片更新顺序/Goal 回显修复、`/access` 恢复默认文案、`/status` 会话 ID、`/fast` 速度切换、保守 stop/detach 目标校验，以及 `704e2854` 纳入的 maimai queue/steer 诊断日志。不是每项都在本轮重新实机验收；不能以本轮网络验证替代未来相关修改的回归。

相关长期规范：

- [队列与 steer 诊断](./queue-steer-diagnostics.md)
- [远程面状态机](../general/remote-surface-state-machine.md)
- [飞书卡片状态机](../general/feishu-card-ui-state-machine.md)
- [relay 协议与建议生命周期](../general/relay-protocol-spec.md)

本轮修复、两机部署和验收已收口，无待续执行操作。若用户提出新问题，先读当前状态、按事件关联找根因；若提出跟上游对齐或新 PR，则重新核对师兄当前实现、分支和 CI，不把历史 PR 讨论当成当前已验证状态。不要自动给师兄发消息/评论或发布新 PR。

### 7.1 新发现的开发工具待办

交接提交时发现：直接在 Git hook 中运行 `scripts/check/release-track-version.sh`，其临时测试仓库会继承 hook 的 `GIT_DIR` 等环境，可能把测试提交、README 索引和 `user.name/email` 写进真实仓库；独立运行 `pre-commit.sh` 则通过。属于测试隔离问题，尚未永久修改脚本。

本次误提交未推送，已撤回；恢复真实 README 索引，清除自测写入的测试身份，沿用现有全局 Git 身份。此次提交通过私有 hook wrapper 清除 `git rev-parse --local-env-vars` 列出的环境，再执行**未改动的原仓库 hook 和全部检查**，没有跳过 guardrail。该 wrapper 随私有证据归档，不改仓库/全局 hook 配置。

未来提交前应先处理或隔离此问题；不要原样重试默认 hook、不要推送 `feat: initial release plumbing` 测试提交，也不要用 `--no-verify` 绕过。这个工具待办不影响两机已部署程序，不能因此重启服务。

### 7.2 源码目录与历史资料整理

2026-12-02 按用户要求完成本机目录整理，不涉及部署、重启、运行配置或业务会话切换：

- 唯一源码目录为 `~/projects/codex-remote-feishu`，保留 `master` 和 `feat/feishu-fast-status` 两个本地分支。恢复目录时开发代码保持 `517da452`，本节之后的文档提交不改变部署版本；主线没有合入开发分支。
- 删除旧工作树前验证均干净；删除旧分支前建立并验证完整 Git bundle，包含整理前全部 90 个引用和九个本地分支。尚未被当前分支包含的 `codex/upstream-integration-20261113`、`feat/predictions-20261113` 历史均在备份内；没有删除远端分支。
- 删除旧 notes 内 Go 编译缓存、过期候选程序、重复旧程序和测试可执行文件，并删除原源码 `bin/` 内未运行的旧程序；合计 7,618 个文件，磁盘占用约 3.2 GiB。
- 保留 1,396 个私有记录、脚本和备份文件，逐文件校验散列一致；其中保留一份最初迁移的已部署程序 `e99ede4f...` 作为历史基线。两机本次部署的原始备份和独立诊断服务未清理。

整理归档目录：`~/.local/share/codex-remote/handoffs/2026-12-02-workspace-cleanup/`。

- `README.md`：归档内容、恢复历史代码的方法和验证入口。
- `repository-before.bundle`、`refs-before.txt`：完整 Git 历史备份与原引用清单。
- `legacy-notes/`：从原 notes 移出的保留资料；其中旧路径、版本和执行脚本只代表历史现场，不可照旧直接运行。
- `file-manifest.json`、`file-cleanup-result.json`：保留/删除明细、散列与占用统计。
- `local-before.json`、`local-after.json`、`maimai-before.json`、`maimai-after.json`：只读服务核对；仅保留摘要和配置散列，不输出业务正文或凭据。

归档是私有资料，不提交 Git；后续不要恢复多个长期工作树或按机器分支，也不要为这次目录整理重建、重新部署或重启两机程序。

## 8. 2026-12-03 本机过程回复展示修正

用户只授权两项：过程回复正确排版、减少重复引用；“说明与交互合成一张卡”继续待讨论。当时未部署 maimai；后续授权对齐见第 9 节。

- 助手过程消息改为飞书 IM `post/md`，保留 Markdown、代码正文和语言；私聊过程消息顶层发送，最终答复、群聊及未知 surface 保留来源引用。request、notice、timeline、verbosity 和多 bot 归属规则保持原合同。
- 富文本按外层 JSON 30 KB 预算，超限完整退回原纯文本通道；发送及用户引用回读时均保留代码空白，并使用安全围栏。
- 回归覆盖长 shell 命令、JSON 转义扩容、受控 mention、私聊/群聊/final 引用、双 bot 归属和引用回读。独立只读审查发现的 quote-back 空白/围栏问题已补复现和修复。
- 在当前 `codex-jiucuo` 私聊通过新代码真实发送展示样例并回读，验证 `post`、原生 `code_block`、代码原文一致且无 parent quote；用户已回复“显示正常”。这证明平台及客户端展示，不代表旧 daemon 已切换到新程序。
- 本机四个 bot 共用 daemon。部署必须等当前会话及其他 bot 的 active/pending turn、排队输入、待回答、headless 过渡等全部清空并持续空闲；仅替换二进制，保留配置、安装元数据、plist 和加载环境。等待超时或身份/配置发生变化则退出，不强制重启。

本轮私有证据与单次部署结果入口：`~/.local/share/codex-remote/handoffs/2026-12-03-feishu-commentary-rendering/`。

- `live-acceptance.json`、`live-message-content.json`、`user-ui-acceptance.json`：真实平台及用户展示验收。
- `candidate.json`：待部署构建身份、散列与验证记录；不得仅凭 Git HEAD 判断运行版本。
- `verification.json`：`waiting_for_idle` 表示尚未部署，只有 `deployed_verified` 才代表新 PID、二进制身份、四个 bot、会话选择和配置/环境保留均验证通过；超时、回滚或需人工核对状态均不是部署成功。
- `deploy-when-idle.py` 是本轮有明确目标散列和 PID 检查的单次工具，成功后会清理候选程序；后续会话不可直接重跑。

## 9. 2026-12-03 maimai 对齐本机运行版

用户明确授权将 maimai 更新到本机当前运行版。本次直接复制本机已完成真实飞书及用户展示验收的程序，生产代码增量仅为过程回复排版、私聊引用和引用回读修正；保留 maimai 既有诊断日志及配置。

- 两机运行源码：`ef8169fc4985137b8b88e1141ac091cc756c77ce`，构建身份 `feat/feishu-fast-status@ef8169fc`。
- 两机二进制 SHA-256：`981ac643b9a719d95bf3ea1eaa4c97d00a1947ca4667873df9887bd92999a09f`。这不是整仓同步官方最新 master。
- 本机服务未重启，PID 快照 `21922`，四个 bot 的连接保持。
- maimai 在北京时间 `16:35:20` 完成部署验收，随后独立只读复核通过：PID 从 `2907` 变为 `14439`，八个 bot 全部连接、四个实例在线，切换前的三组选中 thread/workspace 均恢复，`/healthz` 返回 200。
- maimai 连续空闲至少十五秒后才切换；最终停服前使用同一状态快照确认空闲并记录会话选择、在线实例数。仅执行停止旧服务、原子替换二进制、从原 plist 启动的顺序流程。
- 两机配置文件、LaunchAgent plist、安装元数据、Codex 配置及实际加载环境均核对保留；未运行安装配置生成器，未改变 CLI、代理或网络设置。
- 本机源码已包含 `e0647824` 的测试隔离修复，后续本节文档提交可领先运行程序；测试与文档不需要复制到 maimai 或重新部署。

两机私有证据入口：`~/.local/share/codex-remote/handoffs/2026-12-03-maimai-commentary-upgrade/`。远端保留旧二进制与配置备份、切换前状态和 `verification.json`；`verification.final.json` 是独立只读复核，证明实际新 PID、程序散列、八个 gateway、实例、选中会话、配置和加载环境。单次控制器已完成，候选程序已清理；后续不要直接重跑。

新增能力复用本机的真实展示验收；本轮未在 maimai 的八个 bot 中逐一发送测试消息或点击所有功能。

## 10. 2026-12-04 新会话接续状态

第 10.1—10.6 节保留当日 00:05 的只读接续快照；之后的 catch_up 源码实现见第 10.7 节，本机切换与恢复失败见第 10.8 节，Codex2 原会话目录修正和当前验收入口见第 10.9 节。这些记录不代表重新核对了 GitHub PR，maimai 本轮不动。

### 10.1 当前目标与已完成的只读复核

用户准备重开会话，本轮只整理交接与验证事实；没有新的部署、配置、服务或网络变更授权。北京时间 00:05—00:06 重新读取两机身份、健康状态、配置散列与 GitHub 状态，证据放在私有目录 `~/.local/share/codex-remote/handoffs/2026-12-04-session-handoff/`。以下数量是此刻快照，业务随后可以正常变化，不能为“恢复快照”改会话选择。

| 对象 | 本机 | maimai |
| --- | --- | --- |
| 运行源码 / 构建身份 | `ef8169fc` / `feat/feishu-fast-status@ef8169fc` | 同左 |
| 二进制 SHA-256 | `981ac643b9a719d95bf3ea1eaa4c97d00a1947ca4667873df9887bd92999a09f` | 同左 |
| PID / healthz | `21922` / HTTP 200 | `14439` / HTTP 200 |
| gateway | 4/4 connected | 8/8 connected |
| 在线实例 / 选中 surface 数 | 3 / 2 | 5 / 4 |
| active / pending turn | 1（承载当前对话）/ 0 | 0 / 0 |
| 配置、plist、安装元数据、全局 Codex 配置 | 四份文件散列与部署基线相同 | 四份文件散列与部署基线相同 |
| 实际加载环境 | 散列与原基线相同 | 散列与原基线相同 |

本机四个 gateway 是 `cc-clawhost`、`codex-hwbuster`、`codex-jiucuo`、`codex-twinslee`；maimai 八个是 `codex`、`codex-dasheng`、`codex2`、`codex2-2`、`codex3`、`codex3-2`、`codex4`、`codex4-2`。两机连接时间仍分别为 12 月 3 日 13:17:57、16:35:16；本轮未重启。maimai 单次部署控制器为 `deployed_verified`，候选程序已清理，两机安装事务已 `committed`，没有待接续的部署步骤。

运行版不是“官方最新 master”。交接编辑前源码 HEAD 是 `61309b5283768f1af66d1103d38f5be8695ee2a1`，已推送 origin；其中 `e06478244c40bf95a92a41c2074d9f564a002c3c` 仅增加测试隔离修复，之后是交接文档。新的交接提交同样不需要构建、复制程序或重启。实际 HEAD 以 `git log -1` 为准。

### 10.2 Git、目录与上游状态

- 唯一源码目录仍是 `~/projects/codex-remote-feishu`，只有一个 worktree；本地分支只有 `master` 和 `feat/feishu-fast-status`，按主线/开发划分，不按机器划分。
- `origin` 是用户 fork `TwinsLee/codex-remote-feishu`，`upstream` 是官方 `kxn/codex-remote-feishu`。开发分支跟踪同名 origin 分支。提交和推送使用既有开发分支，不新建长期分支或工作树。
- 开始交接时唯一脏文件是 `AGENTS.md` 的六行本地改动，即已获用户同意的三条目录/临时文件规则；这是 **LOCAL-ONLY**，不得混进交接提交或官方 PR。其原始补丁另存在本轮私有归档，收尾须逐字恢复。
- 已复核旧目录 `~/projects/feishu-live-check-20261120` 不存在，项目名前缀下只剩唯一源码目录；整理前的 Git bundle 本轮再次 `git bundle verify` 通过。未合入历史代码、必要记录和备份仍在第 7.2 节归档，不要解包成新的常驻源码目录。
- 本轮刷新到 `upstream/master=6578f952ca08e8b9272a03e4ee6fa0e9986a7703`；最新 release 仍为 `v2.1.3`（`7ef88f6f`）。**只读取/更新了远端引用，没有合入或部署上游。**
- 三个新 PR 的创建基线是 `3961b23e1503566e1f92e5a88d75199c18950a37`；此后上游新增四个提交，涉及多机 edge node、team/free group 路由、配置及生命周期，共 116 文件变化。未来对齐必须重新审查，不能沿用此前基线验收直接覆盖本机或 maimai。

### 10.3 已提交的官方 PR 与 CI 边界

以下状态在本轮通过 GitHub API 重新核对：

| PR | 内容 | 当前状态 / 提交 |
| --- | --- | --- |
| [#937](https://github.com/kxn/codex-remote-feishu/pull/937) | 选中 workspace/session 完整信息 | OPEN，未合并 |
| [#938](https://github.com/kxn/codex-remote-feishu/pull/938) | 长问题卡排版 | OPEN，未合并 |
| [#939](https://github.com/kxn/codex-remote-feishu/pull/939) | 投递失败与重复提交 | OPEN，未合并 |
| [#940](https://github.com/kxn/codex-remote-feishu/pull/940) | 子 workspace 历史 | OPEN，未合并 |
| [#941](https://github.com/kxn/codex-remote-feishu/pull/941) | Goal 快结果被迟到 loading 卡覆盖 | OPEN，`130b61ea` |
| [#942](https://github.com/kxn/codex-remote-feishu/pull/942) | 过程消息 Markdown/代码、私聊重复引用、引用回读 | OPEN，`d37074c7` |
| [#943](https://github.com/kxn/codex-remote-feishu/pull/943) | daemon 测试继承真实配置路径的隔离漏洞 | OPEN，`46177ab6` |

#937—940 对应代码已通过 `18f02fa5` 进入上游历史，但 PR 本身仍 OPEN；不要重复提单，也不要未经新授权替用户关闭、合并或评论。旧下一句建议 PR #936 曾关闭且未合并，不自动重提 macOS 绑定方案。

#941—943 各一个独立提交，互不依赖，不含两机私有运维资料；其远端分支分别为 `pr/goal-result-order`、`pr/feishu-commentary-markdown`、`pr/test-config-isolation`，这些远端 PR 引用不等于新增本地开发分支。

三个新 PR 的 CI 均已结束：macOS、Windows、Ubuntu、quality-linux 失败，release-artifacts 成功，publish-dev-release 跳过；**完整 CI 未通过**。Goal 新回归在 macOS/Linux、展示与配置隔离新回归在 macOS/Ubuntu/quality 均已看到通过证据；本轮 Windows 已下载日志中，展示回归有通过记录，另两个新回归未确认，不补推断。

完整本机 macOS 测试的 11 个失败已在干净的精确 `3961b23e` 基线上复现。GitHub 其他已核对的既有失败包括 Claude prompt gating、Windows shell 的 `psmodulepath-fold` 和 Linux deleted/recreated inode：证据来自直接父提交 `7dbe1555` 的官方 run `46929056956`，父提交与基线仅差 modelcards；不能冒充精确基线自己的 CI。

仍不能一概归为基线失败：#942 Ubuntu 的 `TestWrapperStartupRefreshBorrowsVSCodeThreadList`、#942 macOS 及 #943 quality 的 `TestTerminateProcessKillsDetachedSessionGroup`。相关路径不在这些 PR 改动内，但根因未证明；PR 描述已披露。不要为凑绿改无关代码，也不要宣称所有失败都已解释。详细用例名、RED/GREEN、日志、独立审查和 PR body 保留在 `2026-12-03-upstream-prs/`，当前状态快照见本轮 `prs-summary.json`、`ci-summary.json`。

### 10.4 测试曾误写运行配置：原因、还原与已修复部分

12 月 3 日测试从 bot 环境继承了 `CODEX_REMOTE_CONFIG=~/.config/codex-remote/config.json`。上游 daemon `TestMain` 虽隔离 HOME/XDG，却没有清除这个优先级更高的路径；三个既有 `TestAdminWebCommand*` 用例均存在 `ConfigureAdmin → profile catalog migration → WriteAppConfig` 触发路径，本次完整测试期间经该链路写入真实配置，但没有逐个用例的写入归属证据。迁移 store 使用临时 StateDir，泄漏的是配置文件路径。

真实文件在 14:41:21 被改，15:02:33 完成还原。比对确认只有四项变化：新增 `antigravity`、新增 `deepseek`、`codex.profileCatalogMigrationVersion` 从 1 到 2、移除原为 `managed_shim` 的 `wrapper.integrationMode`；凭据及其余字段无差异。检查没有并发编辑后，已原子恢复原始备份字节，SHA-256 为 `11d1d95e10096e8c9aff0865d1856c03899c87bc51c24cb5e0bc96aa88dec53c`。后续多次验证四份配置/元数据、PID、二进制、加载环境和连接时间未变；不以在线状态推断每项业务从未受过瞬时 CPU 延迟影响。

已修复并提交 #943，同时以 `e0647824` 回补当前本机源码：`TestMain` 在 `m.Run` 前清除继承的变量。子进程回归启动真实 TestMain 与迁移链，验证测试拥有的外部文件存在时字节不变、不存在时不被创建、子进程临时 XDG 正常迁移；单个测试仍可显式 `t.Setenv` 覆盖。旧代码 RED、新代码 GREEN 已验证，源码只涉及测试与测试规范，不改变运行程序。

**后续测试仍要显式隔离**：先检查继承的 override，使用临时 HOME/XDG/CODEX_HOME/Claude/config/state 路径、受控测试配置，复用现有 Go 缓存而不复制，限制并发及优先级；对真实配置、运行状态、服务目录施加系统写保护，并禁止测试连接现有 localhost 9500/9501。前后比对配置散列与运行身份。不要在旧版本/上游临时检出后直接裸跑 `go test ./...`。

第 7.1 节的 **Git hook 继承 GIT_DIR** 是另一个尚未永久修复的隔离漏洞，不包含在 #943 中。提交时仍须由临时私有 wrapper 清除 `git rev-parse --local-env-vars` 全部变量，再在上述配置隔离/系统保护下执行原 `.githooks/pre-commit` 的全部检查；不得 `--no-verify`。历史 wrapper 或已删除的临时根不能原样重跑。本轮只更新交接，不擅自扩大为修复 hook 的任务。

### 10.5 未解决、待决策及不能扩大宣称的事项

- maimai 会话 `01a237d2-0442-7ed2-969d-ca44787cda62` 曾于 12 月 3 日 10:14 左右长时间无响应，用户约十一分钟后发 `/status` 后恢复；之后还有 12:42 左右现场截图。现有材料不足以证明 `/status` 是恢复原因，也未证明卡顿根因或已经修复。展示修正和测试隔离修复均不是卡顿根因修复。
- maimai queue/steer 诊断日志已经在代码中保留，具体见 `queue-steer-diagnostics.md`；既有 `~/codex-stall` 记录、管理员可读的 `/var/log/netcap` 抓包和相关私有取证保留，不因换会话清理。不要为观察现场自动发 `/status`、重启或切换会话，不重跑旧抓包/部署控制器，不写入其他项目。需要管理员读取时仍在 maimai 终端处理，不在聊天索取密码。
- 去掉重复引用只针对明确识别的私聊过程消息；群聊、未知 surface 与最终答复保留引用合同。当前私聊真实客户端已获用户“显示正常”，会话已恢复；没有逐个 bot 或真实群聊客户端的全功能手工验收。
- “说明与交互合成一张卡”和全账号偏好实时同步，用户已明确暂缓。附件回执待后续单独讨论，下一句建议 new-thread 未实施；catch_up 源码实现见第 10.7 节，原有其他边界见第 6 节。
- 目录改名曾导致旧会话工作目录不存在，用户后来已确认恢复；不能臆造具体恢复步骤。若再发生，先核对原/现目录与持久绑定，不自动重建已清理的旧程序或工作树。
- 网络说明旧入口缺失见第 2 节；这不阻塞本次交接，也不授权重建网络方案或改代理。

### 10.6 记录位置与接手后的第一步

公共交接只保留本文件一份；私有日志、配置备份、抓包和原始 JSON 不提交 Git。既有归档分别见第 7.2、8、9 节及 `~/.local/share/codex-remote/handoffs/2026-12-03-upstream-prs/`；本轮 `2026-12-04-session-handoff/README.md` 索引最新只读快照、归档可用性和最终提交状态。旧归档中的“当前”只代表其任务时间，不覆盖本节。

新会话先读 `AGENTS.md` 和本节，核对工作树与现有两机运行身份后简短确认；没有待自动执行的部署、PR 操作或源码修复。所有新调查仍按具体新指令推进，不把本待办清单视为批量实施授权。

### 10.7 旧会话下一句建议 catch_up：源码实现，未部署

用户随后批准基于官方桌面 `catch_up` 保守实现，仅处理明确选回已有会话。依据本机 OpenAI 签名的 production 桌面 `26.1123.92249` 和当前托管 CLI `0.173.0` 协议；这是本次核对的版本事实，不保证未来官方行为不变。实现与验收边界详见 [prediction-catch-up.md](./prediction-catch-up.md)。

- 直接选择、统一选择卡确认和确认接管支持补取；托管实例先完成这次选择的恢复。私有 metadata resume 与有界最新轮次查询确认空闲、持久化的普通根会话，继续使用官方 prompt、sample、采样率、可选延迟、偏好和过滤。
- 无可靠源、缺少本次操作者、待发送正文/附件/队列/问题、active Goal 或上下文变化时跳过；结果按原用户与 command 绑定，A→B→A 不复活旧结果。同源结果在内存复用，已展示补取卡去重；采用只打开原编辑表单，显式发送才执行。自动重连、`/status`、新会话不创建补取意图。
- 协议、wrapper 与 orchestrator 新回归先 RED 后 GREEN；完整隔离测试 88 包通过，wrapper 唯一失败为原生 HTTP helper 取消测试执行 setuid `/bin/ps` 被沙箱拒绝，未移除保护或改无关测试。独立复核通过，两份状态机 canonical doc 已同步。
- 测试使用临时 HOME/XDG/Codex/Claude/config/state、低优先级与限并发；系统保护真实配置/状态/服务目录并拒绝连接既有业务端口，提交时仍清除 hook 继承的 Git 本地环境。运行资产前后比对与发布记录见私有 `2026-12-04-prediction-catch-up/`。
- 代码只提交/推送既有 `feat/feishu-fast-status`，实际 HEAD 以 Git 为准；本机与 maimai 的 `ef8169fc` 运行版不因本次源码提交改变。本次无构建安装、配置写入、服务重启、上游同步或新 PR，未进行真实飞书功能验收。
- 用户所说 Codex2 已确认是本机另一飞书 bot（display name `codex2`，内部 gateway `codex-hwbuster`），其卡顿修复在另一项目进行；不要与 maimai 同名 bot 混淆。本次未接管该调查、未写其工作目录，附件、新会话建议及其他暂缓项不在范围内。

### 10.8 本机 catch_up 部署：程序已切换，Codex2 恢复验收失败

用户随后授权部署本机测试，要求先确认 Codex2 空闲、保留配置、maimai 不动。本轮实时 GET 确认 Codex2 原选中会话 `01a2369a-d16b-79a2-bc0a-ed2754469d12` 的 runtime 为 idle，无活动 turn、排队输入或待恢复状态；本机唯一 active turn 是当前 `codex-jiucuo` 对话。四个 bot 共用 daemon，因此不能在当前回复执行期间自行中断它。

- 构建候选来源为已推送的 `40417daa923dab0f350ccbf4c146406e0c523cce`，预期运行身份 `feat/feishu-fast-status@40417daa`。只构建当前已验证源码，不拉代码、不运行安装配置生成器。
- 新建单次控制器，等待当前回复结束，并要求所有本机 bot 连续至少 15 秒无 active/pending turn、实例活动、运行/排队输入、待回答、请求 capture、review 或 headless 过渡。任何新工作重置计时；30 分钟仍忙则退出，不强制重启。
- 停服前重新核对旧 PID、二进制散列、配置/安装元数据/plist/Codex 配置散列及实际加载环境。只顺序停止旧服务、原子替换二进制、从原 plist 启动，不重叠生命周期操作；身份或配置独立变化则取消。
- 恢复验收必须确认新 PID/候选散列/构建身份、9500/9501 health、四个 gateway、原选中 thread/workspace，以及 online Codex wrapper 显式声明 `threadPredictionCatchUp`；配置与加载环境保持一致。失败时不对新近变忙或身份未知的服务强制回滚。
- 私有单次记录：`~/.local/share/codex-remote/handoffs/2026-12-04-local-catch-up-deploy-6_gcyuk9/`，含 `baseline.json`、`candidate.json`、`controller-gates.json`、`controller.log` 和 `verification.json`。实际于北京时间 01:39 切换到 `feat/feishu-fast-status@40417daa`，新 PID 快照 `43450`，二进制 SHA-256 `26225927bd548d5f3fe0372c1c521ff17f8f8709f34233fdcb3b9495e6c8d839`；9500/9501 health 和四个 gateway 正常，本会话恢复，但 Codex2 原选择未恢复，**完整部署验收未通过**。控制器因新 daemon 正忙没有回滚，最终记录 `not_deployed_or_manual_check_required` / `new daemon is busy; rollback deferred`；这个名称不能反推程序未切换。该控制器已结束，不重跑。
- maimai 本轮没有连接、部署或配置变更；真实飞书“选回旧会话出现建议”的用户交互验收仍待本机切换后进行。

### 10.9 Codex2 原会话目录修正：真实重载及目录一致性验收通过

用户明确授权把 Codex2 原 thread `01a2369a-d16b-79a2-bc0a-ed2754469d12` 的会话目录与恢复记录对齐到 `family-proxy`，保留原会话和上下文，不改其他配置，maimai 不动。

- 根因已有切换前证据：实例与 surface 的实际工作区是 `~/projects/family-proxy`，但原会话的 CWD、原生目录索引及 Remote 持久恢复目标仍是不存在的 `~/projects/local-proxy`。磁盘目录没有被改回；重启读取了残留旧路径。相关恢复取值逻辑在本次 catch_up 增量中未改，部署前漏查了这个不一致。
- 修正使用当前 CLI `0.173.0` 的[官方 `thread/settings/update`](https://github.com/openai/codex/blob/main/codex-rs/app-server/README.md)，只提交原 thread 的新 `cwd`。先用隔离副本验证：仅改会话头/索引不足以改变原生有效工作目录；官方更新会持久追加会话设置，同时调整匹配的 runtime workspace root。两次全新原生进程恢复均读到 `family-proxy`，模型、effort 与权限保持原值。
- 实际原会话已追加同类设置记录；没有新建、fork、删除 thread，也没有发送测试正文。原有约 66 MB rollout 的全部字节作为前缀逐字保留。隔离原生状态进程只获准追加这一个 rollout，真实目录索引再以原 thread ID 和旧行内容作条件，只更新该行 `cwd`，其他列未改。新进程已验证原 thread 的有效 CWD 和 runtime workspace root 均为 `family-proxy`。
- 首轮保留了历史 `session_meta` / `turn_context`。随后用户确认 Codex2 已恢复，实时也确认原 thread 已选中、实例 workspace 为 `family-proxy`；但实例内该 thread 仍为 `notLoaded` 且 CWD 是 `local-proxy`，不能把重新绑定等同于原生上下文已加载。原控制器最终是 `manual_review_required`：服务健康、修改文件无异常，但目标目录验收超时；启动后 Remote 又把会话列表中的旧 CWD 写入恢复记录。
- Remote 运行时仍缓存旧恢复条目。新单次控制器会等本条回复结束，至少观察所有本机 bot 空闲 15 秒；新输入、轮次或队列活动标记变化会重置计时，停服前最后核对后立即停止。随后读取最新恢复文件，仅修改精确 Codex2 surface/用户条目的 `resumeThreadCWD` 与 `resumeWorkspaceKey`，再从原 plist 单次启动并观察；即使更正写入失败也恢复原服务，不重叠或盲目重复启动。其他条目、原 thread、Profile、模型权限、二进制、配置和加载环境均保留。独立改变目标、配置或等待超时则取消，不强制覆盖用户操作。独立只读复核和拥有的 fixture 故障注入均通过，不能替代真实恢复验收。
- 09:42 的完整隔离副本验证定位到遗漏层：同一原 thread 的 `thread/list` 仍返回会话头中的 `local-proxy`，而 `thread/read` / `thread/resume` 与有效设置已是 `family-proxy`。仅把副本首行 `session_meta.payload.cwd` 和 `runtime_workspace_roots` 两处路径改为 `family-proxy` 后，三个接口全部一致；模型、effort、权限和首行以后的所有历史字节不变。前两次隔离失败是测试库准备时重复建表/插入，不能据此声称真实会话损坏。
- 后续真实修正沿用原授权，仅改首行这两个目录值及精确 Remote 条目的两项恢复路径；保留完整修正前备份，不全局替换 `turn_context` 或正文，也不改产品代码或其他配置。单次控制器仍先等所有本机 bot 空闲、顺序停服，确认目标 rollout 没有打开句柄及源/备份/成品完整性后才替换首行，之后写恢复记录并启动原服务。启动后必须是精确新头且原历史字节作为前缀保留，允许后续合法追加；任何修正错误不得报验收成功。
- 旧证据保留在 `~/.local/share/codex-remote/handoffs/2026-12-04-codex2-family-proxy-recovery/`；**新的当前验收入口**为同级 `2026-12-04-codex2-directory-metadata-alignment/`。新 `recovery-verification.json` 的 `phase=codex2_restored_verified` 才表示真实修正与重载验收通过，`waiting_for_global_idle` 只表示等待。接续先读当前单次结果，不重跑两个历史控制器；最终恢复后还需用户真实继续对话确认上下文使用。
- 用户截图的另一个报错是本会话 `codex_apps` MCP 认证握手 `401/token_expired`；本机原始协议日志显示北京时间 09:25:32 失败、09:25:34 重试后 `ready`，无需据此要求手动重新登录。它与 Codex2 旧目录回写分开处理，本轮未改登录凭据。
- 最终实际于北京时间 **09:50:39** 完成，新 daemon PID 快照 `23697`；新目录的单次结果为 `codex2_restored_verified`、`patch_error=null`。用户随后确认全部会话恢复。再次只读核对：原 thread ID、实例 workspace、会话列表 CWD、首行 cwd/roots、原生目录索引及持久恢复两项路径均为 `family-proxy`；首行后的原历史字节完整，四个 gateway 均连接，其他原绑定、受保护配置和加载环境未变。原会话当前 `notLoaded` 是未发起新 turn 的状态，不以状态核对冒充已发送正文的上下文验收；不注入测试消息，也不再重启。最终复核存 `final-live-verification.json`。所有等待/恢复控制器均为一次性任务，后续不要重跑；maimai 本轮未连接或改动。

### 10.10 Codex 源码归位与 Codex2 后续启动失败

- 用户授权把原 lab 中的 Codex 仓迁到 `~/projects/codex`，后续在该目录维护。同文件系统整仓移动后，原 Git/目录 inode、HEAD `fcff6f6317b5`、分支 `experiment/connection-liveness`、remote、tracked diff 和所有新增测试散列一致；没有提交或清理既有 Rust 改动，没有更新上游。
- 扩大旧路径检查后，共修正五个当前源码辅助入口（包含 `live-validation/run_live.py` 这一实际运行副本），统一 `CODEX_LIVENESS_SOURCE_ROOT` 默认新位置；实验当前说明及 family-proxy 的 README/STATUS/交接入口同步。原始日志、历史 manifest/快照和编译产物保留原路径文字；lab 的工具链/V8/缓存继续有效。迁移记录在 family-proxy 的 `docs/evidence/codex-source-relocation-20261204.md`，原件/散列存私有 `2026-12-04-codex-source-relocation/` 交接目录。
- 用户随后反映 Codex2 一直无法恢复。实时核对原 thread `01a2369a-d16b-79a2-bc0a-ed2754469d12` 的原生索引、会话头 cwd/roots 仍全部为 `family-proxy`；该原会话在 10:44 仍完成交接回复。此次没有观察到旧路径回写。
- 新错误是 `wrapper error: prepare private Codex child: install private Codex 0.174.0: signal: killed`。本机版本缓存 10:50:41 已发现 0.174.0，但 releases 仍只有 0.172.0/0.173.0；10:52:37 daemon 预热也报告安装失败。10:57:44 发起的 workspace 实例在 10:57:50 写出上述错误，直到 10:58:28 被 headless 45 秒门槛清理。源码中 wrapper 准备总期限为 5 秒，daemon 预热为 2 分钟，安装内部上限为 3 分钟；现有策略在已发现新版本但安装失败时拒绝启动旧版。已定位为升级安装阻断新实例，下载/安装为何未能及时完成仍需单独取证，不按错误字符串猜测网络根因。
- 10:58:32 审计记录本用户在 Codex2 点击 `/detach`；此后 surface 与恢复记录清空符合该操作。不得把空选择误作历史丢失或擅自写回旧选择；原 thread 仍在。此次只调查，没有强制升级、修改自动更新策略、改配置、向 Codex2 发消息或重启服务，maimai 不动。后续处理应先明确完成托管运行时安装的维护范围，再由当前用户意图决定恢复哪个会话。

### 10.11 0.174.0 安装与 Codex2 原线程恢复（2026-12-04）

- 用户明确授权修复 0.174.0 安装并恢复 Codex2 原 thread，保留上下文、现有配置，maimai 不动；这次授权 supersedes 10.10 所记 `/detach` 后只读调查边界。原生索引和头部仍是 `family-proxy`，此次不再次改历史路径。
- Codex1 的现有 native child 持续使用 0.173.0，因此没有经过新安装；Codex2 新启动的 wrapper 将整个 `EnsureWithEnv` 限在 5 秒，daemon 的 2 分钟预热又短于 npm 的 3 分钟安装期限，父 context 会终止 npm。隔离 Node 24.22.1 / npm 11.19.1 直连官方 registry 的元数据获取实测 11.423 秒，原生 tgz 总长 138086783 字节。系统 PAC 已将 registry.npmjs.org 送至 7893→7891→DIRECT，但服务和 npm 用户配置没有代理环境，npm 不自动采用 PAC，实际直连；隔离下载验证后才可进一步归因。npm 一次调用 164.85 秒退出 0，但可选原生依赖下载失败，未产生 native binary，不能视为安装成功；另有 TLS 超时证据，不能仅据 `signal: killed` 把每次失败归于同一个网络原因。
- 修正为 daemon 拥有长安装、验证、原子发布；wrapper 在原 5 秒内只读选现有已发布版本，不等待更新锁、不重新下载；已知更新版未准备好继续拒绝旧版。daemon 预热总预算 4 分钟，npm 子预算 3 分钟，安装/版本探测可识别 deadline/cancel，探测被中断时不移走原 release。没有改自动更新配置、持久化格式或 thread 内容。
- 当前私有证据目录：`~/.local/share/codex-remote/handoffs/2026-12-04-codex0174-recovery/`。新维护程序必须先核实隔离 native exact-thread resume 和原历史保护，再等本机所有 bot 空闲，顺序操作目标服务；不能重跑历史目录中的单次控制器。`waiting_for_global_idle` 只表示等待，只有新结果中的验收成功 phase 才代表真实部署和恢复完成。

- 后续用户明确要求两套 CLI 都升最新版：官方 registry 即时确认 stable=0.174.0，全局 `~/.npm-global` 从 0.172.0 升至 0.174.0；Remote 私有 runtime 0.174.0 在取得既有 updater 锁后发布，原 release 保留。二者原生程序 SHA-256 一致。仅安装子进程临时使用现有 PAC 指定的 7893 代理，隔离 npm 成功并生成可验证 native 用时 23.75 秒，全局复用该缓存安装用时 2.86 秒；没有写代理或 npm 配置。隔离 native 0.174.0 恢复原 thread 得到 62 turns、cwd=family-proxy、model=gpt-6.1-sol，原 rollout 完整散列未变；临时认证副本已删除。
- 测试：新增用例先 RED 后 GREEN；codexmanaged 整包、managed wrapper/daemon 定向回归通过。全仓 go test 的其余 88 包通过，wrapper 八项 native HTTP fixture 被测试 sandbox 的 osascript 禁令拦住；按真实载体修正仅测试 profile 后七项通过，剩余取消用例的 ps 受 seatbelt 限制，单独在无凭据、环境清空的临时 HOME/XDG 下通过。不是生产代码失败，不解除真实目录写保护来重跑整仓。测试及 CLI 升级后四个保护文件散列、原 daemon PID/启动时间/指纹均未变。

### 10.12 补丁版显式选择（2026-12-04，源码与隔离验证，未部署）

- 用户已批准增加显式候选开关并在隔离环境验证；本轮没有部署、修改现有配置、重启服务或操作 maimai。Codex 补丁仍基于官方 0.174.0；不把较大的 debug 候选视为 release 性能验收通过，也不声称已经解决公司网络的所有异常。
- 已用真实官方/补丁程序复现旧行为：同版私有官方程序优先于配置路径；未来更高 stable 的模拟也会让选择切离补丁。外部补丁文件并未被覆盖，问题在于实际启动哪个程序。
- 新开关为 `CODEX_REMOTE_MANAGED_CODEX_BINARY`，只从调用方传入的进程环境读取。显式绝对路径先经现有 5 秒版本探测与版本格式检查，daemon 预热和自有 managed headless wrapper 都选它，跳过 registry、安装锁和私有 release/cache。空值、相对路径、文件/版本无效、超时或取消都明确失败，不回退官方程序。没有这个变量时保留原自动稳定版策略。Windows 官方 npm shim 沿用现有验证后解析到 native 的规则。
- 这是指定进程及其托管子进程的选择，不是每个 bot 的独立配置，也不是文件内容散列锁定。已经运行的子进程不会因此自动替换；VS Code、standalone 和官方桌面不适用该开关。移除变量后，新启动重新按默认策略选择。
- 测试只能在独立 HOME/CODEX_HOME/XDG/config 的临时源码导出中运行，禁止读取真实凭据、写入运行目录及出站网络；复用构建缓存，不复制缓存。具体步骤见 [实现计划](../superpowers/plans/2026-12-04-managed-codex-override.md)，当前行为以 [远程状态机](../general/remote-surface-state-machine.md) 4.3 节的托管 Codex 条款为准。
- 长期做法：整理复现、日志与最小补丁供官方评估；官方可能采用其他修法或需要时间。跟进官方新版本时先检查是否已修复，再决定删除、调整或重放补丁，重新编译并做相关回归后才考虑替换。当前开关用于维护期间明确选择自有程序，不承担自动移植补丁或部署职责。
- 新用例先 RED 后 GREEN；codexmanaged 28 项通过，原有 loopback 代理测试因本轮禁网用 `-skip` 排除，真实 npm 安装测试按原环境门控跳过。daemon/wrapper 定向回归 17 项通过，含真实补丁程序预热、wrapper 握手和子进程重启；另 1 项真实官方/补丁并存、release 重命名、外置回退程序可执行及移除开关恢复官方选择的测试通过，共 46 项不同顶层用例。真实程序测试本轮未跳过，没有启动模型 turn。独立只读审查未发现阻塞问题；Windows 未实跑，真实服务部署/回滚与网络卡顿疗效仍未验收。
- 私有证据保存在 `~/.local/share/codex-remote/handoffs/2026-12-04-codex0174-explicit-binary/`，不把运行日志、凭据或候选二进制提交到仓库。现有配置、凭据、已安装二进制与原 daemon 身份需在最终保护检查中保持不变；候选仍留在既有实验目录，临时源码和测试 HOME 用完即清理。

### 10.13 最终卡片的缩进代码围栏兼容（源码修复）

- 最终答复中的列表内缩进代码围栏可能在飞书卡片转换时整块丢失；仅补空行不能修复。最终卡片展示层现在将开闭围栏移到行首，只去除外层缩进，保留代码内部的相对缩进、空行和尾随空白。
- 转换局限于 `renderFinalCardMarkdown`，源文规范化及 `FinalSourceBody()` 保留原始内容。代码不改 Codex 协议、回调、路由、消息生命周期或服务配置；规范见[卡片内容语境](../general/feishu-card-content-context-guidelines.md)第 7.3 节。
- 回归覆盖列表路径、Python 相对缩进、tabs、短行/空行、较长围栏、未闭合围栏，以及顶格开围栏配缩进闭围栏；同时检查保留的源文与实际卡片 JSON。新增失败用例先 RED 后 GREEN，既有最终回复、分卡和卡片序列化的定向测试通过。
- 源码修复不自动更新运行服务；实际部署及部署后的真实卡片验收另行授权，不把隔离回归当作线上已生效。

### 10.14 飞书投递健康恢复与 PATCH 诊断

- controller 将 WebSocket 传输状态/错误与出站错误分开保存。当前代次后续消息发送或卡片更新成功清除出站错误，传输也正常时恢复 `connected`；成功读取、reaction/delete 或空操作不作为消息送达的证明。连接验证只更新校验时间，停止中的 worker 不会被成功结果改回在线。
- 出站调用保留解析时的 runtime、worker、generation 和序号；旧代次或较早调用的晚到结果不能覆盖当前健康状态。`LastConnectedAt` 仍只代表真实 WebSocket 连接事件。此变更不重放失败卡片、不重跑命令，不改变会话绑定、队列与卡片 owner/freshness；规范见[远程面状态机](../general/remote-surface-state-machine.md)第 2.4 节及[卡片 UI 状态机](../general/feishu-card-ui-state-machine.md)第 6 节。
- PATCH 日志增加调用关联 ID、精确开始时间、SDK 调用尝试序号、耗时、HTTP 状态、业务码、平台 RequestID/LogID 与结果类别；无响应字段明确未知，不输出凭据、正文或错误响应原文。平台请求头与日志头分别读取，尝试数不等于 SDK 内部 HTTP 次数。
- 新状态回归先 RED 后 GREEN，覆盖失败后成功、真实传输故障、连接事件、并发先后、旧 generation、空操作、连接验证及停止窗口；另用真实 SDK 和随机本地 HTTP/WS 服务验证 `2200 → 成功` 的状态恢复及诊断字段。`2200` 不增加自动重试，既有限流策略与 MCP 通知投影不变。
