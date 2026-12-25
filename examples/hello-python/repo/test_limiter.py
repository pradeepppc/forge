import unittest
from limiter import SlidingWindowLimiter


class TestSlidingWindowLimiterUnit(unittest.TestCase):
    def test_invalid_config_raises(self):
        with self.assertRaises(ValueError):
            SlidingWindowLimiter(0, 10.0)
        with self.assertRaises(ValueError):
            SlidingWindowLimiter(5, 0.0)

    def test_reset_clears_key(self):
        lim = SlidingWindowLimiter(2, 10.0)
        lim.reset("missing")
        self.assertEqual(lim.remaining("k1", 1.0), 2)


if __name__ == "__main__":
    unittest.main()
