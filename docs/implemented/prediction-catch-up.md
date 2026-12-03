# 旧会话下一句建议 catch_up

> Type: `implemented`
> Updated: `2026-12-04`
> Summary: 按官方桌面 catch_up 补取已有会话建议，限定显式选择入口并隔离测试。

源码已实现。以下保留源码交付时批准的设计、执行范围和验证边界；后续本机部署状态以 [交接第 10.8 节](./session-handoff.md#108-本机-catch_up-单次部署已授权等待本条会话结束后空闲切换) 及其中的单次验证记录为准。

**Goal:** 用户明确选回已有会话后，在原上下文仍有效时按官方规则补取下一句建议。

**Architecture:** orchestrator 记录显式选择意图并沿用现有建议卡与失效门禁；wrapper 私有准备请求核实原生历史，使用官方 catch_up 配置和原生 sample。缓存仅在内存中，不改运行配置和持久化格式。

**Tech Stack:** Go、现有 relay command/event、官方 Codex 原生 RPC。

**Spec:** 本文件的“设计依据与边界”。实现后当前合同同步到 [远程面状态机](../general/remote-surface-state-machine.md#419-predictions-是绑定原上下文的易失建议不是新的执行队列) 与 [relay 协议](../general/relay-protocol-spec.md#5432-predictions-旁路采样合同)。

## 设计依据与边界

- 用户已批准按官方桌面 `catch_up` 保守实现；附件、新会话建议、账号设置同步和 Codex2 的卡顿修复均不在本任务范围。
- 依据本机 OpenAI 签名的 production 桌面版 `26.1123.92249`：`dlg1`/`vdpW` 检查已有会话及历史 ready/resumed、非运行中、无明确自动任务标记；`ZZJ2` 使用 `catch_up` 和可取消的官方延迟；后端按 host/thread/latestTurn 缓存，分别使用 live/catch_up 采样率。
- 只由显式选择旧 thread 记录补取意图。自动重连、服务恢复、`/status`、空白新会话不自行产生新意图；显式选择需要启动托管实例时，等待该选择实际恢复后再准备。
- 现有目录刷新不含可靠源轮次。wrapper 使用独立关联 ID 的私有 metadata resume 与有界 `thread/turns/list` 核实目标、最新轮次与非运行状态；缺失、失败、过期或无法确认就返回空结果，不发送普通 turn，也不复用会启动任务的普通 resume 路径。
- 保留官方 prompt/schema、模型、effort、开关、采样和 moderation；catch_up 使用 `catch_up_sample_rate`（官方缺省为 1），可选延迟来自同 principal bootstrap 的 config `2158536.catch_up_delay_ms`，不自设等待/重试策略。
- 新增显式 catch_up 能力声明，旧 wrapper 不接收新模式；省略模式的旧 request 仍按 live 处理。catch_up 可先不携带源轮次，准备成功后由原生历史冻结，结果必须带回该 ID。
- 同 principal/thread/源轮次缓存结果（包括空结果），重入不重复采样；新轮次和身份/偏好失效清理缓存，取消中的准备不复活。飞书对已展示的同源 catch_up 做内存去重，避免反复切换刷卡。
- 保留用户/surface/instance/thread/command 绑定及现有输入、队列、待回答、Goal 和 staged 输入门禁；A→B→A 后旧 A 结果不能复活。只有显式发送建议才进入执行队列。
- 不部署、不重启、不更改配置、网络或当前业务选择。代码和记录只在既有开发分支；保留 LOCAL-ONLY 的 AGENTS 改动。

## Global Constraints

- 测试清除继承 override/凭据/代理，使用临时 HOME/XDG/Codex/Claude/config/state；复用现有 Go 缓存，低优先级、限制并发。
- macOS sandbox 拒绝写入真实配置/状态/服务目录，拒绝服务控制和连接已在监听的业务端口；先以测试专用文件/端口证明保护生效，再执行 Go 测试。
- 前后比对受保护文件散列、运行二进制和 daemon PID/启动时间。提交 hook 清除全部 Git 本地环境变量后执行原 hook；不绕过检查。

## Review Focus

- 历史读取失败或缺失源轮次时不能猜测；由 wrapper 真实准备链测试。
- A→B→A、输入抢先到达、迟到结果和异步托管恢复不得跨上下文展示；由 orchestrator 行为测试。
- 旧 wrapper、未知模式、官方 catch_up 采样为零不能退回 live；由协议和 wrapper 测试。
- 延迟可取消，同源缓存包括空结果且账号失效清空；由 wrapper 生命周期测试。
- 现有 live、建议采用/编辑/显式发送与旧卡拒绝行为不回归；由现有相关测试和 guardrail 审计。

## Task 1: 协议与 wrapper 准备

**Files:** `internal/core/agentproto/{prediction,wire,backend}.go`、`internal/app/wrapper/{backend_runtime,backend_prediction,prediction_config,prediction_controls}.go` 及对应新增 catch_up helper/tests。

**Interfaces:** additive `PredictionCommand.GenerationTrigger` 与 `Capabilities.ThreadPredictionCatchUp`；`catch_up` request 的源轮次由 wrapper 私有历史读取冻结，result 复用现有 `SourceTurnID`。

- [x] 写协议兼容、官方采样率/延迟、真实准备链源校验、缓存和取消测试，隔离运行观察 RED。
- [x] 实现最小模式分流、权威历史读取、官方可选延迟及内存缓存，隔离运行观察 GREEN。
- [x] 跑 wrapper/adapter/agentproto 相关回归。

## Task 2: 选择、结果绑定与收口

**Files:** `internal/core/orchestrator/service{,_prediction,_surface_thread_attach,_target_picker}.go`、新增 catch_up helper/tests，以及 canonical docs、交接和索引。

**Interfaces:** 显式旧会话选择意图 → 私有 catch_up request；只有当前 command/route 的 result 能绑定源轮次并进入原建议卡。

- [x] 写显式选择、托管恢复、旧 wrapper、A→B→A、新输入/附件/队列及非选择入口测试，隔离运行观察 RED。
- [x] 实现内存意图和结果去重，沿用现有取消与交互门禁，隔离运行观察 GREEN。
- [x] 运行相关组件测试及隔离全套检查，披露实际失败；独立审查并运行两份状态机 guardrail。
- 提交收口：同步当前合同、交接和验证记录，真实 pre-commit 与 safe-push 的结果以最终 Git 状态及私有发布记录为准；保留原 AGENTS 改动，不部署。

## 执行记录

- 初始 HEAD：`6dee9e53`，仅 AGENTS 六行 LOCAL-ONLY 改动；Codex2 的修复在另一项目进行。
- 隔离自检首次发现 macOS `/var` 临时路径需转为物理路径；仅测试哨兵受影响。修正后写保护、受保护测试端口拒绝和测试专用端口可达均验证通过，尚未写产品代码。
- 协议新增字段/能力先 RED 后 GREEN；orchestrator 新增行为先 RED 后 GREEN，完整 orchestrator 与 agentproto 包通过。wrapper 由独立实现者在独立文件范围内按相同隔离 runner 验证。
- Ruling: 原生源查询采用 `thread/turns/list limit:1`，不读全量历史。依据是已安装桌面的实际调用及当前托管 CLI `0.173.0` 在隔离环境生成的 schema；不支持时跳过补取，不引入全量读取 fallback。
- 独立复核发现并修正：真实统一选择卡和确认接管的入口覆盖、当前用户变化时拒绝结果、官方自动任务 trigger 前缀，以及回调缺少操作者时不借用旧用户。各项先以行为测试观察 RED，修正后 GREEN；最终只读复核无 Critical/Important 遗留。

## 验证结果与边界

- 全部通过同一低优先级、限并发的隔离 runner；真实配置、服务目录与既有业务端口保护持续启用，未运行 live app-server 或发送飞书测试消息。
- 协议、wrapper catch_up/未知模式回归和完整 `TestPrediction`、orchestrator 建议及选择卡回归通过。原生查询链使用真实 wrapper RPC 路径与测试 frame 响应；另用当前 CLI 生成的协议 schema 核对字段，不冒充真实飞书端到端验收。
- `go test -p 1 -parallel 1 -count=1 ./...`：88 包通过，wrapper 包仅 `TestMacOSPredictionHTTPCancellationStopsOwnedHelper` 失败，原因是沙箱拒绝执行测试使用的 setuid `/bin/ps`（`operation not permitted`）。独立最小命令在同一沙箱也被拒绝；保留隔离，不把完整套件写成全绿，不修改无关测试。
- remote surface 与 Feishu UI guardrail 已审计：普通输入不等待补取，原恢复超时和退出动作保留，旧卡无操作权，采用仍只打开编辑表单、发送必须显式确认；无新增未决产品取舍。
- 私有证据位于 `~/.local/share/codex-remote/handoffs/2026-12-04-prediction-catch-up/`，含 RED/GREEN、完整测试日志、沙箱自检、运行资产前后比对及提交/推送结果。当前运行版仍以交接第 10 节为准，本次不部署。
