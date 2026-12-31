import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import retail_refund_pair as retail


class RetailProof(unittest.TestCase):
    def test_only_reviewed_trio_with_all_matching_companions(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)

            def git(*args):
                return subprocess.check_output(['git', '-c', 'user.name=Local', '-c', 'user.email=test@example.invalid',
                                                *args], cwd=repo).decode().strip()

            git('init', '-q')
            source = repo / 'producer.go'
            source.write_bytes(b'old')
            git('add', source.name)
            git('commit', '-qm', 'previous')
            old, origin = git('rev-parse', 'HEAD'), {source.name: git('rev-parse', 'HEAD:producer.go')}
            source.write_bytes(b'retail')
            git('commit', '-qam', 'retail')
            new = git('rev-parse', 'HEAD')
            files = {}
            for item in ('new-api', 'agency-hub', 'agency-price-bridge', 'agency-queue-indexes', 'manifest'):
                path = repo / item
                path.write_bytes(item.encode())
                files[item] = hashlib.sha256(path.read_bytes()).hexdigest()
            report = dict(schema='domestic-retail-refund-compat-v1', commit=new, base=old, fixAncestor=old,
                          tree=git('rev-parse', 'HEAD^{tree}'), previousSources=origin, matrix={'complete': True},
                          sources={source.name: git('rev-parse', 'HEAD:producer.go')}, manifestSha256=files['manifest'],
                          site=dict(tenant='tenant_37d7eee224105e97', gateway='gateway-production'), artifacts=files)
            review = repo / 'review.json'
            review.write_bytes(json.dumps(report).encode())
            args = dict(scope=retail.SCOPE, review=review, hub=repo / 'agency-hub', bridge=repo / 'agency-price-bridge',
                        indexes=repo / 'agency-queue-indexes', manifest=repo / 'manifest')
            ok = (new, repo / 'new-api', files['new-api'])
            slots = dict.fromkeys(retail.prior.ROLES, ok)
            with patch.multiple(retail.prior, FIX=old, PRICING=old, PRICING_SOURCES=origin), \
                    patch.multiple(retail, REVISION=new, REVIEW=hashlib.sha256(review.read_bytes()).hexdigest()):
                flags = retail.refund_fleet_ldflag(repo, slots, **args)
                self.assertEqual(flags, '-X main.approvedRefundFleet=' + ','.join([new + ':' + ok[2]] * 3))
                for role in slots:
                    for invalid in ((old, *ok[1:]), (new, source, ok[2]), (new, ok[1], files['manifest'])):
                        with self.subTest(role=role, invalid=invalid), self.assertRaises(ValueError):
                            retail.refund_fleet_ldflag(repo, {**slots, role: invalid}, **args)
                for key in args:
                    with self.subTest(key=key), self.assertRaises(ValueError):
                        retail.refund_fleet_ldflag(repo, slots, **{**args, key: source})
                # A separate sender build must prove its own ancestry and its own
                # review. Neither check is allowed to fall back to the other.
                source.write_bytes(b'sender')
                git('commit', '-qam', 'rotate idle sender connections')
                sender = git('rev-parse', 'HEAD')
                sender_doc = dict(report, commit=sender, tree=git('rev-parse', 'HEAD^{tree}'), referenceHead=new,
                                  referenceReview=retail.REVIEW, sources={source.name: git('rev-parse', 'HEAD:producer.go')},
                                  rollback={'previousCommit': new, 'liveRehearsal': False})
                sender_review = repo / 'sender.json'
                sender_review.write_bytes(json.dumps(sender_doc).encode())
                params = dict(args, review=sender_review)
                group = dict.fromkeys(slots, (sender, *ok[1:]))
                with patch.multiple(retail, SENDER_REVISION=sender,
                                    SENDER_REVIEW=hashlib.sha256(sender_review.read_bytes()).hexdigest()):
                    make = retail.sender_refund_fleet_ldflag
                    self.assertEqual(make(repo, group, **params),
                                     '-X main.approvedRefundFleet=' + ','.join([sender + ':' + ok[2]] * 3))
                    with self.assertRaises(ValueError):
                        retail.refund_fleet_ldflag(repo, group, **params)
                    with self.assertRaises(ValueError):
                        make(repo, group, **args)
                    for role in group:
                        with self.subTest(mixed=role), self.assertRaises(ValueError):
                            make(repo, {**group, role: ok}, **params)
                    for key in params:
                        with self.subTest(sender=key), self.assertRaises(ValueError):
                            make(repo, group, **{**params, key: source})
                    for bad in (dict(referenceHead=old), dict(referenceReview='0' * 64),
                                dict(rollback={'previousCommit': new, 'liveRehearsal': True})):
                        sender_review.write_bytes(json.dumps(dict(sender_doc, **bad)).encode())
                        with patch.object(retail, 'SENDER_REVIEW', hashlib.sha256(sender_review.read_bytes()).hexdigest()):
                            with self.assertRaisesRegex(ValueError, 'sender predecessor'):
                                make(repo, group, **params)
                    self.assertEqual(retail.refund_fleet_ldflag(repo, slots, **args), flags)
                review.write_bytes(review.read_bytes() + b' ')
                with self.assertRaises(ValueError):
                    retail.refund_fleet_ldflag(repo, slots, **args)
