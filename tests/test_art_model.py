import json
import tempfile
import unittest
from pathlib import Path

from bouncer.art_model import (
    FEATURE_NAMES,
    ArtModel,
    ShadowLogger,
    extract_features,
    load_default_model,
)


G_ROWS = [
    "ggggggggggggggggggggggggggg",
    "ggggggggggggggggggggggggggg",
    "g",
    "g",
    "ggggggggggggggggggggggggggg",
    "ggggggggggggggggggggggggggg",
    " g",
    " g",
    " g",
    " g",
    "ggggggggggggggggggggggggggg",
    "ggggggggggggggggggggggggggg",
]

CHAT = [
    "that deploy finally went through",
    "nice, did the token verify live?",
    "yep, and the badge shows on canonical",
    "cool, i will poke at it after lunch",
]


class TestArtModelFeatures(unittest.TestCase):
    def test_feature_vector_is_stable_and_complete(self):
        features = extract_features(G_ROWS)
        self.assertEqual(list(features), FEATURE_NAMES)
        self.assertTrue(all(isinstance(v, float) for v in features.values()))
        self.assertGreater(features["repetition_line_ratio"], 0.9)
        self.assertGreater(features["dominant_char_ratio"], 0.9)

        chat = extract_features(CHAT)
        self.assertGreater(chat["wordlike_token_ratio"], 0.6)
        self.assertLess(chat["repetition_line_ratio"], 0.1)

    def test_empty_and_single_line_features_do_not_crash(self):
        self.assertEqual(set(extract_features([])), set(FEATURE_NAMES))
        self.assertEqual(set(extract_features(["hello there"])), set(FEATURE_NAMES))

    def test_fixed_weights_are_deterministic(self):
        weights = {
            "version": 1,
            "threshold": 0.5,
            "intercept": -0.25,
            "feature_names": FEATURE_NAMES,
            "means": [0.0] * len(FEATURE_NAMES),
            "scales": [1.0] * len(FEATURE_NAMES),
            "weights": [0.01 * (i + 1) for i in range(len(FEATURE_NAMES))],
        }
        model = ArtModel.from_dict(weights)
        self.assertEqual(model.score(G_ROWS), model.score(G_ROWS))
        self.assertTrue(0.0 <= model.score(G_ROWS) <= 1.0)

    def test_default_model_scores_g_rows_art_and_chat_as_chat(self):
        model = load_default_model()
        self.assertGreaterEqual(model.score(G_ROWS), model.threshold)
        self.assertLess(model.score(CHAT), model.threshold)


class TestShadowLogger(unittest.TestCase):
    def test_writes_jsonl_and_rotates_at_cap(self):
        with tempfile.TemporaryDirectory() as td:
            path = Path(td) / "shadow.ndjson"
            logger = ShadowLogger(path, max_bytes=500)
            record = {
                "ts": 123.0,
                "channel": "#chan",
                "nick": "alice",
                "rule_is_art": False,
                "rule_reason": "normal_text",
                "model_score": 0.1,
                "model_is_art": False,
                "agree": True,
                "lines": ["x" * 200],
            }
            for _ in range(5):
                logger.write(record)
            self.assertTrue(path.exists())
            self.assertTrue(Path(str(path) + ".1").exists())
            lines = path.read_text(encoding="utf-8").splitlines()
            self.assertTrue(lines)
            self.assertEqual(json.loads(lines[-1])["nick"], "alice")
            self.assertLessEqual(path.stat().st_size, 500)


if __name__ == "__main__":
    unittest.main()
