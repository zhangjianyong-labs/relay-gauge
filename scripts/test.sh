#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
unset PYTHONOPTIMIZE
if ! command -v python3 >/dev/null; then
  echo '测试入口需要 Python 3.9+，请核对 PATH 或激活项目虚拟环境。' >&2
  exit 1
fi
case "${1:-}" in
  go) exec python3 -I -B scripts/resource_go.py "$@" ;;
  go-cache) shift; exec python3 -I -B scripts/resource_go.py "$@" ;;
esac
if [[ ${1:-} == task ]]; then
  shift
  exec python3 -I -B scripts/resource_tasks.py "$@"
fi
if [[ ${1:-} == resources ]]; then
  shift
  exec python3 -I -B scripts/resource_manager.py "$@"
fi
if [[ -f requirements.txt && ${GITHUB_ACTIONS:-} != true ]]; then
  exec python3 -I -S -B scripts/resource_dependencies.py auto -- python3 -B scripts/run_tests.py "$@"
fi
exec python3 -B scripts/run_tests.py "$@"
