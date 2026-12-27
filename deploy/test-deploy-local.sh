#!/usr/bin/env bash
# 仅使用临时目录和模拟命令。用 Bash 进程验证真实的 /proc/PID/exe 检查。
set -euo pipefail
cd "$(dirname "$0")/.."
export fixture
unset RELAYGAUGE_SAFE_ROLLBACK_SHA256 RELAYGAUGE_LOCAL_DRAIN_SECONDS
fixture=$(mktemp -d)
cleanup() {
  if [[ -s $fixture/pid ]]; then kill "$(cat "$fixture/pid")" 2>/dev/null || true; fi
  rm -rf "$fixture"
}
trap cleanup EXIT
export real_flock
real_flock=$(command -v flock)
export PATH="$fixture:$PATH"
export RELAYGAUGE_DEPLOY_CONFIG="$fixture/deploy.env"
cat >"$RELAYGAUGE_DEPLOY_CONFIG" <<'CONFIG'
RELAYGAUGE_LOCAL_TUNNEL_SERVICE=fixture-db-tunnel.service
RELAYGAUGE_LOCAL_PORT=29100
RELAYGAUGE_UPGRADE_GATE="$fixture/gate"
RELAYGAUGE_BACKUP_CNF="$fixture/backup.cnf"
RELAYGAUGE_BACKUP_DIR="$fixture/backups"
CONFIG
touch "$fixture"/{mysql.json,master-key}
cat >"$fixture/flock" <<'MOCK'
#!/usr/bin/env bash
set -eu
if [[ $1 == -x && -e $fixture/check-lock ]]; then
  # Signal only once a real nonblocking attempt has found a busy lock.
  if "$real_flock" -xn 8; then exit 1; fi
  touch "$fixture/waiting"
fi
exec "$real_flock" "$@"
MOCK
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
    if [[ -e check-lock ]]; then
      exec 6<"/proc/$(cat pid)/fd"
      if flock -sn 6; then exit 1; fi
      rm check-lock
    fi
    if [[ -e stop-fails && -e unexpected && -s pid ]] && cmp -s relaygauge candidate; then exit 1; fi
    if [[ -e add-proof ]]; then touch endpoint-upgrade.json; fi
    if [[ -s pid ]]; then kill "$(cat pid)"; rm pid; fi
    echo inactive >state ;;
  *' start '*)
    if [[ -f reject ]] && cmp -s relaygauge candidate; then exit 1; fi
    if [[ -f endpoint-upgrade.json ]]; then echo proof >>events; touch activated; fi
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
# relaygauge:local-drain:v1
[[ $3 == -check-db ]] || exit 1
exec cp "$fixture/candidate" "$0"
CHECK
chmod +x "$2"
MOCK
printf '#!/bin/bash\necho 200\n' >"$fixture/curl"
printf '#!/bin/bash\ncat "$fixture/port"\n' >"$fixture/ss"
printf '#!/bin/bash\nexit 1\n' >"$fixture/pgrep"
chmod +x "$fixture"/{systemctl,go,curl,ss,pgrep,flock}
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
  ./deploy/deploy-local.sh "$2" >"$fixture/log" 2>&1 || status=$?
  if [[ $status != "$1" ]]; then cat "$fixture/log"; exit 1; fi
}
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
printf 'relaygauge:multi-endpoint:v1' >>"$fixture/safe"
printf 'relaygauge:multi-endpoint:v1 relaygauge:local-drain:v1' >>"$fixture/candidate"
export RELAYGAUGE_SAFE_ROLLBACK_SHA256=$(sha256sum "$fixture/safe" | awk '{print $1}')
mkdir -p "$releases/$RELAYGAUGE_SAFE_ROLLBACK_SHA256"
cp "$fixture/safe" "$releases/$RELAYGAUGE_SAFE_ROLLBACK_SHA256/relaygauge"
touch "$fixture/reject"
run 1 --deploy
cmp "$fixture/safe" "$target"
[[ $(cat "$fixture/state") == active ]]
rm "$fixture/reject"
# Legacy processes have no admission lock. Drain externally for the first cutover.
run 1 --deploy
grep -Fq '旧版无法自动判断' "$fixture/log"
[[ $(cat "$fixture/state") == active ]]
systemctl --user stop relaygauge.service
run 0 --deploy
unset RELAYGAUGE_SAFE_ROLLBACK_SHA256
run 0 --check
pid=$(cat "$fixture/pid")
prior=$(cat "$previous")
exec 7<"/proc/$pid/fd"
flock -s 7
RELAYGAUGE_LOCAL_DRAIN_SECONDS=0 run 1 --deploy
grep -Fq 'RELAYGAUGE_LOCAL_DRAIN_SECONDS' "$fixture/log"
for mode in --deploy --rollback; do
  RELAYGAUGE_LOCAL_DRAIN_SECONDS=1 run 1 "$mode"
  grep -Fq '中转请求结束超时' "$fixture/log"
  [[ $(cat "$fixture/pid") == "$pid" && $(cat "$previous") == "$prior" && /proc/$pid/exe -ef $target ]]
