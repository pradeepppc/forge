import unittest
from limiter import SlidingWindowLimiter


class TestSlidingWindowIntegration(unittest.TestCase):
    def test_enforces_quota_and_slides_window(self):
        lim = SlidingWindowLimiter(max_requests=3, window_sec=10.0)
        self.assertTrue(lim.allow("user-1", 0.0))
        self.assertTrue(lim.allow("user-1", 2.0))
        self.assertTrue(lim.allow("user-1", 5.0))
        self.assertEqual(lim.remaining("user-1", 5.0), 0)
        # 4th request within window must be rejected
        self.assertFalse(lim.allow("user-1", 9.5))
        # Independent key is unaffected
        self.assertTrue(lim.allow("user-2", 9.5))
        # At t=10.0, t=0.0 expires (0.0 <= 10.0 - 10.0) -> 1 slot opens
        self.assertEqual(lim.remaining("user-1", 10.0), 1)
        self.assertTrue(lim.allow("user-1", 10.0))
        self.assertFalse(lim.allow("user-1", 10.5))
        # Reset immediately restores full quota
        lim.reset("user-1")
        self.assertEqual(lim.remaining("user-1", 10.5), 3)
        self.assertTrue(lim.allow("user-1", 10.5))


if __name__ == "__main__":
    unittest.main()
