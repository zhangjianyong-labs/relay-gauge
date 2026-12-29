#!/usr/bin/env bash
# 仅使用临时目录和模拟命令。用 Bash 进程验证真实的 /proc/PID/exe 检查。
set -euo pipefail
cd "$(dirname "$0")/.."
export fixture
unset RELAYGAUGE_SAFE_ROLLBACK_SHA256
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
    if [[ -e stop-fails ]]; then rm stop-fails; exit 1; fi
    if [[ -e add-proof ]]; then touch endpoint-upgrade.json; fi
    if [[ -s pid ]]; then kill "$(cat pid)"; rm pid; fi
    echo inactive >state ;;
  *' start '*)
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
cp /bin/bash "$fixture/candidate"
printf 'relaygauge:estimate-only:v1' >>"$fixture/candidate"
cp "$fixture/candidate" "$fixture/safe"
printf 'baseline' >>"$fixture/safe"
target="$fixture/relaygauge"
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
interactive_deploy() {
  local status=0
  printf '%s' "$2" | SHELL=/bin/bash script -qec './deploy/deploy-local.sh --deploy' /dev/null >"$fixture/log" 2>&1 || status=$?
  if [[ $status != "$1" ]]; then cat "$fixture/log"; exit 1; fi
}
run 0 --help
# Upgrade refuses to start before migration credentials are configured.
run 1 --upgrade
grep -Fq RELAYGAUGE_DB_MIGRATION_CNF "$fixture/log"
# The first cutover has no database marker yet. A valid, private operator
# attestation must pass that gate; the intentionally incomplete schema reply
# below stops before any service stop or DDL.
cat >"$fixture/mysql.json" <<'JSON'
{"database":"fixturedb","expected_target":{"server_uuid":"fixture-uuid","database_id":"0123456789abcdef0123456789abcdef"}}
JSON
printf '[client]\nuser=fixture\n' >"$fixture/migration.cnf"
chmod 600 "$fixture/migration.cnf"
expires=$(date -u -d '+10 minutes' +%Y-%m-%dT%H:%M:%SZ)
cat >"$fixture/endpoint-upgrade.json" <<JSON
{"database_id":"0123456789abcdef0123456789abcdef","nodes":["fixture-node"],"old_fenced":true,"writes_blocked":true,"drained":true,"expires":"$expires"}
JSON
chmod 600 "$fixture/endpoint-upgrade.json"
export RELAYGAUGE_DB_MIGRATION_CNF="$fixture/migration.cnf"
cat >"$fixture/mysql" <<'MOCK'
#!/usr/bin/env bash
query=
for arg in "$@"; do [[ $arg == --execute=* ]] && query=${arg#--execute=}; done
case "$query" in
  *'@@server_uuid'*) printf 'fixture-uuid\tfixturedb\n' ;;
  *"table_name='independent_node_cutover'"*) echo 0 ;;
  *) echo malformed ;;
esac
MOCK
chmod +x "$fixture/mysql"
echo inactive >"$fixture/state"
run 1 --upgrade
grep -Fq '目标数据库结构检查结果格式异常' "$fixture/log"
! grep -Eq '首次节点切换确认无效|endpoint-upgrade.json' "$fixture/log"
[[ $(cat "$fixture/state") == inactive ]]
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
printf 'relaygauge:multi-endpoint:v1' >>"$fixture/candidate"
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
