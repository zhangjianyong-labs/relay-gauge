#!/usr/bin/env bash
# 仅使用临时目录和模拟命令。用 Bash 进程验证真实的 /proc/PID/exe 检查。
set -euo pipefail
cd "$(dirname "$0")/.."
export fixture
unset RELAYGAUGE_SAFE_ROLLBACK_SHA256 RELAYGAUGE_DB_MIGRATION_CNF
fixture=$(mktemp -d)
cleanup() {
  if [[ -s $fixture/pid ]]; then kill "$(cat "$fixture/pid")" 2>/dev/null || true; fi
  rm -rf "$fixture"
}
trap cleanup EXIT
export PATH="$fixture:$PATH"
export RELAYGAUGE_DEPLOY_CONFIG="$fixture/deploy.env"
cat >"$RELAYGAUGE_DEPLOY_CONFIG" <<'CONFIG'
RELAYGAUGE_LOCAL_TUNNEL_SERVICE=fixture-db-tunnel.service
RELAYGAUGE_LOCAL_PORT=29100
CONFIG
touch "$fixture"/{mysql.json,master-key}
printf '0123456789abcdef0123456789abcdef\n' >"$fixture/node-id"
cat >"$fixture/systemctl" <<'MOCK'
#!/usr/bin/env bash
set -eu
cd "$fixture"
case "$*" in
  *ExecStart*)
    if [[ -e $fixture/missing-secure-cookie ]]; then
      echo "path=$fixture/relaygauge ; argv[]=relaygauge -config-dir $fixture ;"
    else
      echo "path=$fixture/relaygauge ; argv[]=relaygauge -config-dir $fixture -secure-cookie ;"
    fi ;;
  *ActiveState*) cat state ;;
  *MainPID*) if [[ -e changed ]]; then echo 0; elif [[ -s pid ]]; then cat pid; else echo 0; fi ;;
  *is-active*fixture-db-tunnel.service*) exit 0 ;;
  *is-active*) [[ $(cat state) == active ]] ;;
  *' stop '*)
    echo stop >>actions
    if [[ -e stop-fails ]]; then rm stop-fails; exit 1; fi
    if [[ -e add-proof ]]; then touch endpoint-upgrade.json; fi
    if [[ -s pid ]]; then
      # 模拟同步 stop，等待临时程序释放后再允许后续场景覆盖它。
      running=$(cat pid)
      kill "$running"
      for attempt in {1..200}; do
        [[ -e /proc/$running/exe ]] || break
        sleep 0.01
      done
      [[ ! -e /proc/$running/exe ]] || exit 1
      rm pid
    fi
    echo inactive >state ;;
  *' start '*)
    if cmp -s relaygauge candidate; then echo candidate >>actions; else echo previous >>actions; fi
    if [[ -f reject ]] && cmp -s relaygauge candidate; then exit 1; fi
    trap '' HUP
    ./relaygauge -c 'read -t 60 <>mock-input' 9>&- </dev/null >/dev/null 2>&1 &
    echo $! >pid
    echo active >state ;;
  *) exit 2 ;;
