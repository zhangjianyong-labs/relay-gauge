"""在独立进程中运行一个已登记的 unittest 专项，不允许空跑或跳过。"""

import json
from pathlib import Path
import sys
import unittest


def load_cases(suite):
    suite = Path(suite).resolve()
    module = suite.stem
    def cases(suite):
        for item in suite:
            if isinstance(item, unittest.TestSuite):
                yield from cases(item)
            else:
                yield item

    loader = unittest.TestLoader()
    saved_path = sys.path[:]
    sys.path.insert(0, str(suite.parent))
    try:
        tests = list(cases(loader.loadTestsFromName(module)))
    except SystemExit:
        raise RuntimeError(f"{module} 专项加载时提前退出") from None
    finally:
        sys.path[:] = saved_path
    source = getattr(sys.modules.get(module), "__file__", None)
    if not source or Path(source).resolve() != suite:
        raise RuntimeError(f"{module} 专项来源文件不符")
    by_id = {test.id(): test for test in tests}
    if (loader.errors or not tests or len(tests) != len(by_id)
            or any(not name.startswith(module + ".") for name in by_id)):
        raise RuntimeError(f"{module} 专项清单加载失败、为空、重复或越界")
    return by_id


class CoverageResult(unittest.TextTestResult):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.started = []
        self.passed = []

    def startTest(self, test):
        self.started.append(test.id())
        super().startTest(test)

    def addSuccess(self, test):
        self.passed.append(test.id())
        super().addSuccess(test)


def run(suite, names):
    sys.path.insert(0, str(suite.parent))
    if names:
        available = load_cases(suite)
        if len(set(names)) != len(names) or not set(names) <= available.keys():
            sys.exit("Python 专项用例清单重复或越界")
        tests = unittest.TestSuite(available[name] for name in names)
    else:
        try:
            tests = unittest.defaultTestLoader.loadTestsFromName(suite.stem)
        except SystemExit:
            sys.exit("Python 专项加载时提前退出")
    result = unittest.TextTestRunner(verbosity=2, resultclass=CoverageResult).run(tests)
    if result.skipped or not result.testsRun:
        sys.exit("Python 专项不允许跳过或空跑")
    if not result.wasSuccessful():
        sys.exit(1)
    if names:
        if result.started != names or result.passed != names:
            sys.exit("Python 专项分片执行清单不符")
        print("\nsuite_cases=" + json.dumps(dict(started=result.started, passed=result.passed)))
    print(f"\nsuite_passed={result.testsRun}")


if __name__ == "__main__":
    suite = Path(sys.argv[1]).resolve()
    if sys.argv[2:] == ["--list-cases"]:
        print(json.dumps(sorted(load_cases(suite))))
    else:
        run(suite, sys.argv[2:])
