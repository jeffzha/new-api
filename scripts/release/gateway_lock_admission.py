"""Wait without changing traffic for known short OPS writer serialization."""

import json
import time


GATEWAY_WAITERS = """SELECT count(*) FROM pg_stat_activity
WHERE datname=current_database() AND wait_event_type='Lock'"""

OPS_WAITERS = """SELECT json_build_object('unexpected',count(*) FILTER (WHERE NOT known),
 'known',count(*) FILTER (WHERE known),
 'oldestMs',COALESCE(ceil(max(age_ms) FILTER (WHERE known)),0)::bigint)
FROM (
 SELECT COALESCE(a.wait_event='advisory' AND l.waitstart IS NOT NULL
   AND l.locktype='advisory' AND l.mode='ExclusiveLock' AND l.classid=0
   AND l.objid=72432026 AND l.objsubid=1,false) AS known,
   GREATEST(0,extract(epoch FROM clock_timestamp()-l.waitstart)*1000) AS age_ms
 FROM pg_stat_activity a LEFT JOIN pg_locks l ON l.pid=a.pid AND NOT l.granted
 WHERE a.datname=current_database() AND a.wait_event_type='Lock'
) waits"""


def wait_until_clear(sql, check_resources, record, *, clock=time.monotonic, sleep=time.sleep):
    """Require two clean samples; only wait for short, classified OPS waits.

    A timeout, failed probe, other lock, or inadequate resource headroom blocks
    the release. The caller must recheck routing and error evidence before each
    mutation and keep its existing continuous monitoring and rollback behavior.
    """
    deadline = clock() + 8
    quiet = 0
    samples = []
    outcome = 'probe-failed'
    try:
        while clock() < deadline:
            check_resources()
            gateway = int(sql(GATEWAY_WAITERS, False))
            ops = json.loads(sql(OPS_WAITERS, True))
            if gateway < 0 or any(type(ops[k]) is not int or ops[k] < 0 for k in ('unexpected', 'known', 'oldestMs')):
                raise ValueError('Invalid database lock sample')
            samples.append(dict(gateway=gateway, **ops))
            if gateway or ops['unexpected'] or ops['oldestMs'] >= 500:
                outcome = 'blocking-lock'
                raise RuntimeError('Gateway or OPS blocking lock; keep current traffic unchanged')
            quiet = quiet + 1 if not ops['known'] else 0
            if quiet == 2 and clock() < deadline:
                check_resources()
                if clock() < deadline:
                    outcome = 'clear'
                    return
            sleep(min(.35, max(0, deadline-clock())))
        outcome = 'timeout'
        raise TimeoutError('OPS lock did not clear within release wait budget')
    finally:
        record({'ready': outcome == 'clear', 'outcome': outcome, 'samples': samples})
