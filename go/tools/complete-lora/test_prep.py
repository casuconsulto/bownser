#!/usr/bin/env python3
"""synthetic-only tests for prep.py + train_lora.py --dry-run.

no real corpus anywhere near this file: every doc is generated
by prep.synthetic_docs or written inline as obvious fakes.
run: python3 -m unittest test_prep -v   (from this dir)
"""

import json
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import prep  # noqa: E402


class TestPrep(unittest.TestCase):
    def run_prep(self, tmp, *extra):
        out = os.path.join(tmp, "data")
        rc = prep.main(["--out", out, *extra])
        self.assertEqual(rc, 0)
        rows = {}
        for name in ("train", "plain", "holdout"):
            with open(os.path.join(out, name + ".jsonl")) as f:
                rows[name] = [json.loads(line) for line in f if line.strip()]
        return rows

    def test_synthetic_counts_and_holdout_disjoint(self):
        with tempfile.TemporaryDirectory() as tmp:
            rows = self.run_prep(tmp, "--synthetic", "300")
            self.assertEqual(len(rows["plain"]) + len(rows["holdout"]), 300)
            self.assertEqual(len(rows["holdout"]), 30)
            plain_texts = {r["text"] for r in rows["plain"]}
            holdout_texts = {r["text"] for r in rows["holdout"]}
            self.assertFalse(plain_texts & holdout_texts)
            # <=3 splits per train doc, each a real prefix split
            self.assertLessEqual(len(rows["train"]), 3 * len(rows["plain"]))
            self.assertGreater(len(rows["train"]), 0)

    def test_prompt_byte_shape_matches_buildprompt(self):
        with tempfile.TemporaryDirectory() as tmp:
            rows = self.run_prep(tmp, "--synthetic", "50")
            for r in rows["train"]:
                self.assertTrue(r["prompt"].startswith(
                    "autocomplete this person's chat message in their "
                    "voice. examples they sent:\n"))
                self.assertTrue(r["prompt"].endswith("\ncontinuation:"))
                self.assertIn("\npartial: ", r["prompt"])
                self.assertTrue(r["completion"].startswith(" "))
            # default: no example lines (adapter replaces few-shot)
            self.assertNotIn("\n- ", rows["train"][0]["prompt"])

    def test_examples_variant(self):
        with tempfile.TemporaryDirectory() as tmp:
            rows = self.run_prep(tmp, "--synthetic", "50",
                                 "--examples", "2")
            self.assertIn("\n- ", rows["train"][0]["prompt"])

    def test_corpus_shape_json_string_lines(self):
        with tempfile.TemporaryDirectory() as tmp:
            corpus = os.path.join(tmp, "fake.ndjson")
            with open(corpus, "w") as f:
                for i in range(20):
                    f.write(json.dumps(
                        f"fake doc number {i} with several words here")
                        + "\n")
            rows = self.run_prep(tmp, "--corpus", corpus)
            self.assertEqual(len(rows["plain"]) + len(rows["holdout"]), 20)

    def test_short_docs_yield_no_splits(self):
        self.assertEqual(prep.splits_for("two words", 3,
                                         prep.random.Random(1)), [])

    def test_train_dry_run_no_torch(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.run_prep(tmp, "--synthetic", "300")
            out = subprocess.run(
                [sys.executable, os.path.join(HERE, "train_lora.py"),
                 "--data", os.path.join(tmp, "data"), "--dry-run"],
                capture_output=True, text=True)
            self.assertEqual(out.returncode, 0, out.stderr)
            self.assertIn("dry-run: ok", out.stdout)
            self.assertIn("est_minutes", out.stdout)


if __name__ == "__main__":
    unittest.main()
