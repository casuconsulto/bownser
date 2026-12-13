"""Outbox poll cadence: fast inside the activity window, ramp outside.

dec 11 2026 latency fix. The old loop slept 1500ms ramping to 3000ms
serially before each ~0.7s request, so a send waited ~4.5s to be
seen. next_outbox_interval is the pure cadence decision; the loop
itself is period-based (interval measured from poll start).
"""

import unittest

from bouncer.daemon import (
    OUTBOX_ACTIVITY_WINDOW_SEC,
    OUTBOX_IDLE_MAX_SEC,
    OUTBOX_IDLE_RAMP_SEC,
    next_outbox_interval,
)

FAST = 0.3


class TestNextOutboxInterval(unittest.TestCase):
    def test_fast_inside_activity_window(self):
        now = 1000.0
        self.assertEqual(
            next_outbox_interval(now, now - 1.0, OUTBOX_IDLE_MAX_SEC, FAST),
            FAST,
        )
        self.assertEqual(
            next_outbox_interval(
                now, now - OUTBOX_ACTIVITY_WINDOW_SEC, 2.0, FAST
            ),
            FAST,
        )

    def test_ramps_outside_window(self):
        now = 1000.0
        stale = now - OUTBOX_ACTIVITY_WINDOW_SEC - 1.0
        self.assertAlmostEqual(
            next_outbox_interval(now, stale, FAST, FAST),
            FAST + OUTBOX_IDLE_RAMP_SEC,
        )
        self.assertAlmostEqual(
            next_outbox_interval(now, stale, 1.0, FAST),
            1.0 + OUTBOX_IDLE_RAMP_SEC,
        )

    def test_idle_ceiling(self):
        now = 1000.0
        stale = now - OUTBOX_ACTIVITY_WINDOW_SEC - 60.0
        self.assertEqual(
            next_outbox_interval(now, stale, OUTBOX_IDLE_MAX_SEC, FAST),
            OUTBOX_IDLE_MAX_SEC,
        )
        self.assertEqual(
            next_outbox_interval(now, stale, 99.0, FAST),
            OUTBOX_IDLE_MAX_SEC,
        )

    def test_full_ramp_from_fast_to_ceiling(self):
        now = 1000.0
        stale = now - OUTBOX_ACTIVITY_WINDOW_SEC - 1.0
        interval = FAST
        seen = []
        for _ in range(20):
            interval = next_outbox_interval(now, stale, interval, FAST)
            seen.append(interval)
        self.assertEqual(seen[-1], OUTBOX_IDLE_MAX_SEC)
        self.assertTrue(all(b >= a for a, b in zip(seen, seen[1:])))

    def test_fast_interval_above_ceiling_wins(self):
        # an operator-set OUTBOX_POLL_MS slower than the idle ceiling
        # is respected, never sped up past their setting.
        now = 1000.0
        stale = now - OUTBOX_ACTIVITY_WINDOW_SEC - 1.0
        self.assertGreaterEqual(
            next_outbox_interval(now, stale, 5.0, 5.0), 5.0
        )


if __name__ == "__main__":
    unittest.main()