esac
MOCK
cat >"$fixture/go" <<'MOCK'
#!/usr/bin/env bash
echo build >>"$fixture/actions"
if [[ -f $fixture/build-fail ]]; then echo EOF >&2; exit 1; fi
if [[ -f $fixture/drift ]]; then touch "$fixture/task/untracked"; fi
while [[ $1 != -o ]]; do shift; done
cat >"$2" <<'CHECK'
#!/usr/bin/env bash
# relaygauge:estimate-only:v1
# relaygauge:multi-endpoint:v1
[[ $3 == -check-db ]] || exit 1
exec cp "$fixture/candidate" "$0"
CHECK
chmod +x "$2"
MOCK
printf '#!/bin/bash\necho 200\n' >"$fixture/curl"
printf '#!/bin/bash\ncat "$fixture/port"\n' >"$fixture/ss"
printf '#!/bin/bash\nexit 1\n' >"$fixture/pgrep"
chmod +x "$fixture"/{systemctl,go,curl,ss,pgrep}
[[ $(command -v systemctl) == "$fixture/systemctl" ]] || { echo 'systemctl fixture is not first on PATH' >&2; exit 1; }
cp /bin/bash "$fixture/candidate"
printf 'relaygauge:estimate-only:v1' >>"$fixture/candidate"
cp "$fixture/candidate" "$fixture/safe"
printf 'baseline' >>"$fixture/safe"
target="$fixture/relaygauge"
printf 'relaygauge:multi-endpoint:v1' >>"$fixture/candidate"
cp /bin/true "$target"
releases="$fixture/.relaygauge-releases"
previous="$releases/previous-good"
mkfifo "$fixture/mock-input"
touch "$fixture/port"
run() {
  local status=0
  ./deploy/deploy-local.sh "$2" </dev/null >"$fixture/log" 2>&1 || status=$?
  if [[ $status != "$1" ]]; then cat "$fixture/log"; exit 1; fi
}
run_args() {
  local expected=$1 status=0
  shift
  ./deploy/deploy-local.sh "$@" </dev/null >"$fixture/log" 2>&1 || status=$?
  if [[ $status != "$expected" ]]; then cat "$fixture/log"; exit 1; fi
}
interactive_deploy() {
  local status=0
  printf '%s' "$2" | SHELL=/bin/bash script -qec './deploy/deploy-local.sh --deploy' /dev/null >"$fixture/log" 2>&1 || status=$?
  if [[ $status != "$1" ]]; then cat "$fixture/log"; exit 1; fi
}
run 0 --help
# Use a clean task checkout even when the caller is on a real main release.
# The fixture has no remote and cannot query the caller's release history.
(
  git init -q -b task/1 "$fixture/task"
  mkdir "$fixture/task/deploy" "$fixture/task/scripts"
  cp deploy/{deploy-local,estimate-only,load-config,timing}.sh "$fixture/task/deploy/"
  cp scripts/{release_source,issue_check,delivery_stats,reg_push}.py "$fixture/task/scripts/"
  cd "$fixture/task"
  git add deploy/ scripts/
  git -c user.name=Fixture -c user.email=fixture@example.invalid -c commit.gpgSign=false commit -qm fixture
  run_args 1 --deploy-main "$(git rev-parse HEAD)"
  grep -Fq 'main 发布来源' "$fixture/log"
)
# Upgrade refuses to start before migration credentials are configured.
run 1 --upgrade
grep -Fq RELAYGAUGE_DB_MIGRATION_CNF "$fixture/log"
# The first cutover has no database marker yet. A valid, private operator
# attestation must pass that gate; the intentionally incomplete schema reply
# below stops before any service stop or DDL.
cat >"$fixture/mysql.json" <<'JSON'
{"database":"fixturedb","expected_target":{"account":"app@localhost","server_uuid":"fixture-uuid","database_id":"0123456789abcdef0123456789abcdef"}}
JSON
printf '[client]\nuser=fixture\n' >"$fixture/migration.cnf"
chmod 600 "$fixture/migration.cnf"
expires=$(date -u -d '+10 minutes' +%Y-%m-%dT%H:%M:%SZ)
cat >"$fixture/endpoint-upgrade.json" <<JSON
{"database_id":"0123456789abcdef0123456789abcdef","nodes":["0123456789abcdef0123456789abcdef"],"old_fenced":true,"writes_blocked":true,"drained":true,"expires":"$expires"}
JSON
chmod 600 "$fixture/endpoint-upgrade.json"
export RELAYGAUGE_DB_MIGRATION_CNF="$fixture/migration.cnf"
cat >"$fixture/mysql" <<'MOCK'
#!/usr/bin/env bash
fixture=${0%/*}
if [[ $1 == --no-defaults && ${!#} == --version ]]; then
  echo 'mysql  Ver 8.4.0'
  exit 0
fi
if [[ -e $fixture/rotate ]]; then
  [[ $(stat -c '%a' -- "${1#--defaults-file=}") == 600 ]] || exit 8
  printf '%s' "${1#--defaults-file=}" >"$fixture/snapshot"
  grep -Fxq 'user=fixture' "${1#--defaults-file=}" || exit 8
  if [[ ! -e $fixture/original.cnf ]]; then
    mv "$fixture/migration.cnf" "$fixture/original.cnf"
    printf '[client]\nuser=replacement\n' >"$fixture/migration.cnf"
    chmod 600 "$fixture/migration.cnf"
  fi
fi
query=
for arg in "$@"; do [[ $arg == --execute=* ]] && query=${arg#--execute=}; done
case "$query" in
  'SELECT @@server_uuid,DATABASE()') printf 'fixture-uuid\tfixturedb\n' ;;
  *'CONCAT(@@server_uuid'*) echo 'identity query must return separate columns' >&2; exit 9 ;;
  *'information_schema.schema_privileges'*) cat "$fixture/grants" ;;
  *"table_name='independent_node_cutover'"*) [[ -e $fixture/cutover-ready ]] && echo 1 || echo 0 ;;
  *'FROM independent_node_cutover'*) echo 1 ;;
  *'GROUP_CONCAT(CONCAT(seq_in_index'*'ranking_changed'*)
    if [[ -f $fixture/metadata ]]; then cat "$fixture/metadata"; else echo malformed; fi ;;
  *'GROUP_CONCAT(CONCAT(seq_in_index'*)
    printf '64\t1\t1:BTREE:1:node_id:-:A;2:status:-:A;3:id:-:A\t1\n' ;;
  *'information_schema.tables'*'codex_cache_estimates'*) echo 6 ;;
  *'information_schema.triggers'*|*'ranking_changed'*|*'codex_daily_stats'*) echo 0 ;;
  '')
    cat >>"$fixture/ddl"
    [[ ! -e $fixture/fail-ddl ]] || exit 1
    ;;
  *) echo malformed ;;
esac
MOCK
chmod +x "$fixture/mysql"
printf 'migrator@localhost\tSELECT\n' >"$fixture/grants"
echo inactive >"$fixture/state"
run 1 --upgrade
grep -Fq '目标数据库结构检查结果格式异常' "$fixture/log"
! grep -Eq '首次节点切换确认无效|endpoint-upgrade.json' "$fixture/log"
[[ $(cat "$fixture/state") == inactive ]]
chmod 400 "$fixture/migration.cnf"
run 1 --upgrade
grep -Fq '迁移账号配置权限必须严格为 0600' "$fixture/log"
chmod 600 "$fixture/migration.cnf"
printf '  !include unused.cnf\n' >>"$fixture/migration.cnf"
run 1 --upgrade
grep -Fq '不能包含外部配置' "$fixture/log"
sed -i '$d' "$fixture/migration.cnf"
mv "$fixture/endpoint-upgrade.json" "$fixture/endpoint-upgrade.json.saved"
run 1 --upgrade
grep -Fq '必须先准备与目标数据库相符的 endpoint-upgrade.json' "$fixture/log"
mv "$fixture/endpoint-upgrade.json.saved" "$fixture/endpoint-upgrade.json"
# Reproduce a runtime grant set with CREATE but no ALTER. No stop, proof
# creation or DDL is allowed, even when confirmation would be affirmative.
printf '0\t0\tnone\t0\t6\t0\t0\tnone\t0\tnone\n' >"$fixture/metadata"
for scenario in app ALTER TRIGGER; do
  case $scenario in
    app) printf 'app@localhost\tSELECT,ALTER,CREATE,INSERT,UPDATE,TRIGGER\n';;
    ALTER) printf 'migrator@localhost\tSELECT,CREATE,INSERT,UPDATE,ALTER ROUTINE\n';;
    TRIGGER) printf 'migrator@localhost\tSELECT,CREATE,INSERT,UPDATE,ALTER\n';;
  esac >"$fixture/grants"
  run 1 --upgrade
  if [[ $scenario == app ]]; then grep -Fq '复用应用账号' "$fixture/log"
  else grep -Fq "直接库级权限：$scenario" "$fixture/log"; fi
  [[ ! -e $fixture/ddl && ! -e $fixture/.relaygauge-upgrade-in-progress ]]
done
printf 'migrator@localhost\tSELECT,CREATE,INSERT,UPDATE,ALTER,TRIGGER\n' >"$fixture/grants"
printf '0123456789abcdef0123456789abcdef\n' >"$fixture/.relaygauge-upgrade-in-progress"
printf '0\t0\tnone\t0\t0\t0\t0\tnone\t0\tnone\n' >"$fixture/metadata"
touch "$fixture/rotate"
printf 'y\n' | SHELL=/bin/bash script -qec './deploy/deploy-local.sh --upgrade' /dev/null >"$fixture/log" 2>&1 || { cat "$fixture/log"; exit 1; }
[[ ! -e $(cat "$fixture/snapshot") ]]
rm "$fixture/rotate"
mv "$fixture/original.cnf" "$fixture/migration.cnf"
cmp deploy/codex-requests-upgrade.sql "$fixture/ddl"
[[ $(cat "$fixture/state") == active && ! -e $fixture/.relaygauge-upgrade-in-progress ]]
# A DDL failure must leave the service stopped and the marker in place; a
# subsequent run after the database issue is fixed must resume and clean up.
expires=$(date -u -d '+10 minutes' +%Y-%m-%dT%H:%M:%SZ)
cat >"$fixture/endpoint-upgrade.json" <<JSON
{"database_id":"0123456789abcdef0123456789abcdef","nodes":["0123456789abcdef0123456789abcdef"],"old_fenced":true,"writes_blocked":true,"drained":true,"expires":"$expires"}
JSON
chmod 600 "$fixture/endpoint-upgrade.json"
systemctl --user stop relaygauge.service
: >"$fixture/port"
printf '0\t0\tnone\t0\t0\t0\t0\tnone\t0\tnone\n' >"$fixture/metadata"
printf '0123456789abcdef0123456789abcdef\n' >"$fixture/.relaygauge-upgrade-in-progress"
touch "$fixture/fail-ddl"
: >"$fixture/ddl"
printf 'y\n' | SHELL=/bin/bash script -qec './deploy/deploy-local.sh --upgrade' /dev/null >"$fixture/log" 2>&1 && { cat "$fixture/log"; exit 1; }
[[ $(cat "$fixture/state") == inactive && -s $fixture/.relaygauge-upgrade-in-progress ]]
rm "$fixture/fail-ddl"
printf 'y\n' | SHELL=/bin/bash script -qec './deploy/deploy-local.sh --upgrade' /dev/null >"$fixture/log" 2>&1 || { cat "$fixture/log"; exit 1; }
[[ $(cat "$fixture/state") == active && ! -e $fixture/.relaygauge-upgrade-in-progress && ! -e $fixture/endpoint-upgrade.json ]]
touch "$fixture/cutover-ready"
printf '64\t1\t1:BTREE:1:node_id:-:A;2:status:-:A;3:id:-:A\t1\t0\t0\t0\tnone\t0\tnone\n' >"$fixture/metadata"
run 1 --upgrade
grep -Fq '交互终端' "$fixture/log" || { cat "$fixture/log"; exit 1; }
systemctl --user stop relaygauge.service
cp /bin/true "$target"
unset RELAYGAUGE_DB_MIGRATION_CNF
rm -f "$fixture/endpoint-upgrade.json"
run 2 --bootstrap
echo inactive >"$fixture/state"
touch "$fixture/missing-secure-cookie"
run 1 --check
grep -Fq -- '-secure-cookie' "$fixture/log"
rm "$fixture/missing-secure-cookie"
run 1 --check
echo active >"$fixture/state"
run 1 --deploy
cmp /bin/true "$target"
echo inactive >"$fixture/state"
# A clean hash alone cannot make a retired build a rollback target.
unsafe=$(sha256sum "$target" | awk '{print $1}')
mkdir -p "$releases/$unsafe"
cp "$target" "$releases/$unsafe/relaygauge"
echo "$unsafe" >"$previous"
run 1 --rollback
[[ $(cat "$fixture/state") == inactive ]]
run 1 --deploy
cmp /bin/true "$target"
export RELAYGAUGE_SAFE_ROLLBACK_SHA256=$unsafe
run 1 --deploy
cmp /bin/true "$target"
# A valid digest and the old billing marker cannot prove endpoint support.
cp "$fixture/safe" "$fixture/billing-only"
export RELAYGAUGE_SAFE_ROLLBACK_SHA256=$(sha256sum "$fixture/billing-only" | awk '{print $1}')
mkdir -p "$releases/$RELAYGAUGE_SAFE_ROLLBACK_SHA256"
cp "$fixture/billing-only" "$releases/$RELAYGAUGE_SAFE_ROLLBACK_SHA256/relaygauge"
run 1 --rollback
run 1 --deploy
cmp /bin/true "$target"
printf 'relaygauge:multi-endpoint:v1 relaygauge:local-drain:v1' >>"$fixture/safe"
export RELAYGAUGE_SAFE_ROLLBACK_SHA256=$(sha256sum "$fixture/safe" | awk '{print $1}')
mkdir -p "$releases/$RELAYGAUGE_SAFE_ROLLBACK_SHA256"
cp "$fixture/safe" "$releases/$RELAYGAUGE_SAFE_ROLLBACK_SHA256/relaygauge"
touch "$fixture/reject"
run 1 --deploy
cmp "$fixture/safe" "$target"
[[ $(cat "$fixture/state") == active ]]
rm "$fixture/reject"
unset RELAYGAUGE_SAFE_ROLLBACK_SHA256
run 0 --check
# 合成发布只读取临时裸仓库，记录实际停服和启动的版本。
(
  cd "$fixture/task"
  git branch -m main
  git clone -q --bare . "$fixture/main.git"
  cat >"$fixture/ssh" <<'MOCK'
#!/usr/bin/env bash
exec git upload-pack "$fixture/main.git"
MOCK
  chmod +x "$fixture/ssh"
  export GIT_ALLOW_PROTOCOL=ssh GH_HOST=github.com GIT_SSH_VARIANT=ssh GIT_SSH_COMMAND='"$fixture/ssh"'
  git remote add origin git@github.com:example/project.git
  export release
  release=$(git rev-parse HEAD)
  cat >"$fixture/gh" <<'MOCK'
#!/usr/bin/env bash
set -eu
case "$*" in
  *'repos/{owner}/{repo}') echo '{"full_name":"example/project"}' ;;
  *"/commits/$release/pulls?per_page=100 --include")
    echo GET >>"$fixture/pages"
    case $scenario in
      denied) echo 'private-response' ; echo 'private-address: HTTP 403 EOF' >&2; exit 1 ;;
      recover) if [[ $(wc -l <"$fixture/pages") == 1 ]]; then echo EOF >&2; exit 1; fi ;;
    esac
    printf 'HTTP/2.0 200 OK\n\n'
    printf '[{"merged_at":"2026-01-01T00:00:00Z","merge_commit_sha":"%s","base":{"ref":"main","repo":{"full_name":"example/project"}},"head":{"ref":"task/1","repo":{"full_name":"example/project"}}}]\n' "$release" ;;
  *) exit 2 ;;
esac
MOCK
  chmod +x "$fixture/gh"
  : >"$fixture/actions"
  export scenario=denied
  run_args 1 --deploy-main "$release"
  grep -Fq '关联 PR 查询' "$fixture/log"
  if grep -Fq 'private-' "$fixture/log"; then exit 1; fi
  [[ ! -s $fixture/actions && $(wc -l <"$fixture/pages") == 1 ]]

  scenario=healthy
  touch "$fixture/drift"
  run_args 1 --deploy-main "$release"
  grep -Fq '工作树不干净' "$fixture/log"
  [[ $(cat "$fixture/actions") == build ]]
  rm "$fixture/drift" untracked

  : >"$fixture/actions"
  touch "$fixture/build-fail"
  run_args 1 --deploy-main "$release"
  [[ $(cat "$fixture/actions") == build ]]
  rm "$fixture/build-fail"

  : >"$fixture/actions"
  : >"$fixture/pages"
  scenario=recover
  touch "$fixture/reject"
  run_args 1 --deploy-main "$release"
  [[ $(wc -l <"$fixture/pages") == 2 ]]
  [[ $(cat "$fixture/actions") == $'build\nstop\ncandidate\nstop\nprevious' ]]
  grep -Fq '已自动恢复并启动健康版本' "$fixture/log"
  cmp "$fixture/safe" "$target"
  rm "$fixture/reject"
)
# 模拟旧版有请求持锁，部署和手动回滚都应直接切换进程。
digest=$(sha256sum "$fixture/candidate" | awk '{print $1}')
safe_digest=$(sha256sum "$fixture/safe" | awk '{print $1}')
for mode in --deploy --rollback; do
  pid=$(cat "$fixture/pid")
  exec 7<"/proc/$pid/fd"
  flock -s 7
  run 0 "$mode"
  exec 7<&-
  [[ $(cat "$fixture/pid") != "$pid" && $(cat "$fixture/state") == active ]]
  if [[ $mode == --deploy ]]; then
    cmp "$fixture/candidate" "$target"
    [[ $(cat "$previous") == "$safe_digest" ]]
  else
    cmp "$fixture/safe" "$target"
    [[ $(cat "$previous") == "$digest" ]]
  fi
done
# 服务状态与进程不一致时仍须拒绝替换。
touch "$fixture/changed"
run 1 --rollback
rm "$fixture/changed"
cmp "$fixture/safe" "$target"
[[ $(cat "$fixture/state") == active ]]
systemctl --user stop relaygauge.service
cp /bin/true "$target"
echo failed >"$fixture/state"
echo occupied >"$fixture/port"
run 1 --deploy
cmp /bin/true "$target"
: >"$fixture/port"
echo invalid >"$previous"
run 1 --deploy
cmp /bin/true "$target"
echo "$digest" >"$previous"
printf new >>"$fixture/candidate"
touch "$fixture/reject"
run 1 --deploy
cmp "$releases/$digest/relaygauge" "$target"
run 0 --check
systemctl --user stop relaygauge.service
cp /bin/true "$target"
rm "$fixture/reject"
run 0 --deploy
cmp "$fixture/candidate" "$target"
[[ $(cat "$previous") == "$digest" ]]
run 0 --rollback
cmp "$releases/$digest/relaygauge" "$target"
echo "$unsafe" >"$previous"
run 1 --rollback
[[ $(cat "$fixture/state") == active ]]
cmp "$releases/$digest/relaygauge" "$target"

echo "$digest" >"$previous"
touch "$fixture/endpoint-upgrade.json"
run 1 --rollback
[[ -e $fixture/endpoint-upgrade.json && $(cat "$fixture/state") == active ]]
rm "$fixture/endpoint-upgrade.json"
touch "$fixture/add-proof"
run 1 --rollback
[[ -f $fixture/endpoint-upgrade.json && $(cat "$fixture/state") == inactive ]]
rm "$fixture/endpoint-upgrade.json" "$fixture/add-proof"

cp /bin/bash "$target"
systemctl --user start relaygauge.service
pid=$(cat "$fixture/pid")
echo "$unsafe" >"$previous"
run 0 --check
grep -Fq '未找到安全回滚版本' "$fixture/log"
run 1 --deploy
grep -Fq '交互终端' "$fixture/log"
interactive_deploy 1 $'\n'
grep -Fq '已取消部署' "$fixture/log"
touch "$fixture/stop-fails"
interactive_deploy 1 $'y\n'
grep -Fq '拒绝替换程序' "$fixture/log"
[[ $(cat "$fixture/pid") == "$pid" && $(cat "$previous") == "$unsafe" ]]
cmp /bin/bash "$target"
touch "$fixture/reject"
interactive_deploy 1 $'y\n'
grep -Fq '无安全版本可自动回滚' "$fixture/log"
[[ $(cat "$fixture/state") == inactive && $(cat "$previous") == "$unsafe" ]]
cmp "$fixture/candidate" "$target"
rm "$fixture/reject" "$previous"
cp /bin/bash "$target"
systemctl --user start relaygauge.service
interactive_deploy 0 $'y\n'
[[ ! -e $previous && $(cat "$fixture/state") == active ]]
cmp "$fixture/candidate" "$target"
run 0 --check
run 0 --deploy
cmp "$releases/$(cat "$previous")/relaygauge" "$fixture/candidate"
echo '本机部署回归通过'
