"""Offline tests: no TCP listeners or remote operations are used."""
import importlib.util
import json
from email.parser import BytesParser
from email.policy import default
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("mac_deploy", Path(__file__).with_name("mac-deploy.py"))
deploy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deploy)


class FakeClient:
    def __init__(self, states, version="new"):
        self.states = iter(states)
        self.version = version
        self.confirms = 0
        self.lose_confirmation = False

    def read_status(self, stage):
        state = next(self.states)
        if isinstance(state, Exception):
            raise state
        return {"state": state, "message": state}

    def api(self, method, path):
        return {"version": self.version}, {}

    def confirm(self, stage, manifest):
        self.confirms += 1
        if self.lose_confirmation:
            raise deploy.DeployError("lost response")


class DeploymentTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.receipt = {"stage": r"C:\Users\desktop\upgrades\one", "bundle": self.temporary.name}
        self.manifest = {"id": "123", "version": "new", "old_version": "old"}

    def observe(self, client, verification=None, rollback=False):
        with patch.object(deploy.time, "sleep"), patch.object(deploy, "verify", side_effect=verification) as verify:
            result = deploy.observe(client, self.receipt, self.manifest, rollback=rollback)
            return result, verify.call_count

    def test_upload_preserves_windows_unicode_paths_and_binary(self):
        files = [(r"C:\Users\测试 O'Brien\vm-agent\upgrades\one\vm-agent.exe", b"\x00MZ\xff\r\n"),
                 (r"C:\Users\测试 O'Brien\manifest.json", b"{}")]
        raw = b"Content-Type: multipart/form-data; boundary=test-boundary\r\n\r\n" + deploy.multipart(files, "test-boundary")
        parts = list(BytesParser(policy=default).parsebytes(raw).iter_parts())
        self.assertEqual(json.loads(parts[0].get_payload(decode=True)), {"overwrite": False, "mkdir": True})
        for part, (path, data) in zip(parts[1:], files):
            self.assertEqual(part.get_param("name", header="content-disposition"), path)
            self.assertEqual(part.get_payload(decode=True), data)

    def test_upload_rejects_header_injection(self):
        with self.assertRaises(deploy.DeployError):
            deploy.multipart([('C:\\bad"\r\nheader', b"")], "b")

    def test_upload_checksum_mismatch_stops(self):
        client = deploy.Client("http://192.168.1.2:7070", "SECRET")
        body = json.dumps({"ok": True, "result": {"files": [{"path": "C:\\file", "sha256": "wrong"}]}}).encode()
        with patch.object(client, "request", return_value=(200, {}, body)):
            with self.assertRaisesRegex(deploy.DeployError, "SHA256"):
                client.upload([("C:\\file", b"MZ")])

    def test_active_session_blocks_upgrade(self):
        client = FakeClient([])
        with patch.object(client, "api", return_value=({"sessions": [{"state": "active"}]}, {})):
            with self.assertRaisesRegex(deploy.DeployError, "占用"):
                deploy.idle(client)

    def test_worker_restart_gap_then_success(self):
        client = FakeClient(["scheduled", deploy.DeployError("restarting"), "awaiting_commit", "committed"])
        result, checks = self.observe(client)
        self.assertEqual(result["state"], "committed")
        self.assertEqual(client.confirms, 1)
        self.assertEqual(checks, 2)

    def test_lost_commit_response_is_not_retried(self):
        client = FakeClient(["awaiting_commit", "awaiting_commit", "committed"])
        client.lose_confirmation = True
        result, _ = self.observe(client)
        self.assertEqual(result["state"], "committed")
        self.assertEqual(client.confirms, 1)

    def test_failed_external_check_never_confirms_and_reports_rollback(self):
        client = FakeClient(["awaiting_commit", "rolling_back", "rolled_back"], "old")
        with self.assertRaisesRegex(deploy.DeployError, "rolled_back"):
            self.observe(client, verification=deploy.DeployError("wrong page"))
        self.assertEqual(client.confirms, 0)

    def test_rollback_waits_past_old_committed_status(self):
        client = FakeClient(["committed", "scheduled", "rolling_back", "rolled_back"], "old")
        result, checks = self.observe(client, rollback=True)
        self.assertEqual(result["state"], "rolled_back")
        self.assertEqual(checks, 0)
        self.assertEqual(client.confirms, 0)

    def test_rollback_failure_is_not_success(self):
        client = FakeClient(["rolling_back", "rollback_failed"])
        with self.assertRaisesRegex(deploy.DeployError, "rollback_failed"):
            self.observe(client)

    def test_rollback_checks_actual_version(self):
        client = FakeClient(["rolled_back"], "new")
        with self.assertRaisesRegex(deploy.DeployError, "旧版不一致"):
            self.observe(client, rollback=True)

    def test_page_mismatch_blocks_confirmation(self):
        client = deploy.Client("http://192.168.1.2:7070", "SECRET")
        with patch.object(client, "api", return_value=({"version": "new"}, {"X-Agent-Version": "new"})), \
             patch.object(client, "request", return_value=(200, {}, b"stale page")):
            with self.assertRaisesRegex(deploy.DeployError, "页面"):
                deploy.verify(client, {"version": "new", "page_sha256": deploy.digest(b"new page")})

    def test_redirects_are_not_followed(self):
        handler = deploy.NoRedirect()
        self.assertIsNone(handler.redirect_request(None, None, 302, "", {}, "http://other/"))

    def test_target_rejects_userinfo_and_paths(self):
        for target in ("http://user:pass@host", "http://host/path", "http://host?x=1", "file:///tmp/x"):
            with self.assertRaises(deploy.DeployError):
                deploy.Client(target, "SECRET")

    def test_errors_redact_token(self):
        client = deploy.Client("http://192.168.1.2:7070", "SECRET")
        with self.assertRaises(deploy.DeployError) as caught:
            client.decode(401, b'{"ok":false,"error":{"message":"invalid SECRET"}}', "/v1/probe")
        self.assertNotIn("SECRET", str(caught.exception))

    def test_ps_quote_handles_apostrophe(self):
        self.assertEqual(deploy.ps_quote("C:\\O'Brien\\x.ps1"), "'C:\\O''Brien\\x.ps1'")

    def test_clixml_reports_error_without_progress(self):
        raw = '#< CLIXML\n<Objs xmlns="http://schemas.microsoft.com/powershell/2004/04"><Obj S="progress"><MS>module loading</MS></Obj><S S="Error">Permission denied._x000D__x000A_</S><S S="Error">at script.ps1:144_x000D__x000A_</S></Objs>'
        self.assertEqual(deploy.powershell_error(raw), 'Permission denied.\r\nat script.ps1:144')

    def test_missing_legacy_status_reports_actual_version(self):
        client = FakeClient([deploy.APIError(404, 'status file missing')], 'old')
        self.receipt['version'] = 'new'
        status = deploy.deployment_status(client, self.receipt)
        self.assertEqual(status['state'], 'no_remote_status')
        self.assertEqual(status['actual_version'], 'old')
        self.assertEqual(status['requested_version'], 'new')

    def test_preflight_failure_remains_available_when_remote_status_missing(self):
        client = FakeClient([deploy.APIError(404, 'status file missing')], 'old')
        self.receipt['version'] = 'new'
        deploy.local_status(self.receipt, 'preflight_failed', 'Not scheduled')
        status = deploy.deployment_status(client, self.receipt)
        self.assertEqual(status['state'], 'preflight_failed')
        self.assertTrue(status['remote_status_missing'])
        self.assertEqual(status['actual_version'], 'old')

    def test_status_auth_error_is_not_masked_as_missing_file(self):
        client = FakeClient([deploy.APIError(401, 'unauthorized')])
        with self.assertRaises(deploy.APIError):
            deploy.deployment_status(client, self.receipt)

    def test_preflight_failure_does_not_wait_or_confirm(self):
        client = FakeClient(['preflight_failed'])
        with self.assertRaisesRegex(deploy.DeployError, 'preflight_failed'):
            self.observe(client)
        self.assertEqual(client.confirms, 0)

    def test_remote_command_failure_is_readable_and_redacted(self):
        client = deploy.Client('http://192.168.1.2:7070', 'SECRET')
        raw = '#< CLIXML\n<Objs><Obj S="progress">noise</Obj><S S="Error">failed SECRET_x000D__x000A_</S></Objs>'
        with patch.object(client, 'api', return_value=({'exit_code': 1, 'stderr': raw}, {})):
            with self.assertRaises(deploy.RemoteCommandError) as caught:
                client.ps('Get-Date')
        self.assertIn('failed [REDACTED]', str(caught.exception))
        self.assertNotIn('CLIXML', str(caught.exception))


if __name__ == "__main__":
    unittest.main()
