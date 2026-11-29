#!/usr/bin/env python3
"""Build and deploy to the existing Windows laptop; Python 3.9+, no packages.

Run this yourself in the Mac Terminal. --prepare-only performs no networking.
The target's independent worker rolls back unless this client verifies and
confirms the new release. No access token is put in argv, output or the bundle.
"""
import argparse
import base64
import hashlib
import json
import os
import re
from pathlib import Path, PureWindowsPath
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
import xml.etree.ElementTree as ET
from datetime import datetime, timezone

ROOT = Path(__file__).resolve().parents[1]
OUTPUT = ROOT / "dist" / "remote-deploy"
LAST = OUTPUT / "last-deployment.json"
TERMINAL = {"committed", "rolled_back", "rollback_failed", "failed", "preflight_failed"}


class DeployError(Exception):
    pass


class APIError(DeployError):
    def __init__(self, status, message):
        super().__init__(message)
        self.status = status


class RemoteCommandError(DeployError):
    pass


class ConsoleLog:
    def __init__(self, stream, log):
        self.stream = stream
        self.log = log

    def write(self, text):
        self.stream.write(text)
        self.log.write(text)
        self.log.flush()
        return len(text)

    def flush(self):
        self.stream.flush()
        self.log.flush()


def powershell_error(raw):
    """Extract Error-stream strings; omit CLIXML module-loading progress."""
    if "<Objs" not in raw:
        return raw.strip()
    try:
        xml = raw[raw.index("<Objs"):raw.rindex("</Objs>") + len("</Objs>")]
        root = ET.fromstring(xml)
        errors = [element.text or "" for element in root.iter()
                  if element.tag.rsplit("}", 1)[-1] == "S" and element.get("S") == "Error"]
        if errors:
            return re.sub(r"_x([0-9a-fA-F]{4})_", lambda match: chr(int(match[1], 16)), "".join(errors)).strip()
    except (ValueError, ET.ParseError):
        pass
    return raw.strip()


def local_status(receipt, state, message):
    value = {"state": state, "message": message, "version": receipt["version"],
             "source": "Mac", "at": datetime.now(timezone.utc).isoformat()}
    write_json(Path(receipt["bundle"]) / "last-status.json", value)


def deployment_status(client, receipt):
    try:
        return client.read_status(receipt["stage"])
    except APIError as error:
        if error.status != 404:
            raise
    # Old scripts wrote status.json only after scheduling. A missing file is
    # neither deployment success nor proof of rollback. Show the live version.
    path = Path(receipt["bundle"]) / "last-status.json"
    if path.exists():
        value = json.loads(path.read_text(encoding="utf-8"))
        value["remote_status_missing"] = True
    else:
        value = {"state": "no_remote_status", "message": "远端没有生成升级状态文件，通常是预检阶段就已退出；不能据此认定升级或回滚成功。"}
    probe, _ = client.api("GET", "/v1/probe")
    value["actual_version"] = probe["version"]
    value["requested_version"] = receipt["version"]
    return value


