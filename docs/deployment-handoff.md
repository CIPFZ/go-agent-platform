# 部署与 Safari 回归接续记录

本轮完整修改清单、用户最新的 4K/1080p 画质反馈、证据边界及全部遗留验收项已统一整理到 [2026-11-29 交接文档](remote-desktop-handoff-2026-11-29.md)。接续工作优先阅读该文档。

更新时间：2026-11-29。用户已明确授权部署、独占使用 Windows 笔记本并完成所有待测项，且已表示在应用中选择了完整访问。不需要重复索取部署授权。

## 当前状态

- 本地 main 基线：`6627fca4dfe30c8e645ab990c0c8117c0c17d895`。
- 工作区修复尚未提交，已由用户在 Mac 终端执行脚本部署成功。不要覆盖现有改动。
- 目标为 `http://192.168.1.2:7070`；现有口令的本机文件：`~/.config/vm-agent/token-192.168.1.2`。只在请求头中使用，不打印或提交口令。
- 当前已确认部署版本为 `0.1.0-dev+remote.20261129125223.a63a9d`，于北京时间 2026-11-29 20:52:57 写入 `committed`。证据为本机终端日志和 worker 状态文件；不是当前受限 Work 环境直接请求所得。
- 用户实际用 Safari，不要以 Chrome 测试替代 Safari 验收。
- 当前部署记录在 `dist/remote-deploy/0.1.0-dev+remote.20261129125223.a63a9d/receipt.json`，终端日志为 `dist/remote-deploy/terminal-20261129-125223-c0c6ce.txt`。早期 `.1` zip 已过时，不用于本轮升级或回滚。

## 已完成

- 观看保活：control 通道 `viewing` 单独更新观看时间；前台播放远程画面时不因缺少键鼠输入而释放，后台/暂停时停止保活。统计消息不续期，保活不计入键鼠事件。
- 显示：清晰优先、适应窗口、1:1 像素；按 DPR 换算显示尺寸；新增 30 帧 16 Mbps 档位。
- 音频：锁屏采集失败后等待解锁，重试原会话音轨；补充取消和管道关闭。
- Go 观看/音频测试及 race 通过；使用虚拟时钟验证连续观看 21 分钟及停止观看后的回收。
- 前端逻辑 30 组几何/倍率与输入坐标检查通过。Windows amd64、Linux amd64/arm64 构建以及静态检查通过。
- 已通过原生 UI 在 Safari 27.2 运行本地 Canvas 视频测试：播放、三种显示模式尺寸与坐标、前台保活、暂停停止、后台 8 秒无保活、返回恢复均通过。
- Safari 当前测试窗口 DPR=1，2560×1600 缩到 1080×675（42.2%）。这说明单改高分屏放大不能解决全部清晰度问题；空间不足时清晰优先仍缩小，1:1 避免缩放但需滚动。真实视频的编码失真尚未验证。
- Safari 本地测试页已关闭。部署脚本已在笔记本执行：原计划任务为 Limited；同路径替换、旧版备份、原口令、版本、页面 SHA256、配置与计划任务检查通过。没有改变防火墙、驱动和锁屏服务。

## 当前阻塞的精确证据

用户表示已切换完整访问后，同一会话通过 exec 请求 probe、remote/sessions 仍立即返回 `Operation not permitted`。
随后用工具正式的 `require_escalated` 入口做不带凭据的只读响应头检查，策略在执行前拒绝：

```text
GranularApprovalConfig {
  sandbox_approval: false,
  rules: false,
  skill_approval: false,
  request_permissions: false,
  mcp_elicitations: true
}
```

用户级 `~/.codex/config.toml` 已是 `sandbox_mode = "danger-full-access"`、`approval_policy = "never"`，但当前任务有效权限与其不同。需要新的有效运行权限，不能假装已放通，也不能通过 UI 终端等绕过被拒绝的操作。

## 部署过程与后续验收

2026-11-29：用户先在 Mac 原生终端确认 `192.168.1.2:7070/v1/probe` 连通，返回预期的 401 和旧版 `0.1.0-dev+6627fca`。Work 命令受限，但用户直接运行的固定部署脚本可以连接。完整使用/恢复说明见 [mac-windows-deploy.md](mac-windows-deploy.md)。

首次用户执行（部署编号 `e3a083b96d94`）在预检阶段因无管理员防火墙权限退出，没有重启服务。随后修复为同路径原子替换、旧二进制备份；补充了预检状态、404 处理、可读错误和本地日志。第二次执行（`a63a9d53dd62`）已通过 `scheduled → awaiting_commit → committed`，Mac 外部检查通过并确认新版。回滚功能有备份和离线检查，但尚未在这次真实服务上执行实际回滚。

1. 只读 probe、remote/sessions，核对版本、锁屏、占用状态；会弹窗/点击的测试前再查前台窗口和资源占用。
2. 本轮部署已经完成，无需再次构建或重启；需要回滚时用 `python3 deploy/mac-deploy.py --rollback`，不要用切换 previous 的旧回滚脚本。
3. 保留部署目录中的 `previous-vm-agent.exe` 和 `snapshot.clixml`；本轮未修改 current/previous 指向和防火墙。
4. 刷新 Safari 远程页面并连接，验证保活、画质、键鼠与声音。部署成功不代表这些真机验收已经通过。
5. 实际前台观看视频/静态页面超过默认 10 分钟；隐藏页面超过空闲时长应回收。模拟时钟测试不能替代这项真机验收。
6. 锁屏连接、音频初次失败后解锁、同一会话声音恢复，以及此前锁屏助手限制的回归。执行锁屏前确保已有合法解锁方式或用户能解锁，避免把设备留在无法使用的状态。
7. 条件允许时补亮屏与 GDI 路径回归；不为测试随意卸载现有驱动。结束时释放会话并清理临时进程/窗口。
8. 更新设计文档中的实测结果，走分支/PR，由用户合并。

Safari 本地测试生成命令：`node test/remoteweb/make-fixture.mjs`。逻辑测试：`node test/remoteweb/logic.mjs`。如默认 Go 缓存目录不可写，可用 `GOCACHE=/tmp/go-agent-platform-cache`；这不能解决网络权限问题。
