"""在同一执行机并行执行 Quick 与模拟部署，等待两项成功后才发布凭证。"""

from concurrent.futures import ThreadPoolExecutor
import os
import subprocess
import sys


DEPLOY_SCRIPT = "deploy/test-deploy-local.sh"


def run_with_deployment(command, env):
    with ThreadPoolExecutor(max_workers=1) as pool:
        deploy = pool.submit(subprocess.run, ["bash", DEPLOY_SCRIPT], env=env, capture_output=True, text=True)
        subprocess.run(command, env=env, check=True)
        result = deploy.result()
    if result.returncode or "本机部署回归通过" not in result.stdout.splitlines():
        raise ValueError("任务模拟部署失败或缺少完成凭证")


if __name__ == "__main__":
    if len(sys.argv) != 7 or sys.argv[1:-1] != ["./scripts/test.sh", "quick", "--ci-role", "quick", "--report"]:
        sys.exit("Quick 执行参数不符")
    env = os.environ.copy()
    output = env.pop("GITHUB_OUTPUT")
    try:
        run_with_deployment(sys.argv[1:], env)
    except (ValueError, subprocess.CalledProcessError) as error:
        sys.exit(str(error))
    with open(output, "a", encoding="utf-8") as stream:
        print("deploy=success", file=stream)
