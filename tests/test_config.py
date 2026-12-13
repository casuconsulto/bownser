import os
import tempfile
from pathlib import Path
import unittest

from bouncer.config import BouncerConfig, load_env_file, parse_bool, parse_int


class TestConfig(unittest.TestCase):
    def test_parse_helpers(self):
        self.assertTrue(parse_bool("true"))
        self.assertTrue(parse_bool("1"))
        self.assertTrue(parse_bool("YES"))
        self.assertFalse(parse_bool("false"))
        self.assertFalse(parse_bool("0"))
        self.assertFalse(parse_bool(None, default=False))
        self.assertTrue(parse_bool(None, default=True))

        self.assertEqual(parse_int("123", 10), 123)
        self.assertEqual(parse_int("invalid", 10), 10)
        self.assertEqual(parse_int(None, 10), 10)

    def test_load_env_file(self):
        content = """
        # Comment line
        IRC_SERVER=chat.freenode.net
        IRC_PORT=6667
        IRC_TLS=false
        IRC_CHANNELS="#chan1, #chan2"
        QUOTED_VAL="some value"
        SINGLE_QUOTED='another value'
        """
        with tempfile.NamedTemporaryFile("w+", delete=False, encoding="utf-8") as f:
            f.write(content)
            temp_path = Path(f.name)

        try:
            data = load_env_file(temp_path)
            self.assertEqual(data.get("IRC_SERVER"), "chat.freenode.net")
            self.assertEqual(data.get("IRC_PORT"), "6667")
            self.assertEqual(data.get("IRC_TLS"), "false")
            self.assertEqual(data.get("QUOTED_VAL"), "some value")
            self.assertEqual(data.get("SINGLE_QUOTED"), "another value")
        finally:
            if temp_path.exists():
                temp_path.unlink()

    def test_config_defaults(self):
        cfg = BouncerConfig()
        self.assertEqual(cfg.irc_server, "irc.libera.chat")
        self.assertEqual(cfg.irc_port, 6697)
        self.assertTrue(cfg.irc_tls)
        self.assertEqual(cfg.ingest_flush_ms, 300)
        self.assertEqual(cfg.outbox_poll_ms, 300)
        self.assertEqual(cfg.irc_send_delay_ms, 700)
        self.assertFalse(cfg.archive_to_drive)

    def test_config_from_env_override(self):
        os.environ["IRC_SERVER"] = "irc.custom.org"
        os.environ["IRC_PORT"] = "7000"
        os.environ["IRC_CHANNELS"] = "#dev,#ops"
        os.environ["BOUNCER_API_BASE"] = "https://custom.api/v1/"
        os.environ["IRC_SEND_DELAY_MS"] = "500"

        try:
            cfg = BouncerConfig.from_env()
            self.assertEqual(cfg.irc_server, "irc.custom.org")
            self.assertEqual(cfg.irc_port, 7000)
            self.assertEqual(cfg.irc_channels, ["#dev", "#ops"])
            self.assertEqual(cfg.bouncer_api_base, "https://custom.api/v1")
            self.assertEqual(cfg.irc_send_delay_ms, 500)
        finally:
            for k in [
                "IRC_SERVER",
                "IRC_PORT",
                "IRC_CHANNELS",
                "BOUNCER_API_BASE",
                "IRC_SEND_DELAY_MS",
            ]:
                os.environ.pop(k, None)


if __name__ == "__main__":
    unittest.main()
