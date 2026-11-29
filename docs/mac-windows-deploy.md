# 从 Mac 终端部署 Windows 笔记本

适用于本项目当前的 `192.168.1.2:7070`，更新已有的 `vm-agent` 安装。脚本不会执行锁屏或创建远程桌面会话。升级会短暂重启服务；先在 Safari 中释放远程桌面，结束正在进行的录屏和后台 exec 任务。

## 执行

在 **Mac 自己的终端**运行（不是当前受限 Work 命令环境）：

```bash
cd /Volumes/workspace/project/go-agent-platform
python3 deploy/mac-deploy.py
```

需要 Python 3.9+ 和 Go。脚本优先使用 PATH 中的 Go，也识别本机 `/Volumes/workspace/app/go/bin/go`。无需安装 Python 包。使用临时目录的 Go 编译缓存，不修改全局 Go 设置。

口令自动读取 `~/.config/vm-agent/token-192.168.1.2`，不会打印，不写入候选包、进程参数或部署记录。不要把口令粘贴到聊天里。脚本用原有 HTTP 接口连接这个受信任的局域网目标；不跟随重定向。

请保持终端运行到出现 **部署成功** 或明确的失败/回滚结果，通常 1–5 分钟。无需在运行过程中确认升级。终端输出自动保存到开头显示的 `dist/remote-deploy/terminal-*.txt`，可以直接读取本地日志，无需复制整段 XML。

## 脚本执行内容

1. 检查连接、当前版本和鉴权；存在远程桌面占用、活动录屏或后台任务时停止，不终止这些任务。
2. 从当前工作区构建唯一版本号的 Windows amd64 二进制，包含所有尚未提交的修复。
3. 上传到目标 `%LOCALAPPDATA%\vm-agent\upgrades\<部署编号>`，核对每个文件的 SHA256。
4. 在重启前检查 PowerShell 语法、现有安装布局、计划任务身份；用同一磁盘上的临时文件演练原子替换和恢复。目标不符合预期时停止，并记录 `preflight_failed`。
5. 创建独立的一次性升级计划任务，使用现有 `vm-agent` 任务相同的用户、Interactive 登录类型和运行级别。原 `vm-agent` 计划任务不重新注册。
6. 将旧二进制备份到升级目录的 `previous-vm-agent.exe`，核对 SHA256；保存 current/previous 路径、原二进制摘要、配置摘要和计划任务 XML。
7. 停止服务后，在**原来的物理路径**原子替换可执行文件并重启。current/previous 不切换，防火墙规则不修改，也不修改驱动或锁屏服务。Windows 本机检查新版版本、原口令鉴权、无口令返回 401、页面 SHA256、配置、原计划任务和 junction 未变。
8. Mac 经局域网再次核对版本、页面 SHA256 和 API。通过后写入确认；Windows worker 才记录 `committed`。
9. 升级失败，或本机检查通过后 180 秒内没有收到 Mac 确认，Windows worker 自动尝试把备份二进制恢复到原路径。worker 在计划任务中独立运行，Mac 关闭终端不会直接结束它。

保留物理路径是为了沿用已有的按程序路径放行规则，无需管理员权限修改防火墙。版本以 `/v1/probe` 返回值为准，原 release 文件夹名不会随本次升级改名。此次升级请使用下面的 `--rollback` 回滚；原来的 `deploy/windows/rollback.ps1` 通过切换 previous 工作，不能恢复这次同路径更新。

自动回滚仍依赖 Windows 正常运行和 worker 有执行权限。遇到 `rollback_failed` 或长时间无法连接，查看下面的恢复步骤，不能认定已经恢复。

## 状态和回滚

只读查看上一次尝试的状态：

```bash
python3 deploy/mac-deploy.py --status
```

成功部署后，如使用中发现问题，回滚该次升级：

```bash
python3 deploy/mac-deploy.py --rollback
```

回滚前同样要释放远程桌面、结束录屏和后台任务。不会重设口令或清空 state。Mac 日志/记录位于 `dist/remote-deploy/<版本>/`：

| 文件 | 内容 |
| --- | --- |
| `manifest.json` | 版本、候选文件摘要、页面摘要、旧版版本 |
| `receipt.json` | 目标地址、Windows 暂存路径、独立任务名 |
| `last-status.json` | Mac 预检/上传阶段状态，以及最后观察到的 worker 状态 |

`dist/remote-deploy/last-deployment.json` 指向最近一次尝试；若之后有其他尝试，可用 `--receipt /绝对路径/receipt.json` 指定要查询或回滚的那次。脚本不会自动重试调度、上传或确认等有副作用的请求。响应丢失时先观察状态，不能直接重复启动升级。

若 HTTP 已无法访问，可在 **Windows 笔记本原桌面用户的独立 PowerShell 终端**中恢复，按原任务权限运行。把下方 `<部署编号>` 替换为 Mac `receipt.json` 中 stage 路径的最后一段：

```powershell
$stage = Join-Path $env:LOCALAPPDATA 'vm-agent\upgrades\<部署编号>'
Get-Content -LiteralPath (Join-Path $stage 'status.json')
powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File (Join-Path $stage 'remote-upgrade.ps1') -Mode RunRollback
Get-Content -LiteralPath (Join-Path $stage 'status.json')
```

不要通过 vm-agent 自身的 `/v1/exec` 直接运行 `Run`/`RunRollback`；正常 Mac 流程使用 Schedule/ScheduleRollback 创建独立任务。Windows 诊断文件 `status.json` 和 `snapshot.clixml`、新旧二进制会保留，方便恢复；独立升级任务完成后自行注销。旧脚本在预检失败时可能没有生成远端状态文件；新版 `--status` 会显示本地记录和实际服务版本，不会再只报 404。

## 测试边界

自动部署成功只表示 HTTP、鉴权、版本、页面与配置检查通过。还需 Safari 真机验收：视频和静态画面前台观看各超过 10 分钟；后台回收；真实编码画质；三种显示模式和全屏/滚动后的输入位置；声音与锁屏解锁恢复；断线、重连及资源清理。

离线检查：21 项 Python 测试覆盖上传路径/摘要、占用拒绝、重启间隙、确认响应丢失、外部检查失败后不确认、回滚失败/版本不符、CLIXML 错误解析和状态缺失等。第一次真机尝试在预检阶段因为没有管理员防火墙权限停止，没有重启服务。

同路径更新已于北京时间 2026-11-29 20:52:57 在笔记本部署成功：原任务权限 `Limited`，版本 `0.1.0-dev+remote.20261129125223.a63a9d`，最终状态 `committed`。目标侧的文件替换/恢复临时文件演练、实际替换、双端检查和确认流程通过；真实服务回滚及 Safari 体验验收仍未执行。对应日志为 `dist/remote-deploy/terminal-20261129-125223-c0c6ce.txt`。

开发检查：

```bash
python3 -m unittest discover -s deploy -p test_mac_deploy.py -v
python3 deploy/mac-deploy.py --prepare-only
node test/remoteweb/logic.mjs
```

`--prepare-only` 只在 Mac 构建，不联网。可用 `--bundle /绝对路径/候选版本目录` 部署该包；一个包只允许发起一次部署尝试，状态不明时先查状态。
