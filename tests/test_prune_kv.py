"""prune_kv caller tests: env parsing, dry-run default in the request
body, --live flips it, token never in output, error paths."""

import io
import json
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent.parent / "tools"))
import prune_kv  # noqa: E402


class FakeResp(io.BytesIO):
    def __enter__(self):
        return self

    def __exit__(self, *a):
        self.close()


def ok_payload(**kw):
    base = {"ok": True, "dry_run": True, "max_age_days": 30, "scanned": 3,
            "candidates": [{"channel": "#old", "last_ts": 1, "count": 4}],
            "deleted": [], "capped": False}
    base.update(kw)
    return base


class PruneKvTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.env = Path(self.tmp.name) / ".env"
        self.env.write_text(
            "# comment\nBOUNCER_API_BASE=https://hub.example/api/bouncer\n"
            "BOUNCER_API_TOKEN='sekret-token'\n")

    def tearDown(self):
        self.tmp.cleanup()

    def run_main(self, argv, payload):
        seen = {}

        def opener(req, timeout=None):
            seen["url"] = req.full_url
            seen["body"] = json.loads(req.data.decode())
            seen["auth"] = req.headers.get("Authorization")
            return FakeResp(json.dumps(payload).encode())

        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            code = prune_kv.main(["--env", str(self.env)] + argv, opener=opener)
        return code, seen, out.getvalue(), err.getvalue()

    def test_dry_run_is_default(self):
        code, seen, out, _ = self.run_main([], ok_payload())
        self.assertEqual(code, 0)
        self.assertEqual(seen["url"], "https://hub.example/api/bouncer/prune")
        self.assertEqual(seen["body"], {"dry_run": True, "max_age_days": 30})
        self.assertIn("candidates=1 [#old(4)]", out)
        self.assertNotIn("sekret-token", out)

    def test_live_flag_flips_dry_run(self):
        code, seen, _, _ = self.run_main(
            ["--live", "--max-age-days", "45"],
            ok_payload(dry_run=False, max_age_days=45, deleted=["#old"]))
        self.assertEqual(code, 0)
        self.assertEqual(seen["body"], {"dry_run": False, "max_age_days": 45})

    def test_missing_token_exits_2_without_calling(self):
        self.env.write_text("BOUNCER_API_BASE=https://hub.example\n")
        opener = mock.Mock(side_effect=AssertionError("must not call"))
        err = io.StringIO()
        with redirect_stderr(err):
            code = prune_kv.main(["--env", str(self.env)], opener=opener)
        self.assertEqual(code, 2)
        self.assertIn("BOUNCER_API_TOKEN missing", err.getvalue())

    def test_not_ok_exits_1(self):
        code, _, _, err = self.run_main([], {"ok": False, "error": "kv unavailable"})
        self.assertEqual(code, 1)
        self.assertIn("kv unavailable", err)

    def test_read_env_missing_file(self):
        self.assertEqual(prune_kv.read_env("/nonexistent/.env"), {})


if __name__ == "__main__":
    unittest.main()
