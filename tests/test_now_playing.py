import unittest

from bouncer.now_playing import format_np, parse_np_command


class TestParseNpCommand(unittest.TestCase):
    def test_bare(self):
        self.assertIs(parse_np_command("/np"), False)
        self.assertIs(parse_np_command("/np   "), False)
        self.assertIs(parse_np_command("  /np  "), False)

    def test_truthy_args(self):
        for arg in ("true", "1", "yes", "y", "on", "link", "TRUE", "Yes"):
            self.assertIs(parse_np_command(f"/np {arg}"), True, arg)

    def test_falsy_args(self):
        for arg in ("false", "0", "no", "n", "off", "maybe"):
            self.assertIs(parse_np_command(f"/np {arg}"), False, arg)

    def test_not_a_command(self):
        for text in ("", "np", "/npr", "/npfoo", "hello /np", "/np true extra"):
            # "/np true extra" is not a bare truthy arg; it parses as
            # an /np command with a non-truthy argument, so False.
            if text == "/np true extra":
                self.assertIs(parse_np_command(text), False)
            else:
                self.assertIsNone(parse_np_command(text), text)


class TestFormatNp(unittest.TestCase):
    # real endpoint shape, verified live dec 9: track nested under
    # "track", listen_url a relative path, stale flag at top level.
    PLAYING = {
        "ok": True,
        "is_playing": True,
        "stale": False,
        "track": {
            "track_id": "yin:soundcloud-non-album-tracks-02-hal-dll",
            "title": "hal.dll",
            "artist": "yung innanet",
            "listen_url": "/listen/yin:soundcloud-non-album-tracks-02-hal-dll/",
        },
    }

    def test_bare_line(self):
        self.assertEqual(
            format_np(self.PLAYING, False),
            "♪ NP: hal.dll - yung innanet",
        )

    def test_with_link(self):
        # relative listen_url gets the tunes base prepended
        self.assertEqual(
            format_np(self.PLAYING, True),
            "♪ NP: hal.dll - yung innanet | https://tunes.casuconsulto.click/listen/yin:soundcloud-non-album-tracks-02-hal-dll/",
        )

    def test_short_url_wins(self):
        data = {
            "is_playing": True,
            "stale": False,
            "track": dict(
                self.PLAYING["track"],
                short_url="/listen/9f2c1a7e-0000-5000-8000-000000000000/",
            ),
        }
        self.assertEqual(
            format_np(data, True),
            "♪ NP: hal.dll - yung innanet | https://tunes.casuconsulto.click/listen/9f2c1a7e-0000-5000-8000-000000000000/",
        )

    def test_short_url_null_falls_back(self):
        data = {
            "is_playing": True,
            "stale": False,
            "track": dict(self.PLAYING["track"], short_url=None),
        }
        self.assertEqual(
            format_np(data, True),
            "♪ NP: hal.dll - yung innanet | https://tunes.casuconsulto.click/listen/yin:soundcloud-non-album-tracks-02-hal-dll/",
        )

    def test_absolute_link_kept(self):
        data = {
            "is_playing": True,
            "stale": False,
            "track": dict(
                self.PLAYING["track"],
                listen_url="https://tunes.casuconsulto.click/listen/abc/",
            ),
        }
        self.assertEqual(
            format_np(data, True),
            "♪ NP: hal.dll - yung innanet | https://tunes.casuconsulto.click/listen/abc/",
        )

    def test_no_artist(self):
        data = {
            "is_playing": True,
            "stale": False,
            "track": dict(self.PLAYING["track"], artist=""),
        }
        self.assertEqual(format_np(data, False), "♪ NP: hal.dll")

    def test_no_link_when_missing(self):
        data = {
            "is_playing": True,
            "stale": False,
            "track": dict(self.PLAYING["track"], listen_url=None),
        }
        self.assertEqual(
            format_np(data, True), "♪ NP: hal.dll - yung innanet"
        )

    def test_silent_cases(self):
        self.assertIsNone(format_np(None, False))
        self.assertIsNone(format_np({}, False))
        self.assertIsNone(
            format_np({"is_playing": False, "track": self.PLAYING["track"]}, False)
        )
        self.assertIsNone(
            format_np(
                {"is_playing": True, "stale": True, "track": self.PLAYING["track"]},
                False,
            )
        )
        self.assertIsNone(
            format_np({"is_playing": True, "stale": False, "track": None}, False)
        )
        self.assertIsNone(
            format_np(
                {
                    "is_playing": True,
                    "stale": False,
                    "track": dict(self.PLAYING["track"], title=""),
                },
                False,
            )
        )
        self.assertIsNone(format_np("not a dict", False))


if __name__ == "__main__":
    unittest.main()
