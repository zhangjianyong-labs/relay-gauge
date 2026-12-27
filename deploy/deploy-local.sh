#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  echo "用法：$0 --check | --deploy | --upgrade | --rollback" >&2
  exit 2
}

mode=${1:-}
shift || true
[[ $# == 0 ]] || usage
[[ $mode == --check || $mode == --deploy || $mode == --upgrade || $mode == --rollback ]] || usage

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
source deploy/load-config.sh
require_deploy_vars RELAYGAUGE_LOCAL_TUNNEL_SERVICE RELAYGAUGE_LOCAL_PORT
source deploy/timing.sh
source deploy/estimate-only.sh
timing_start 本机 核验环境
trap 'timing_finish "$?"' EXIT

service=relaygauge.service
tunnel=$RELAYGAUGE_LOCAL_TUNNEL_SERVICE
url=http://127.0.0.1:$RELAYGAUGE_LOCAL_PORT/login

fail() { echo "$*" >&2; exit 1; }
for tool in systemctl curl flock sha256sum awk ss pgrep install date mkdir mktemp mv rm cp go sleep chmod grep; do
  command -v "$tool" >/dev/null || fail "缺少命令 $tool。"
done

exec_start=$(systemctl --user show "$service" --property=ExecStart --value) || fail "无法读取 $service 配置。"
[[ $exec_start =~ (^|[[:space:]])-secure-cookie([;[:space:]]|$) ]] ||
  fail "$service 缺少 -secure-cookie；经 HTTPS 反向代理访问时请修复服务单元，执行 daemon-reload 并重启服务。"
target=${exec_start#*path=}
target=${target%%[[:space:]]*}
[[ $target == */relaygauge && -f $target && -x $target && ! -L $target ]] ||
  fail "无法从 $service 配置定位可更新的 relaygauge 程序。"
target_dir=${target%/*}
config_dir=$(awk '
  {
    for (i = 1; i < NF; i++) {
      if ($i == "-config-dir") {
        print $(i + 1)
        exit
      }
    }
  }
' <<<"$exec_start")
config_dir=${config_dir%;}
[[ $config_dir == /* ]] || fail "无法从 $service 配置定位绝对路径的数据库配置目录。"
releases="$target_dir/.relaygauge-releases"
previous_file="$releases/previous-good"
[[ -d $config_dir && ! -L $config_dir ]] || fail "本机配置目录不存在或是符号链接。"

matches_service_pid() { [[ $1 =~ ^[1-9][0-9]*$ && /proc/$1/exe -ef "$target" ]]; }

ready_check() {
  local pid
  systemctl --user is-active --quiet "$service" || return 1
  pid=$(systemctl --user show "$service" --property=MainPID --value) || return 1
  matches_service_pid "$pid" || return 1
  [[ $(curl -q --noproxy '*' --max-time 3 -s -o /dev/null -w '%{http_code}' "$url") == 200 ]]
}

wait_ready() {
  local attempt
  for ((attempt=0; attempt<30; attempt++)); do
    ready_check && return 0
    sleep 1
  done
  ready_check
}

hash_file() { sha256sum -- "$1" | awk '{print $1}'; }
release_path() { printf '%s/%s/relaygauge' "$releases" "$1"; }

save_release() {
  local source=$1 digest=$2 destination directory
  directory="$releases/$digest"
  destination="$directory/relaygauge"
  mkdir -p -m 700 -- "$directory"
  if [[ -e $destination ]]; then
    [[ -f $destination && ! -L $destination && $(hash_file "$destination") == "$digest" ]] ||
      fail "版本留存文件校验失败：$destination"
    return
  fi
  install -m 755 -- "$source" "$destination.tmp.$$"
  mv -T -- "$destination.tmp.$$" "$destination"
}

write_previous() {
  local digest=$1 temporary="$releases/previous-good.tmp.$$"
  if [[ -n $digest ]]; then
    printf '%s\n' "$digest" >"$temporary"
    chmod 600 "$temporary"
    mv -T -- "$temporary" "$previous_file"
  else
    rm -f -- "$previous_file"
  fi
}

install_binary() {
  local source=$1 temporary="$target_dir/.relaygauge-install.$$"
  install -m 755 -- "$source" "$temporary" || return 1
  safe_release "$temporary" "$2" || { rm -f -- "$temporary"; return 1; }
  mv -T -- "$temporary" "$target"
}

systemctl --user is-active --quiet "$tunnel" || fail "$tunnel 未运行。请保持数据库隧道在线。"
[[ -f $config_dir/mysql.json && -f $config_dir/master-key ]] || fail "缺少数据库配置或主密钥文件。"

stop_local() {
  stop_for_replacement "$service" "$RELAYGAUGE_LOCAL_PORT" --user || return 1
  if pgrep -x relaygauge >/dev/null; then return 1; else [[ $? == 1 ]]; fi
}

supports_drain() { LC_ALL=C grep -aFq 'relaygauge:local-drain:v1' -- "$1"; }

# Keep fd 8 locked across the transition to systemctl stop. A timeout must
# exit before the automatic rollback trap (which would itself stop the unit).
wait_relay_idle() {
  local pid state seconds=${RELAYGAUGE_LOCAL_DRAIN_SECONDS-120}
  timing_phase 等待中转请求结束
  [[ $seconds =~ ^[1-9][0-9]{0,4}$ ]] || fail 'RELAYGAUGE_LOCAL_DRAIN_SECONDS 必须是 1 到 99999 的整数。'
  pid=$(systemctl --user show "$service" --property=MainPID --value) || fail '无法读取本机服务进程。'
  if [[ $pid == 0 ]]; then
    state=$(systemctl --user show "$service" --property=ActiveState --value) || fail '无法读取本机服务状态。'
    [[ $state == inactive || $state == failed ]] || fail '无法确认本机服务已停止。'
    return
  fi
  matches_service_pid "$pid" || fail '当前服务进程与目标程序不符。'
  supports_drain "$target" || fail '旧版无法自动判断在途请求。请先准备回滚点，暂停接入、排空并停止旧服务后重试。'
  exec 8<"/proc/$pid/fd" || fail '无法打开中转请求锁。'
  flock -x -w "$seconds" -E 42 8 || {
    if [[ $? == 42 ]]; then fail "等待在途中转请求结束超时（${seconds} 秒），未停止服务或替换程序。"; fi
    fail '无法锁定中转请求，未停止服务或替换程序。'
  }
  [[ $(systemctl --user show "$service" --property=MainPID --value) == "$pid" &&
     /proc/$pid/fd -ef /proc/$$/fd/8 ]] && matches_service_pid "$pid" || fail '等待期间服务进程发生变化，请重新核对。'
}

if [[ $mode == --rollback ]]; then
  timing_phase 校验回滚版本
  exec 9>"$target_dir/.relaygauge-deploy.lock"
  flock -n 9 || fail "已有本机部署操作正在运行。"
  rollback_allowed "$config_dir" || fail '请先撤销升级确认并核对迁移状态。'
  load_safe_previous
  current_digest=$(hash_file "$target")
  current_was_healthy=false
  timing_phase 检查当前服务
  ready_check && compatible_build "$target" && current_was_healthy=true
  timing_phase 保存当前版本
  if [[ $current_was_healthy == true ]]; then save_release "$target" "$current_digest"; fi
  wait_relay_idle
  timing_phase 停止服务
  stop_local || fail '无法确认本机服务、进程及端口已停止，拒绝回滚。'
  exec 8<&-
  timing_phase 安装回滚版本
  install_binary "$rollback_binary" "$previous"
  timing_phase 启动回滚版本
  if ! start_rollback "$config_dir" "$service" --user || ! { timing_phase 等待服务就绪; wait_ready; }; then
    stop_local || fail '回滚失败且无法确认服务已停止，请人工核对。'
    fail "回滚版本未通过健康检查，服务已停止。目标程序已恢复为回滚版本。"
  fi
  timing_phase 更新版本记录
  if [[ $current_was_healthy == true ]]; then
    write_previous "$current_digest"
  else
    write_previous "$previous"
  fi
  echo "本机已回滚到健康版本 $previous。"
  exit 0
fi

work=$(mktemp -d "$target_dir/.relaygauge-deploy.XXXXXXXX")
upgrade_work=
proof="$config_dir/endpoint-upgrade.json"
upgrade_step() { python3 -I deploy/local-upgrade.py "$1" "$config_dir" "$upgrade_work"; }
remove_proof() {
  if [[ -n $upgrade_work && ! -L $proof && $proof -ef $upgrade_work/proof ]]; then
    rm -- "$proof" || return 1
  fi
}
cleanup_work() {
  if [[ -n $upgrade_work ]]; then
    remove_proof || echo '请检查临时升级确认。' >&2
    rm -rf -- "$upgrade_work"
  fi
  rm -rf -- "$work"
}
trap 'timing_finish "$?"; cleanup_work' EXIT
timing_phase 构建程序
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false \
  -ldflags "-X relaygauge/internal/relaygauge.LocalDrainCapability=relaygauge:local-drain:v1" -o "$work/relaygauge" ./cmd/relaygauge
compatible_build "$work/relaygauge" || fail "候选程序不支持仅估算和多端点。"
supports_drain "$work/relaygauge" || fail "候选程序不支持等待中转请求结束。"
timing_phase 核验数据库
"$work/relaygauge" -config-dir "$config_dir" -check-db

if [[ $mode == --check ]]; then
  timing_phase 检查当前服务
  ready_check || fail "本机服务或登录页健康检查失败。"
  echo "本机预检通过。未停止服务或修改程序。"
  exit 0
fi

timing_phase 检查当前服务
exec 9>"$target_dir/.relaygauge-deploy.lock"
flock -n 9 || fail "已有本机部署操作正在运行。"
previous=
current_was_healthy=false
if ready_check; then
  current_was_healthy=true
else
  state=$(systemctl --user show "$service" --property=ActiveState --value) || fail "无法读取本机服务状态。"
  [[ $state == inactive || $state == failed ]] || fail "本机服务未通过健康检查，拒绝替换。"
fi
timing_phase 校验回滚版本
if [[ $current_was_healthy == true ]] && compatible_build "$target"; then
  previous=$(hash_file "$target")
  save_release "$target" "$previous"
else
  load_safe_previous
fi
if [[ $mode == --upgrade ]]; then
  require_deploy_vars RELAYGAUGE_BACKUP_DIR RELAYGAUGE_BACKUP_CNF RELAYGAUGE_UPGRADE_GATE
  for tool in python3 mysql mysqldump timeout; do command -v "$tool" >/dev/null || fail "缺少命令 $tool。"; done
  [[ ! -e $proof && ! -L $proof ]] || fail '已有迁移确认，拒绝覆盖。'
  upgrade_work=$(mktemp -d "$config_dir/.upgrade.XXXXXXXX")
  timing_phase 暂停接入并排空任务
  upgrade_step pause || fail '请核对入口暂停状态；未替换程序。'
else
  wait_relay_idle
fi
rollback_on_exit=$current_was_healthy
# Do not start any build on a database that has not been backed up yet.
if [[ $mode == --upgrade ]]; then rollback_on_exit=false; fi
rollback_deploy() {
  local status=$?
  trap - EXIT HUP INT TERM
  if [[ $rollback_on_exit == true ]]; then
    timing_phase 自动回滚 "$status"
    local recovery_status=1
    if ! stop_local; then
      echo '无法确认候选已停止，拒绝替换程序，请人工核对。' >&2
    elif ! remove_proof || ! rollback_allowed "$config_dir"; then
      echo '存在未撤销的升级确认，拒绝启动回滚版本。' >&2
    elif ! install_binary "$(release_path "$previous")" "$previous"; then
      echo "候选部署失败，恢复程序文件失败，请检查 $target。" >&2
    elif start_rollback "$config_dir" "$service" --user >/dev/null 2>&1 && wait_ready; then
      recovery_status=0
      echo "候选部署失败，已自动恢复并启动健康版本 $previous。" >&2
    elif stop_local; then
      echo '无法启动或验证回滚程序，服务已停止。' >&2
    else
      echo '回滚失败且无法确认服务已停止，请人工核对。' >&2
    fi
    timing_finish "$recovery_status"
  else
    timing_finish "$status"
  fi
  if [[ $mode == --upgrade && $status != 0 ]]; then
    echo '升级中断，未自动恢复接入或还原数据库，请核对服务及迁移状态。' >&2
  fi
  cleanup_work
  exit "$status"
}
trap rollback_deploy EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

timing_phase 停止服务
stop_local || fail '无法确认本机服务、进程及端口已停止，拒绝替换程序。'
exec 8<&-
if [[ $mode == --upgrade ]]; then
  timing_phase 验证隔离并备份
  upgrade_step backup
fi
rollback_on_exit=true
timing_phase 安装新版本
install_binary "$work/relaygauge" "$(hash_file "$work/relaygauge")"
timing_phase 启动服务
systemctl --user start "$service" || fail "候选程序启动失败。"
timing_phase 等待服务就绪
wait_ready || fail "候选服务或登录页健康检查失败。"
if [[ $mode == --upgrade ]]; then
  timing_phase 复核迁移状态
  upgrade_step verify
  ready_check || fail '升级后服务未就绪。'
  remove_proof
  [[ ! -e $proof && ! -L $proof ]] || fail '升级确认文件已被替换。'
fi
timing_phase 更新版本记录
write_previous "$previous"
rollback_on_exit=false
if [[ $mode == --upgrade ]]; then
  timing_phase 恢复接入
  timeout -k 10s 60s "$RELAYGAUGE_UPGRADE_GATE" resume >/dev/null 2>&1 || fail '已升级，恢复接入失败。'
fi
echo "本机部署成功。上一个健康版本为 ${previous:-无}。"
