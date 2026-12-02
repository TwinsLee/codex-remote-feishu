# 队列与 Steer 诊断日志

> Type: `implemented`
> Updated: `2026-12-02`
> Summary: 将既有诊断构建的八处队列与 steer 日志纳入源码，供升级时保留现场排障能力。

## 日志范围

编排层通过标准日志输出以下事件，关联队列项、飞书消息和 Codex thread/turn：

| 前缀 | 含义 |
| --- | --- |
| `diag queue.enqueue` | 已入队，记录队列项 ID、来源消息 ID 和位置 |
| `diag steer.skip` | 缺少 surface、实例、活动 turn，处于 compact，或分发参数无效 |
| `diag steer.dispatch` | 进入分发方法，记录目标 thread/turn 和候选数量 |
| `diag steer.sent` | 已组装非空输入，即将绑定 pending steer 并生成下发命令 |

`steer.sent` 不是 Codex 已接收或执行的确认；仍需关联后续命令和协议回执。日志不记录消息正文或附件内容，不改变入队、目标选择或 steer 的执行逻辑。

## 部署边界

本改动仅保留程序内日志。独立的卡顿监控、现场快照与网络抓包由各主机现有服务负责；替换二进制时应保留这些服务、启动环境和配置。

## 验证

使用既有队列、steer、附件、命令及卡片回归测试。恢复诊断代码时，额外对比移除日志调用后的函数语法树，确认日志之外的执行逻辑与基线一致。
