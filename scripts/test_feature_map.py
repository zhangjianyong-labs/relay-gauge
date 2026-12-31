"""功能地图的真实输入检查与临时目录反例。"""

from pathlib import Path
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_feature_map as feature_map
from test_manifest import FEATURE_MAP_DOCUMENTS, PYTHON_SUITES


DOCUMENT = """# 示例
| 用户说法 | 从这里开始 | 相关浏览器场景 |
| --- | --- | --- |
| 预览 | [预览](#预览) | `review` |

## 预览
`[data-page="groups"]` → `#history .entry`。运行 `./scripts/test.sh accept --scenario review`。
[指南](../guide.md#alpha-1) · [外部](https://example.org/)
```
`#ignored` [忽略](missing.md)
```
"""
PAGE = '<button data-page="groups"></button><div id="history"></div>'


class FeatureMapTests(unittest.TestCase):
    def test_repository(self):
        feature_map.check()

    def test_every_link_target_has_a_selection_rule(self):
        root = feature_map.ROOT
        path = feature_map.local_file(root, feature_map.MAP, feature_map.MAP)
        targets = feature_map.check_links(root, path.read_text(encoding="utf-8"))
        self.assertTrue(targets <= FEATURE_MAP_DOCUMENTS | PYTHON_SUITES["scripts/test_feature_map.py"],
                        "请在 test_manifest.py 补齐地图本地链接的选测归属")

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "repo"
        self.doc = self.root / feature_map.MAP
        self.page = self.root / feature_map.HTML
        self.doc.parent.mkdir(parents=True)
        self.page.parent.mkdir(parents=True)
        self.doc.write_text(DOCUMENT, encoding="utf-8")
        self.page.write_text(PAGE, encoding="utf-8")
        (self.root / "docs/guide.md").write_text("# Alpha\n## Alpha\n", encoding="utf-8")

    def test_selector_prefix_duplicate_heading_and_ignored_examples(self):
        self.assertEqual(feature_map.check(self.root), (1, 1, 1))

    def test_broken_references_include_line_and_hide_content(self):
        for original, replacement, line, message in (
            ("#预览", "#private-value", 4, "锚点"),
            ("#alpha-1", "#private-value", 8, "锚点"),
            ("guide.md", "private-value.md", 8, "本地链接"),
            ("#history", "#private-value", 7, "静态 ID"),
            ('"groups"', '"private-value"', 7, "data-page"),
            ("`review`", "`private-value`", 4, "表中浏览器场景"),
            ("--scenario review", "--scenario private-value", 7, "--scenario"),
            ("--scenario review", "--scenario review --scenario=private-value", 7, "--scenario"),
        ):
            with self.subTest(message=message, line=line):
                self.doc.write_text(DOCUMENT.replace(original, replacement), encoding="utf-8")
                with self.assertRaisesRegex(ValueError, f"feature-map.md:{line} .*{message}") as failure:
                    feature_map.check(self.root)
                self.assertNotIn("private-value", str(failure.exception))

    def test_missing_coverage_cannot_pass(self):
        for entry in ("#history", '[data-page="groups"]', "`review`"):
            with self.subTest(entry=entry):
                self.doc.write_text(DOCUMENT.replace(entry, ""), encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "缺少"):
                    feature_map.check(self.root)

    def test_html_comments_and_non_navigation_attributes_are_not_entries(self):
        self.page.write_text(f"<!--{PAGE}--><div id='history' data-page='groups'></div>", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "data-page"):
            feature_map.check(self.root)

    def test_links_cannot_escape_or_follow_symlinks(self):
        outside = self.root.parent / "outside.md"
        outside.write_text("# Alpha\n## Alpha\n", encoding="utf-8")
        (self.root / "docs/sibling").symlink_to(outside.parent, target_is_directory=True)
        (self.root / "docs/alias.md").symlink_to(outside)
        for path in ("../../../outside.md", "../../%2E%2E/outside.md", str(outside),
                     "../alias.md", "../sibling/outside.md"):
            self.doc.write_text(DOCUMENT.replace("../guide.md", path), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "路径不安全") as failure:
                feature_map.check(self.root)
            self.assertNotIn("outside", str(failure.exception))

    def test_static_inputs_cannot_be_symlinks(self):
        for path in (self.page, self.doc):
            original = path.rename(self.root.parent / path.name)
            path.symlink_to(original)
            with self.assertRaisesRegex(ValueError, path.name):
                feature_map.check(self.root)
            path.unlink()
            original.rename(path)


if __name__ == "__main__":
    unittest.main()
