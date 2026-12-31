"""技能清单的离线专项，不启动客户端或模型。"""

from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


CHECK = Path("docs/agents/check-skills.py")


class SkillChecks(unittest.TestCase):
    def check(self, root):
        return subprocess.run([sys.executable, "-I", "-B", str(CHECK)], cwd=root,
                              capture_output=True, text=True, timeout=15)

    def test_repository_skills_and_references(self):
        result = self.check(Path(__file__).resolve().parents[1])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("技能与引用通过", result.stdout)
        self.assertIn("客户端未运行", result.stdout)

    def test_explicit_skill_requires_matching_policy(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / CHECK).parent.mkdir(parents=True)
            shutil.copy2(Path(__file__).resolve().parents[1] / CHECK, root / CHECK)
            (root / "docs/agents/skills.md").write_text("| `sample` | 显式 |\n", encoding="utf-8")
            skill = root / ".agents/skills/sample"
            (skill / "agents").mkdir(parents=True)
            (skill / "SKILL.md").write_text("---\nname: sample\ndescription: Demo\n---\nDemo\n")
            result = self.check(root)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("调用策略与清单不符", result.stderr)
            (skill / "agents/openai.yaml").write_text("policy:\n  allow_implicit_invocation: false\n")
            result = self.check(root)
            self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main()