done
# Confirm the waiter rechecks MainPID, then holds the lock through stop.
for scenario in pid_changed normal_stop; do
  expected=0
  if [[ $scenario == pid_changed ]]; then expected=1; fi
  touch "$fixture/check-lock"
  (RELAYGAUGE_LOCAL_DRAIN_SECONDS=8 run "$expected" --deploy) 7<&- &
  waiter=$!
  for ((i=0; i<100; i++)); do
    if [[ -e $fixture/waiting ]]; then break; fi
    sleep 0.05
  done
  [[ -e $fixture/waiting && $(cat "$fixture/pid") == "$pid" ]]
  if [[ $scenario == pid_changed ]]; then touch "$fixture/changed"; fi
  exec 7<&-
  wait "$waiter"
  rm "$fixture/waiting"
  if [[ $scenario == pid_changed ]]; then
    grep -Fq '进程发生变化' "$fixture/log"
    [[ -e $fixture/check-lock && $(cat "$fixture/pid") == "$pid" ]]
    rm "$fixture/changed"
    exec 7<"/proc/$pid/fd"
    flock -s 7
  fi
done
[[ ! -e $fixture/check-lock ]]
digest=$(sha256sum "$fixture/candidate" | awk '{print $1}')
[[ $(cat "$previous") == "$digest" ]]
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

# The local upgrade controller must have an external fence and a verified
# snapshot before installing a build. Exercise only disposable credentials.
mkdir -m 700 "$fixture/backups"
touch "$fixture/backup.cnf"
chmod 600 "$fixture/backup.cnf"
printf '%032d\n' 1 >"$fixture/node-id"
printf '{"database":"example","unix_socket":"/example/mysql.sock","expected_target":{"database":"example","server_uuid":"example","account":"app@localhost","database_id":"%032d"}}\n' 2 >"$fixture/mysql.json"
cat >"$fixture/gate" <<'GATE'
#!/bin/bash
set -eu
echo "$1" >>"$fixture/events"
case "$1" in
  pause) [[ $(cat "$fixture/state") == active ]] ;;
  fenced) [[ $(cat "$fixture/state") == inactive && ! -e $fixture/unfenced ]]
          if [[ -e $fixture/remove-key ]]; then rm -f "$fixture/master-key"; fi
          printf '{"database_id":"%032d","nodes":["%032d"],"old_fenced":true}\n' 2 1 ;;
  resume) [[ ! -e $fixture/endpoint-upgrade.json && $(cat "$fixture/state") == active ]] ;;
  *) exit 1 ;;
esac
GATE
cat >"$fixture/mysql" <<'MYSQL'
#!/bin/bash
set -eu
case "$*" in
  *'@@server_uuid'*) printf 'example\texample\t%032d\t' 2
    if [[ -f $fixture/shared-account ]]; then echo app@localhost; else echo backup@localhost; fi ;;
  *'PRIVILEGES'*) echo 2 ;;
  *'information_schema.tables'*) printf 'table\tendpoint_migration\ntable\tendpoint_workers\ntable\trelaygauge_database_identity\ntrigger\tfixture_update\n' ;;
  *'IS_USED_LOCK'*) if [[ $(cat "$fixture/state") == active ]]; then
    if [[ -f $fixture/unexpected ]]; then printf '%032d\n' 3; else printf '%032d\n' 1; fi
    fi ;;
  *'SELECT phase'*) if [[ -f $fixture/frozen ]]; then echo frozen; elif [[ -f $fixture/activated ]]; then echo active; else echo legacy; fi ;;
  *'generation_jobs'*) echo poll >>"$fixture/events"
    if [[ -e $fixture/busy ]]; then rm "$fixture/busy"; echo 1; else echo 0; fi ;;
  *) exit 1 ;;