def digest(data):
    return hashlib.sha256(data).hexdigest()


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_text(json.dumps(value, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    temporary.replace(path)


def ps_quote(value):
    return "'" + str(value).replace("'", "''") + "'"


def multipart(files, boundary):
    parts = [('--' + boundary + '\r\nContent-Disposition: form-data; name="options"\r\n'
              'Content-Type: application/json\r\n\r\n{"overwrite":false,"mkdir":true}\r\n').encode()]
    for remote, data in files:
        if any(c in remote for c in '\r\n"'):
            raise DeployError("目标路径不能包含换行或双引号")
        escaped = remote.replace('\\', '\\\\')
        header = ('--' + boundary + '\r\nContent-Disposition: form-data; name="' + escaped +
                  '"; filename="payload.bin"\r\nContent-Type: application/octet-stream\r\n\r\n')
        parts.extend((header.encode("utf-8"), data, b"\r\n"))
    parts.append(('--' + boundary + '--\r\n').encode())
    return b"".join(parts)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        # Never forward a deployment bearer token to another origin.
        return None


class Client:
    def __init__(self, target, token):
        parsed = urllib.parse.urlsplit(target)
        if parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username or parsed.password or parsed.query or parsed.fragment or parsed.path not in ("", "/"):
            raise DeployError("--target 必须是 http(s)://主机:端口，不可包含账号、路径或查询参数")
        self.target = target.rstrip("/")
        self.port = parsed.port or (443 if parsed.scheme == "https" else 80)
        self.token = token
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())

    def request(self, method, path, body=None, content_type="application/json", auth=True, timeout=15):
        headers = {"X-Request-Id": "deploy-" + uuid.uuid4().hex,
                   "X-Timeout-Ms": str(max(1000, (timeout - 2) * 1000))}
        if auth:
            headers["Authorization"] = "Bearer " + self.token
        if body is not None:
            headers["Content-Type"] = content_type
        request = urllib.request.Request(self.target + path, data=body, headers=headers, method=method)
        try:
            with self.opener.open(request, timeout=timeout) as response:
                return response.status, response.headers, response.read()
        except urllib.error.HTTPError as error:
            with error:
                return error.code, error.headers, error.read()
        except (OSError, urllib.error.URLError) as error:
            raise DeployError("连接失败: " + str(error)) from error

    def api(self, method, path, data=None, timeout=30):
        body = None if data is None else json.dumps(data).encode("utf-8")
        status, headers, raw = self.request(method, path, body, timeout=timeout)
        return self.decode(status, raw, path), headers

    def decode(self, status, raw, path):
        try:
            response = json.loads(raw)
        except (ValueError, UnicodeDecodeError) as error:
            raise DeployError(f"{path}: HTTP {status}，响应不是 JSON") from error
        if status != 200 or response.get("ok") is not True:
            message = str(response.get("error", {}).get("message", "请求失败")).replace(self.token, "[REDACTED]")
            raise APIError(status, f"{path}: HTTP {status}: {message}")
        return response["result"]

    def ps(self, script, timeout=90):
        command = ("$ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; "
                   "[Console]::OutputEncoding = New-Object Text.UTF8Encoding $false; "
                   "$OutputEncoding = [Console]::OutputEncoding; try { " + script +
                   "; if ((Test-Path variable:LASTEXITCODE) -and $LASTEXITCODE -ne 0) { exit $LASTEXITCODE } "
                   "} catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }")
        encoded = base64.b64encode(command.encode("utf-16-le")).decode("ascii")
        result, _ = self.api("POST", "/v1/exec", {
            "argv": ["powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encoded],
            "output_limit_bytes": 262144,
        }, timeout=timeout)
        if result["exit_code"] != 0 or result.get("truncated"):
            detail = result.get("stderr") or result.get("stdout") or str(result["exit_code"])
            raise RemoteCommandError("Windows 检查失败: " + powershell_error(detail).replace(self.token, "[REDACTED]"))
        return result.get("stdout", "").lstrip("\ufeff").strip()

    def upload(self, files):
        boundary = "vmagent" + uuid.uuid4().hex
        status, _, raw = self.request("POST", "/v1/file/upload", multipart(files, boundary),
                                      "multipart/form-data; boundary=" + boundary, timeout=180)
        result = self.decode(status, raw, "/v1/file/upload")
        actual = {entry["path"].casefold(): entry["sha256"].lower() for entry in result["files"]}
        expected = {path.casefold(): digest(data) for path, data in files}
        if actual != expected:
            raise DeployError("上传文件的远端 SHA256 与本地不一致，尚未启动升级")

    def read_status(self, stage):
        result, _ = self.api("POST", "/v1/file/read", {"path": str(PureWindowsPath(stage) / "status.json")}, timeout=12)
        return json.loads(base64.b64decode(result["content"]).decode("utf-8-sig"))

    def confirm(self, stage, manifest):
        data = json.dumps({"id": manifest["id"], "version": manifest["version"]}).encode()
        self.api("POST", "/v1/file/write", {"path": str(PureWindowsPath(stage) / "commit.json"),
            "content": base64.b64encode(data).decode(), "overwrite": False, "sha256": digest(data)})


def idle(client):
    for endpoint, key, active in (
        ("/v1/remote/sessions", "sessions", lambda item: True),
        ("/v1/exec/jobs", "jobs", lambda item: item["status"] == "running"),
        ("/v1/record/list", "sessions", lambda item: item["status"] in ("recording", "starting", "stopping")),
    ):
        result, _ = client.api("GET", endpoint)
        if any(active(item) for item in (result[key] or [])):
            raise DeployError(f"检测到占用：{endpoint}。请先释放远程桌面/结束后台任务或录屏，再运行部署。")


def verify(client, manifest):
    probe, headers = client.api("GET", "/v1/probe")
    if headers.get("X-Agent-Version") != manifest["version"] or probe["version"] != manifest["version"]:
        raise DeployError("目标尚未运行预期新版")
    code, _, page = client.request("GET", "/remote/", auth=False)
    if code != 200 or digest(page) != manifest["page_sha256"]:
        raise DeployError("目标 /remote/ 页面与本次构建不一致")
    client.api("GET", "/v1/capabilities")
    client.api("GET", "/v1/remote/sessions")
    return probe


def prepare():
    go = shutil.which("go")
    if not go:
        fallback = Path("/Volumes/workspace/app/go/bin/go")
        go = str(fallback) if fallback.is_file() else None
    if not go:
        raise DeployError("找不到 Go，请先将 Go 加入 PATH")
    identity = uuid.uuid4().hex[:12]
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d%H%M%S")
    version = "0.1.0-dev+remote." + stamp + "." + identity[:6]
    bundle = OUTPUT / version
    bundle.mkdir(parents=True)
    print("构建 Windows amd64：" + version, flush=True)
    env = os.environ.copy()
    env.update(GOOS="windows", GOARCH="amd64", CGO_ENABLED="0")
    # The Work runtime may export a read-only GOCACHE. Use a writable cache
    # for this build, without changing the user's global Go configuration.
    env["GOCACHE"] = os.environ.get("VM_AGENT_BUILD_CACHE", str(Path(os.environ.get("TMPDIR", "/tmp")) / "go-agent-platform-cache"))
    result = subprocess.run([go, "build", "-trimpath", "-ldflags",
                    "-H=windowsgui -X github.com/CIPFZ/go-agent-platform/internal/version.Version=" + version,
                    "-o", str(bundle / "vm-agent.exe"), "./cmd/vm-agent"], cwd=ROOT, env=env,
                    capture_output=True, text=True, encoding="utf-8", errors="replace")
    if result.stdout:
        print(result.stdout, end="", flush=True)
    if result.stderr:
        print(result.stderr, end="", file=sys.stderr, flush=True)
    result.check_returncode()
    for name in ("common.ps1", "remote-upgrade.ps1"):
        shutil.copyfile(ROOT / "deploy" / "windows" / name, bundle / name)
    manifest = {"id": identity, "version": version,
                "page_sha256": digest((ROOT / "internal/actions/remote/web/index.html").read_bytes()),
                "files": {name: digest((bundle / name).read_bytes()) for name in ("vm-agent.exe", "common.ps1", "remote-upgrade.ps1")}}
    write_json(bundle / "manifest.json", manifest)
    return bundle, manifest


def observe(client, receipt, manifest, rollback=False):
    deadline = time.monotonic() + 480
    previous = None
    confirmation_attempted = False
    verification_error = None
    while time.monotonic() < deadline:
        try:
            status = client.read_status(receipt["stage"])
        except DeployError:
            # Read-only polling is safe across the expected restart gap.
            time.sleep(3)
            continue
        state = status["state"]
        if state != previous:
            print(f"[{state}] {status.get('message', '')}", flush=True)
            previous = state
            write_json(Path(receipt["bundle"]) / "last-status.json", status)
        if state == "awaiting_commit" and not rollback and not confirmation_attempted:
            try:
                verify(client, manifest)
            except DeployError as error:
                if str(error) != verification_error:
                    print("Mac 验证未通过，暂不确认；Windows 将在超时后自动回滚：" + str(error), flush=True)
                    verification_error = str(error)
            else:
                # A lost write response is ambiguous: never repeat this mutation.
                confirmation_attempted = True
                try:
                    client.confirm(receipt["stage"], manifest)
                    print("Mac 版本、页面、鉴权与 API 检查通过，已发送保留新版的确认。", flush=True)
                except DeployError:
                    print("确认响应丢失，继续只读观察最终状态，不重复写入。", flush=True)
        # A ScheduleRollback response can precede its status write. The old
        # committed state is not evidence that rollback has failed or finished.
        if state == "committed" and rollback:
            time.sleep(3)
            continue
        if state in TERMINAL:
            if state == "committed" and not rollback:
                verify(client, manifest)
                return status
            if state == "rolled_back":
                probe, _ = client.api("GET", "/v1/probe")
                if probe["version"] != manifest["old_version"]:
                    raise DeployError("回滚状态已写入，但远端版本与旧版不一致")
                if rollback:
                    return status
            raise DeployError("部署未完成：" + state + "；" + status.get("message", ""))
        time.sleep(3)
    raise DeployError("等待超时，结果未知。不要重复部署；运行 --status 查看状态。Windows worker 在未收到确认时会尝试回滚。")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--target", default="http://192.168.1.2:7070")
    parser.add_argument("--token-file", type=Path, default=Path.home() / ".config/vm-agent/token-192.168.1.2")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--prepare-only", action="store_true", help="只构建，不连接笔记本")
    mode.add_argument("--status", action="store_true", help="只读查看上次部署状态")
    mode.add_argument("--rollback", action="store_true", help="回滚上次成功部署，保留现有配置")
    parser.add_argument("--bundle", type=Path, help="使用 --prepare-only 已生成的包")
    parser.add_argument("--receipt", type=Path, default=LAST, help="--status/--rollback 使用的部署记录")
    options = parser.parse_args()
    token = ""
    receipt = None
    phase = None
    try:
        if options.prepare_only:
            bundle, _ = prepare()
            print("已准备（尚未部署）：" + str(bundle))
            return 0
        token = options.token_file.read_text(encoding="utf-8-sig").strip()
        if not token or any(c in token for c in "\r\n"):
            raise DeployError("本机口令文件为空或包含换行")
        client = Client(options.target, token)
        if options.status or options.rollback:
            receipt = json.loads(options.receipt.read_text(encoding="utf-8"))
            if receipt["target"] != client.target:
                raise DeployError("目标与上次部署记录不一致")
            manifest = json.loads((Path(receipt["bundle"]) / "manifest.json").read_text(encoding="utf-8"))
            status = deployment_status(client, receipt)
            if options.status:
                print(json.dumps(status, indent=2, ensure_ascii=False))
                return 0
            if status["state"] != "committed":
                raise DeployError("只有上次状态为 committed 的部署可以手动回滚")
            idle(client)
            script = str(PureWindowsPath(receipt["stage"]) / "remote-upgrade.ps1")
            try:
                client.ps("& " + ps_quote(script) + " -Mode ScheduleRollback")
            except RemoteCommandError:
                raise
            except DeployError as error:
                print("回滚调度未确认，将先观察状态：" + str(error), flush=True)
            # Do not mistake the preceding committed state for rollback completion.
            print("等待独立回滚任务启动……", flush=True)
            time.sleep(10)
            observe(client, receipt, manifest, rollback=True)
            print("回滚成功：" + manifest["old_version"])
            return 0

        print("检查笔记本连接、鉴权和占用……", flush=True)
        probe, headers = client.api("GET", "/v1/probe")
        if probe.get("platform") != "windows":
            raise DeployError("目标不是 Windows")
        if headers.get("X-Agent-Version") != probe["version"]:
            raise DeployError("目标版本头与 probe 不一致")
        idle(client)
        # Do this once, not in a polling loop (invalid requests are rate limited).
        code, _, _ = client.request("GET", "/v1/probe", auth=False)
        if code != 401:
            raise DeployError("目标没有按预期拒绝无口令请求")
        if options.bundle:
            bundle = options.bundle.resolve()
            manifest = json.loads((bundle / "manifest.json").read_text(encoding="utf-8"))
        else:
            bundle, manifest = prepare()
        for name, checksum in manifest["files"].items():
            if name not in ("vm-agent.exe", "common.ps1", "remote-upgrade.ps1") or digest((bundle / name).read_bytes()) != checksum:
                raise DeployError("本地部署包校验失败：" + name)
        if (bundle / "receipt.json").exists():
            raise DeployError("这个包已经尝试过部署，请先查看 --status；新部署请不要传入旧 --bundle")
        manifest.update(old_version=probe["version"], port=client.port)
        write_json(bundle / "manifest.json", manifest)
        root = json.loads(client.ps("@{root=(Join-Path $env:LOCALAPPDATA 'vm-agent')} | ConvertTo-Json -Compress"))["root"]
        stage = str(PureWindowsPath(root) / "upgrades" / manifest["id"])
        receipt = {"target": client.target, "stage": stage, "bundle": str(bundle), "version": manifest["version"],
                   "worker": "vm-agent-upgrade-" + manifest["id"]}
        write_json(bundle / "receipt.json", receipt)
        write_json(LAST, receipt)
        phase = 'uploading'
        local_status(receipt, phase, '尚未启动升级，正在上传候选文件。')
        print("上传并校验新版本（口令不会写入部署包或日志）……", flush=True)
        names = ("common.ps1", "remote-upgrade.ps1", "manifest.json", "vm-agent.exe")
        client.upload([(str(PureWindowsPath(stage) / name), (bundle / name).read_bytes()) for name in names])
        script = str(PureWindowsPath(stage) / "remote-upgrade.ps1")
        phase = 'preflight'
        local_status(receipt, phase, '候选文件上传校验通过，正在预检，尚未启动升级。')
        inspection = json.loads(client.ps("& " + ps_quote(script) + " -Mode Inspect"))
        print("升级前检查通过，保留计划任务权限：" + inspection["run_level"], flush=True)
        print("部署方式：保留现有程序路径；不修改防火墙、原计划任务和配置。", flush=True)
        print("启动独立升级任务；请保持终端运行，预计 1–5 分钟。", flush=True)
        phase = 'schedule_requested'
        local_status(receipt, phase, '正在请求独立升级任务；若响应丢失，需查询远端状态。')
        try:
            client.ps("& " + ps_quote(script) + " -Mode Schedule")
        except RemoteCommandError:
            raise
        except DeployError as error:
            print("调度响应未确认，先观察状态，不重复启动：" + str(error), flush=True)
        observe(client, receipt, manifest)
        print("\n部署成功：" + manifest["version"])
        print("Safari 打开/刷新：" + client.target + "/remote/")
        print("通过：新版版本、原口令鉴权、未鉴权拒绝、页面 SHA256、配置与计划任务保持。")
        print("待真机验收：观看超过 10 分钟、后台回收、画质/输入、声音/锁屏和断线恢复。")
        print("部署记录：" + str(bundle / "receipt.json"))
        return 0
    except (DeployError, OSError, ValueError, KeyError, subprocess.CalledProcessError) as error:
        message = str(error)
        if token:
            message = message.replace(token, "[REDACTED]")
        if receipt and phase in ('uploading', 'preflight'):
            local_status(receipt, 'preflight_failed', message + '；尚未启动升级任务。')
        print("\n未确认部署成功：" + message, file=sys.stderr, flush=True)
        print("查看状态：python3 deploy/mac-deploy.py --status", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("\n已停止等待。若升级已启动，未收到确认的 Windows worker 会尝试自动回滚；请稍后查看 --status。", file=sys.stderr)
        return 130


if __name__ == "__main__":
    OUTPUT.mkdir(parents=True, exist_ok=True)
    log_path = OUTPUT / ("terminal-" + datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S") + "-" + uuid.uuid4().hex[:6] + ".txt")
    descriptor = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    original_stdout, original_stderr = sys.stdout, sys.stderr
    with os.fdopen(descriptor, "w", encoding="utf-8") as log:
        try:
            sys.stdout, sys.stderr = ConsoleLog(original_stdout, log), ConsoleLog(original_stderr, log)
            print("执行日志：" + str(log_path), flush=True)
            exit_code = main()
        finally:
            sys.stdout, sys.stderr = original_stdout, original_stderr
    sys.exit(exit_code)
