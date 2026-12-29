"""一次交付命令共享的请求表。仅主线程在工作组之间切换阶段。"""

from collections import Counter, defaultdict
from contextlib import contextmanager
from threading import Event, Lock
import time


class RequestStats:
    def __init__(self):
        self._lock = Lock()
        self.reset('check')

    def reset(self, phase):
        with self._lock:
            self.stopped = Event()
            self._rows = defaultdict(Counter)
            self._phase = phase
            self._network = self._waiting = 0
            self._last = time.monotonic()

    def _tick(self):
        # 对重叠的区间只计一次墙钟时间，网络 > 等待 > 本地。
        now = time.monotonic()
        category = 'network' if self._network else 'wait' if self._waiting else 'local'
        self._rows[self._phase][category] += now - self._last
        self._last = now

    @contextmanager
    def phase(self, name):
        with self._lock:
            self._tick()
            previous, self._phase = self._phase, name
        try:
            yield
        finally:
            with self._lock:
                self._tick()
                self._phase = previous

    @contextmanager
    def request(self, *, page=False, retry=False, objects=None):
        with self._lock:
            self._tick()
            row = self._rows[self._phase]
            if retry:
                row['retries'] += 1
            else:
                row['rest' if objects is None else 'graphql'] += 1
                row['graphql_objects'] += objects or 0
                row['pages'] += int(page)
            self._network += 1
        try:
            yield
        finally:
            with self._lock:
                self._tick()
                self._network -= 1

    def sleep(self, seconds):
        with self._lock:
            self._tick()
            self._waiting += 1
        try:
            time.sleep(seconds)
        finally:
            with self._lock:
                self._tick()
                self._waiting -= 1

    @staticmethod
    def _report(row):
        report = {key: row[key] for key in ('rest', 'graphql', 'graphql_objects', 'pages', 'retries')}
        report['logical'] = row['rest'] + row['graphql']
        report['actual'] = report['logical'] + row['retries']
        for key in ('network', 'wait', 'local'):
            report[key + '_seconds'] = round(row[key], 6)
        report['total_seconds'] = round(row['network'] + row['wait'] + row['local'], 6)
        return report

    def snapshot(self):
        with self._lock:
            self._tick()
            total = Counter()
            for row in self._rows.values():
                total.update(row)
            return dict(self._report(total), phases={k: self._report(v) for k, v in self._rows.items()})

    def summary(self):
        return ('请求：逻辑 {logical}（REST {rest}，GraphQL {graphql}/{graphql_objects} 对象，分页 {pages}），'
                '实际 {actual}，重试 {retries}；网络 {network_seconds:.3f}s，等待 {wait_seconds:.3f}s，'
                '本地 {local_seconds:.3f}s，总计 {total_seconds:.3f}s').format(**self.snapshot())


stats = RequestStats()
