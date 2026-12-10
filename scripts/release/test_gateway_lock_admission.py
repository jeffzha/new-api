import json
import unittest

from gateway_lock_admission import wait_until_clear


class GatewayLockAdmissionTests(unittest.TestCase):
    def run_gate(self, ops, *, gateway=0, resource_error_at=None):
        self.now = 0
        self.events = []
        self.checks = 0

        def resources():
            self.checks += 1
            if self.checks == resource_error_at:
                raise RuntimeError('resource warning')

        def sql(_query, is_ops):
            if not is_ops:
                return str(gateway)
            known, unknown, age = next(ops)
            return json.dumps({'known': known, 'unexpected': unknown, 'oldestMs': age})

        def sleep(seconds):
            self.now += seconds

        wait_until_clear(sql, resources, self.events.append, clock=lambda: self.now, sleep=sleep)

    def test_transient_ops_wait_requires_two_consecutive_clear_samples(self):
        self.run_gate(iter([(1, 0, 230), (0, 0, 0), (2, 0, 85), (0, 0, 0), (0, 0, 0)]))
        self.assertTrue(self.events[-1]['ready'])
        self.assertEqual(len(self.events[-1]['samples']), 5)

    def test_gateway_unknown_or_long_lock_stops_admission(self):
        for gateway, sample in [(1, (0, 0, 0)), (0, (1, 1, 1)), (0, (1, 0, 500))]:
            with self.subTest(gateway=gateway, sample=sample):
                with self.assertRaisesRegex(RuntimeError, 'blocking lock'):
                    self.run_gate(iter([sample]), gateway=gateway)
                self.assertFalse(self.events[-1]['ready'])
                self.assertEqual(self.events[-1]['outcome'], 'blocking-lock')

    def test_recurring_waits_cannot_run_indefinitely(self):
        from itertools import repeat

        with self.assertRaises(TimeoutError):
            self.run_gate(repeat((1, 0, 50)))
        self.assertEqual(self.now, 8)
        self.assertEqual(self.events[-1]['outcome'], 'timeout')

    def test_resource_warning_before_award_blocks_even_on_clear_database(self):
        with self.assertRaisesRegex(RuntimeError, 'resource warning'):
            self.run_gate(iter([(0, 0, 0), (0, 0, 0)]), resource_error_at=3)
        self.assertFalse(self.events[-1]['ready'])

    def test_failed_probe_cannot_turn_into_readiness(self):
        events = []
        with self.assertRaises(ValueError):
            wait_until_clear(lambda *_: 'not a valid number', lambda: None, events.append)
        self.assertEqual(events[-1]['outcome'], 'probe-failed')


if __name__ == '__main__':
    unittest.main()