esac
MYSQL
cat >"$fixture/mysqldump" <<'DUMP'
#!/bin/bash
if [[ -e $fixture/change-key ]]; then echo replaced >"$fixture/master-key"; fi
printf 'CREATE TABLE `endpoint_workers` (\n);\nCREATE TABLE `endpoint_migration` (\n);\n'
printf 'CREATE TABLE `relaygauge_database_identity` (\n);\n'
if [[ ! -f $fixture/empty ]]; then printf 'INSERT INTO `relaygauge_database_identity` VALUES (1,\x27%032d\x27);\n' 2; fi
if [[ ! -f $fixture/partial ]]; then printf '/*!50003 CREATE*/ /*!50003 TRIGGER `fixture_update` BEFORE UPDATE ON `endpoint_migration` */;;\n'; fi
DUMP
chmod 700 "$fixture"/{gate,mysql,mysqldump}
echo "$digest" >"$previous"
touch "$fixture/endpoint-upgrade.json"
run 1 --upgrade
run 1 --rollback
[[ -e $fixture/endpoint-upgrade.json && ! -e $fixture/events ]]
rm "$fixture/endpoint-upgrade.json"
touch "$fixture/add-proof"
run 1 --rollback
[[ -f $fixture/endpoint-upgrade.json && $(cat "$fixture/state") == inactive ]]
rm "$fixture/endpoint-upgrade.json" "$fixture/add-proof"
systemctl --user start relaygauge.service
touch "$fixture/shared-account"
run 1 --upgrade
[[ ! -e $fixture/events ]]
rm "$fixture/shared-account"
touch "$fixture/frozen"
run 1 --upgrade
[[ ! -e $fixture/events ]]
rm "$fixture/frozen"
touch "$fixture/unfenced"
run 1 --upgrade
[[ ! -e $fixture/endpoint-upgrade.json && ! -e $fixture/activated ]]
[[ $(cat "$fixture/state") == inactive ]]
systemctl --user start relaygauge.service
rm "$fixture/unfenced"
for change in remove-key change-key; do
  touch "$fixture/$change"
  run 1 --upgrade
  [[ ! -e $fixture/activated && ! -e $fixture/endpoint-upgrade.json && $(cat "$fixture/state") == inactive ]]
  [[ -z $(find "$fixture/backups" -name COMPLETE) ]]
  rm "$fixture/$change"
  : >"$fixture/master-key"
  systemctl --user start relaygauge.service
done
touch "$fixture/partial"
run 1 --upgrade
[[ ! -e $fixture/endpoint-upgrade.json && ! -e $fixture/activated ]]
[[ -z $(find "$fixture/backups" -name COMPLETE) ]]
[[ $(cat "$fixture/state") == inactive ]]
systemctl --user start relaygauge.service
rm "$fixture/partial"
touch "$fixture/empty"
run 1 --upgrade
[[ ! -e $fixture/activated && -z $(find "$fixture/backups" -name COMPLETE) ]]
systemctl --user start relaygauge.service
rm "$fixture/empty"
touch "$fixture/reject"
run 1 --upgrade
[[ ! -e $fixture/activated && ! -e $fixture/endpoint-upgrade.json ]]
[[ $(cat "$fixture/state") == active && $(tail -1 "$fixture/events") != resume ]]
rm "$fixture/reject"
: >"$fixture/events"
touch "$fixture/busy"
run 0 --upgrade
[[ $(paste -sd, "$fixture/events") == pause,poll,poll,fenced,poll,fenced,poll,proof,resume ]]
[[ -e $fixture/activated && ! -e $fixture/endpoint-upgrade.json ]]
[[ $(tail -1 "$fixture/events") == resume ]]
[[ $(find "$fixture/backups" -name COMPLETE | wc -l) == 2 ]]
# Already active: no fresh cutover assertion, and a login page alone isn't readiness.
touch "$fixture/unexpected"
run 1 --upgrade
[[ $(tail -1 "$fixture/events") != resume ]]
rm "$fixture/unexpected"
run 0 --upgrade
[[ $(tail -1 "$fixture/events") == resume && $(grep -c '^proof$' "$fixture/events") == 1 ]]
# A live candidate that fails to stop must not be overwritten by rollback.
printf next >>"$fixture/candidate"
touch "$fixture/unexpected" "$fixture/stop-fails"
run 1 --upgrade
cmp "$fixture/candidate" "$target"
[[ $(cat "$fixture/state") == active && $(tail -1 "$fixture/events") != resume ]]
echo '本机部署回归通过'
