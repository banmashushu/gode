import argparse
import json
import re
import unittest

import ui_test_shard as shard


class ShardTest(unittest.TestCase):
    names = [f"Test{i}" for i in range(200)] + ["TestSlow", "TestSlowSuffix", "ExampleOne"]

    def test_every_test_runs_exactly_once(self):
        for total in (1, 2, 3, 4, 7):
            shards = shard.partition(self.names, {"TestSlow": 60, "TestGone": 90}, total)
            self.assertEqual(sorted(n for s in shards for n in s), sorted(self.names))
            for name in self.names:
                hits = [s for s in shards if re.search(shard.pattern(s), name)]
                self.assertEqual(len(hits), 1, name)

    def test_slow_tests_are_spread(self):
        weights = {f"Test{i}": 50 for i in range(4)}
        for part in shard.partition(self.names, weights, 4):
            self.assertEqual(sum(n in weights for n in part), 1)

    def test_order_does_not_matter(self):
        self.assertEqual(shard.partition(self.names, {}, 3), shard.partition(self.names[::-1], {}, 3))

    def test_shard_argument(self):
        self.assertEqual(shard.parse_shard("2/4"), (2, 4))
        for bad in ("0/4", "5/4", "1", "a/b", "1/0"):
            with self.assertRaises(argparse.ArgumentTypeError):
                shard.parse_shard(bad)

    def test_weights_file(self):
        weights = json.loads(shard.WEIGHTS.read_text(encoding="utf-8"))
        self.assertTrue(all(shard.NAME.fullmatch(n) and w > 0 for n, w in weights.items()))


if __name__ == "__main__":
    unittest.main()
