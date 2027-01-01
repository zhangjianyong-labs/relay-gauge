#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  cat <<EOF
用法：$0 <选项>（每次只选一项）

  --check      部署前构建候选程序，核验数据库身份、服务健康和回滚来源。
               不替换程序，不重启服务。
  --deploy     发布当前工作区版本，无安全回滚版本时须确认接受无法自动回滚的风险。
  --deploy-main SHA
               仅从干净的 main 分支指定合并 SHA 发布；拒绝 reg、任务分支和未提交工作区。
  --upgrade    停止旧服务、执行数据库升级 DDL、安装并检查新版；失败时保持服务停止。
  --rollback   手动切回已校验的安全版本并重启。不重新构建，不还原数据库。
  -h, --help   显示本说明，无需部署配置。

日常发布：先运行 --check，通过后再运行 --deploy。
部署和回滚直接重启服务，不等待中转请求结束，可能中断请求。构建包含未提交的改动。
操作手册：docs/deployment.md
EOF
}

[[ $# == 1 || ( $# == 2 && $1 == --deploy-main ) ]] || { usage >&2; exit 2; }
mode=$1
release_sha=${2:-}
release_main=false
if [[ $mode == --deploy-main ]]; then
  [[ $# == 2 ]] || { usage >&2; exit 2; }
  mode=--deploy
  release_main=true
fi
case $mode in
  -h|--help) usage; exit 0 ;;
  --check|--deploy|--upgrade|--rollback) ;;
  *) usage >&2; exit 2 ;;
esac

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
if [[ $release_main == true ]]; then
  python3 -I -B scripts/release_source.py "$PWD" "$release_sha" >/dev/null || exit 1
fi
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
  [[ ! -L $releases && ! -L $directory ]] || fail '版本留存目录不能是符号链接。'
  mkdir -p -m 700 -- "$releases" "$directory"
  if [[ -e $destination || -L $destination ]]; then
    safe_release "$destination" "$digest" ||
      fail '版本留存文件校验失败，请核对留存版本的完整性和兼容性。'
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

confirm_deploy() {
  local answer
  [[ -t 0 ]] || fail '需要在交互终端确认，未停止服务或替换程序。'
  read -r -p "[本机] $1 [y/N]: " answer && [[ $answer == [yY] ]] ||
    fail '已取消部署，未停止服务或替换程序。'
}

verify_stop_target() {
  local pid state
  pid=$(systemctl --user show "$service" --property=MainPID --value) || fail '无法读取本机服务进程。'
  if [[ $pid == 0 ]]; then
    state=$(systemctl --user show "$service" --property=ActiveState --value) || fail '无法读取本机服务状态。'
    [[ $state == inactive || $state == failed ]] || fail '无法确认本机服务已停止。'
    return
  fi
  matches_service_pid "$pid" || fail '当前服务进程与目标程序不符。'
}

# Database DDL is intentionally separate from ordinary --deploy. Once any DDL
# has committed, never use the generic EXIT rollback trap to restart an old
# binary against the new schema.
run_upgrade() {
  local migration_cnf=${RELAYGAUGE_DB_MIGRATION_CNF:-}
  local mode_bits target_json expected_db expected_server expected_database_id actual_target actual_server actual_db
  local request_columns request_names request_count request_node request_index ranking_columns ranking_triggers ranking_tables
  local daily_table daily_model daily_crc daily_crc_type status_active
  local cutover_table cutover_ready cutover_rollback_epoch=''
  local cutover_file="$config_dir/endpoint-upgrade.json"
  local need_requests=false need_ranking=false need_daily=false digest archived_previous
  local cutover_proof_digest=''
  local upgrade_marker="$target_dir/.relaygauge-upgrade-in-progress" marker_id service_state
  local tool table column_present
  local -a ranking_source_tables=()

  for tool in mysql python3 stat env; do
    command -v "$tool" >/dev/null || fail "--upgrade 缺少命令 $tool。"
  done
  [[ -n $migration_cnf ]] || fail '请在私有部署配置中设置 RELAYGAUGE_DB_MIGRATION_CNF，指向权限为 0600 的 MySQL 迁移账号配置文件。'
  # Pin a self-contained configuration for all connections, including after
  # the operator prompt. The private build directory is removed on exit.
  python3 - "$migration_cnf" "$work/migration.cnf" <<'PY' || fail '无法固定迁移配置，升级未继续。'
import os, stat, sys
try:
    with os.fdopen(os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode):
            raise OSError()
        if stat.S_IMODE(info.st_mode) != 0o600:
            raise SystemExit("迁移账号配置权限必须严格为 0600。")
        data = source.read()
        if any(line.lstrip().startswith(b"!") for line in data.splitlines()):
            raise SystemExit("迁移账号配置必须独立，不能包含外部配置。")
        with os.fdopen(os.open(sys.argv[2], os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "wb") as target:
            target.write(data)
except OSError:
    raise SystemExit("迁移账号配置必须是当前用户可读的普通文件，且不能是符号链接。")
PY
  migration_cnf="$work/migration.cnf"

  target_json=$(python3 - "$config_dir/mysql.json" <<'PY'
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        cfg = json.load(f)
    db = cfg["database"]
    server = cfg["expected_target"]["server_uuid"]
    account = cfg["expected_target"]["account"]
    if not isinstance(db, str) or not db or any(c in db for c in "\t\r\n"):
        raise ValueError()
    if not isinstance(server, str) or not server or any(c in server for c in "\t\r\n"):
        raise ValueError()
    if not isinstance(account, str) or not account or any(c in account for c in "\t\r\n"):
        raise ValueError()
    print(db)
    print(server)
    print(account)
except Exception:
    raise SystemExit("mysql.json 缺少有效的 database、expected_target.server_uuid 或 account")
PY
  ) || fail '无法读取 mysql.json 中的目标数据库身份。'
  local -a target_info
  mapfile -t target_info <<<"$target_json"
  [[ ${#target_info[@]} == 3 ]] || fail '无法读取预期数据库身份。'
  expected_db=${target_info[0]}
  expected_server=${target_info[1]}
  expected_database_id=$(python3 - "$config_dir/mysql.json" <<'PY'
import json, re, sys
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        value = json.load(f)["expected_target"]["database_id"]
    if not isinstance(value, str) or not re.fullmatch(r"[0-9a-f]{32}", value):
        raise ValueError()
    print(value)
except Exception:
    raise SystemExit("mysql.json 缺少有效的 expected_target.database_id")
PY
  ) || fail '无法读取 mysql.json 中的数据库身份编号。'

  # --defaults-file alone still accepts .mylogin.cnf. MySQL 8.0 lacks
  # --no-login-paths. Both possible login paths have a non-directory parent.
  timing_phase 核验客户端登录文件隔离
  local client version isolation_error='无法确认 MySQL 客户端登录文件隔离，请检查 8.0 或 8.4 客户端。本次未执行停服或 DDL。'
  client=$(type -P mysql) || fail "$isolation_error"
  [[ -c /dev/null ]] || fail "$isolation_error"
  local -a mysql_cmd=(env -i HOME=/dev/null MYSQL_TEST_LOGIN_FILE=/dev/null/.mylogin.cnf "$client")
  local -a login_options=()
  version=$("${mysql_cmd[@]}" --no-defaults --version 2>/dev/null) || fail "$isolation_error"
  [[ $version =~ (^|/)mysql[[:space:]]+Ver[[:space:]]+8\.(0|4)\.[0-9]+ && $version != *MariaDB* ]] ||
    fail "$isolation_error"
  if [[ ${BASH_REMATCH[2]} == 4 ]]; then
    login_options=(--no-login-paths)
    "${mysql_cmd[@]}" --no-defaults "${login_options[@]}" --version >/dev/null 2>&1 || fail "$isolation_error"
  fi
  migration_mysql() {
    "${mysql_cmd[@]}" --defaults-file="$migration_cnf" "${login_options[@]}" --batch --database="$expected_db" "$@" 2>/dev/null
  }
  migration_query() {
    migration_mysql --skip-column-names --silent --execute="$1"
  }
  # Keep identity values in separate result columns. The mysql CLI escapes a
  # literal tab embedded in CONCAT as `\t` in batch mode, so a concatenated
  # field cannot be reliably split by Bash's tab-delimited read.
  timing_phase 核验迁移目标身份
  actual_target=$(migration_query 'SELECT @@server_uuid,DATABASE()') ||
    fail '迁移账号无法连接目标数据库；未停止服务或执行 DDL。'
  IFS=$'\t' read -r actual_server actual_db <<<"$actual_target"
  [[ ${actual_server,,} == ${expected_server,,} && $actual_db == "$expected_db" ]] ||
    fail '迁移账号连接的 MySQL 服务器或数据库与 mysql.json 预期不符；未停止服务或执行 DDL。'

  # Require direct grants on this exact schema. A global grant, a role or a
  # privilege on a similarly named database is not proof of this contract.
  # With wildcard grants, compare the canonical escaped name byte for byte.
  # CHAR(92) keeps the backslash independent of the session SQL mode.
  timing_phase 核验迁移账号权限
  local grant_row migration_account grants
  grant_row=$(migration_query "SELECT CURRENT_USER(), COALESCE((
    SELECT GROUP_CONCAT(privilege_type ORDER BY privilege_type)
    FROM information_schema.schema_privileges
    WHERE BINARY grantee=BINARY CONCAT(QUOTE(SUBSTRING_INDEX(CURRENT_USER(),'@',1)),'@',QUOTE(SUBSTRING_INDEX(CURRENT_USER(),'@',-1)))
      AND BINARY table_schema=BINARY CASE @@GLOBAL.partial_revokes
        WHEN 0 THEN REPLACE(REPLACE(REPLACE(DATABASE(), CHAR(92), CHAR(92,92)),
                            '_', CHAR(92,95)), '%', CHAR(92,37))
        WHEN 1 THEN DATABASE()
      END
  ),'-')") || fail '无法读取目标库迁移授权；本次未执行停服或 DDL。'
  IFS=$'\t' read -r migration_account grants <<<"$grant_row"
  [[ $migration_account == ?*@?* && $migration_account != *@*@* && -n $grants && $grant_row != *$'\n'* ]] ||
    fail '无法确认迁移账号与库级权限；本次未执行停服或 DDL。'
  [[ $migration_account != "${target_info[2]}" ]] ||
    fail '迁移配置正在复用应用账号；请改用独立迁移账号，不要给应用账号授予 ALTER。本次未执行停服或 DDL。'
  require_grants() {
    local privilege
    local -a missing=()
    for privilege in "$@"; do
      [[ ,$grants, == *",$privilege,"* ]] || missing+=("$privilege")
    done
    (( ${#missing[@]} == 0 )) ||
      fail "无法确认迁移账号在目标库的直接库级权限：${missing[*]}。本次未执行停服或 DDL。"
  }
  require_grants SELECT

  request_names=$(python3 - deploy/codex-requests-upgrade.sql <<'PY'
import re, sys
sql = open(sys.argv[1], encoding="utf-8").read()
names = re.findall(r"^\s+ADD\s+(?!KEY\b)([a-zA-Z_][a-zA-Z0-9_]*)\s+", sql, re.M | re.I)
if not names:
    raise SystemExit(1)
print(",".join("'" + name + "'" for name in names))
PY
  ) || fail '无法核对请求表迁移脚本。'
  request_columns=$(python3 - "$request_names" <<'PY'
import sys
print(sys.argv[1].count(",") + 1 if sys.argv[1] else 0)
PY
  ) || fail '无法核对请求表迁移脚本。'
  [[ $request_columns =~ ^[0-9]+$ && $request_columns -gt 0 ]] || fail '请求表迁移脚本格式异常。'

  # A first upgrade cannot have the database cutover row yet: the new runtime
  # writes it only after the schema is upgraded and its short-lived operator
  # attestation is validated. A first cutover therefore requires a private
  # attestation prepared by the operator; this script never signs one itself.
  cutover_table=$(migration_query "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='independent_node_cutover'") ||
    fail '无法核对节点切换状态；服务尚未停止。'
  case $cutover_table in
    1)
      cutover_ready=$(migration_query "SELECT COUNT(*) FROM independent_node_cutover WHERE id=1 AND database_id='$expected_database_id'") ||
        fail '无法核对数据库节点切换身份；服务尚未停止。'
      [[ $cutover_ready == 1 ]] || fail '数据库节点切换标记与当前目标不符；服务尚未停止或执行 DDL。'
      ;;
    0)
      if [[ -e $cutover_file || -L $cutover_file ]]; then
        [[ -f $cutover_file && ! -L $cutover_file && -r $cutover_file ]] ||
          fail '节点切换确认文件必须是当前用户可读的普通文件，且不能是符号链接。'
        mode_bits=$(stat -c '%a' -- "$cutover_file") || fail '无法核对节点切换确认文件权限。'
        [[ $mode_bits == 600 ]] || fail 'endpoint-upgrade.json 权限必须严格为 0600。'
        cutover_rollback_epoch=$(python3 - "$cutover_file" "$expected_database_id" "$config_dir" <<'PY'
import datetime, json, os, re, stat, sys
try:
    with open(sys.argv[1], encoding="utf-8") as f:
        c = json.load(f)
    with open(os.path.join(sys.argv[3], "node-id"), encoding="ascii") as f:
        current_node = f.read().strip()
    if not re.fullmatch(r"[0-9a-f]{32}", current_node):
        raise ValueError()
    expected_nodes = {current_node}
    service_path = os.path.join(sys.argv[3], "service-nodes.json")
    if os.path.exists(service_path):
        if os.path.islink(service_path) or not os.path.isfile(service_path):
            raise ValueError()
        if stat.S_IMODE(os.stat(service_path).st_mode) & 0o077:
            raise ValueError()
        with open(service_path, encoding="utf-8") as f:
            configured = json.load(f)
        if not isinstance(configured, list):
            raise ValueError()
        for item in configured:
            node = item.get("id") if isinstance(item, dict) else None
            if not isinstance(node, str) or not re.fullmatch(r"[0-9a-f]{32}", node):
                raise ValueError()
            expected_nodes.add(node)
    expires = datetime.datetime.fromisoformat(c["expires"].replace("Z", "+00:00"))
    now = datetime.datetime.now(datetime.timezone.utc)
    nodes = c["nodes"]
    if (c["database_id"] != sys.argv[2] or not c["old_fenced"] or
        not c["writes_blocked"] or not c["drained"] or
        not isinstance(nodes, list) or set(nodes) != expected_nodes or
        any(not isinstance(n, str) or not re.fullmatch(r"[0-9a-f]{32}", n) for n in nodes) or
        len(nodes) != len(expected_nodes) or expires <= now or
        expires - now > datetime.timedelta(hours=1)):
        raise ValueError()
    epoch = c.get("rollback_epoch", "")
    if epoch and not re.fullmatch(r"[0-9a-f]{32}", epoch):
        raise ValueError()
    print(epoch)
except Exception:
    raise SystemExit("endpoint-upgrade.json 与当前目标或服务节点清单不匹配，或确认无效")
PY
        ) || fail '首次节点切换确认无效；服务尚未停止或执行 DDL。'
        cutover_proof_digest=$(hash_file "$cutover_file")
      else
        fail '首次节点切换必须先准备与目标数据库相符的 endpoint-upgrade.json；服务尚未停止或执行 DDL。'
      fi
      if [[ -n $cutover_rollback_epoch ]]; then
        local epoch_table epoch_matches
        epoch_table=$(migration_query "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='independent_cutover_epoch'") ||
          fail '无法核对节点切换回退轮次；服务尚未停止。'
        [[ $epoch_table == 1 ]] || fail '确认文件要求回退轮次，但数据库没有对应轮次表；服务尚未停止或执行 DDL。'
        epoch_matches=$(migration_query "SELECT COUNT(*) FROM independent_cutover_epoch WHERE id=1 AND epoch='$cutover_rollback_epoch'") ||
          fail '无法核对节点切换回退轮次；服务尚未停止。'
        [[ $epoch_matches == 1 ]] || fail '节点切换确认的回退轮次已失效；服务尚未停止或执行 DDL。'
      fi
      ;;
    *) fail '数据库节点切换标记状态异常；服务尚未停止或执行 DDL。' ;;
  esac

  # One row per indexed column, not one row per index. Reuse the same
  # ordered signature for preflight and verification after migration.
  local metadata request_state_sql
  request_state_sql="SELECT
 (SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_relay_requests' AND column_name IN ($request_names)),
 (SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_relay_requests' AND column_name='node_id'),
 COALESCE((SELECT CONCAT(
   MAX(CASE WHEN seq_in_index=1 THEN non_unique END), ':',
   MAX(CASE WHEN seq_in_index=1 THEN index_type END), ':',
   GROUP_CONCAT(CONCAT(seq_in_index, ':', COALESCE(column_name, '#expression'), ':', COALESCE(CAST(sub_part AS CHAR), '-'), ':', COALESCE(collation, '-')) ORDER BY seq_in_index SEPARATOR ';')
 ) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='codex_relay_requests' AND index_name='codex_node_active'),'none'),
 (SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_relay_requests' AND column_name='status' AND column_type LIKE '%active%')"
  metadata=$(migration_query "$request_state_sql,
 (SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name IN ('codex_relay_requests','codex_relay_request_stations','codex_relay_request_details','codex_relay_request_usage','codex_relay_request_costs','codex_cache_estimates') AND column_name='ranking_changed'),
 (SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND LEFT(trigger_name,8)='ranking_'),
 (SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='codex_daily_stats'),
 COALESCE((SELECT data_type FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_daily_stats' AND column_name='model'),'none'),
 (SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_daily_stats' AND column_name='data_crc'),
 COALESCE((SELECT column_type FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_daily_stats' AND column_name='data_crc'),'none')") ||
    fail '无法读取目标数据库迁移前结构；服务尚未停止。'
  IFS=$'\t' read -r request_count request_node request_index status_active ranking_columns ranking_triggers daily_table daily_model daily_crc daily_crc_type <<<"$metadata"
  [[ $request_count =~ ^[0-9]+$ && $request_node =~ ^[0-9]+$ &&
     $ranking_columns =~ ^[0-9]+$ && $ranking_triggers =~ ^[0-9]+$ && $daily_table =~ ^[0-9]+$ &&
     $daily_crc =~ ^[0-9]+$ && $status_active =~ ^[0-9]+$ ]] || fail '目标数据库结构检查结果格式异常；服务尚未停止。'

  if (( request_node == 0 )); then
    [[ $request_index == none && $request_count == 0 && $status_active == 0 ]] ||
      fail '请求表迁移状态不完整；请先人工核对数据库。'
    need_requests=true
  elif [[ $request_node == 1 && $request_count == "$request_columns" && $request_index == '1:BTREE:1:node_id:-:A;2:status:-:A;3:id:-:A' && $status_active == 1 ]]; then
    : # Already upgraded.
  else
    fail '请求表处于部分迁移或结构不兼容状态；请先人工核对数据库。'
  fi

  if (( ranking_columns > 0 && ranking_columns <= 6 )); then
    ranking_tables=$(migration_query "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name IN ('codex_relay_requests','codex_relay_request_stations','codex_relay_request_details','codex_relay_request_usage','codex_relay_request_costs','codex_cache_estimates')") ||
      fail '无法核对旧排名来源表；服务尚未停止。'
    [[ $ranking_tables == 6 ]] || fail '旧排名来源表不完整；脚本拒绝执行退役 DDL。'
    need_ranking=true
  elif (( ranking_columns == 0 && ranking_triggers == 0 )); then
    : # Already retired.
  else
    fail '旧排名迁移处于部分状态；脚本拒绝盲目重跑 DDL。'
  fi

  if (( daily_table == 0 )); then
    : # New installs create daily tables during application initialization.
  elif [[ $daily_model == blob && $daily_crc == 1 && $daily_crc_type == 'int unsigned' ]]; then
    : # Already upgraded.
  elif [[ $daily_model == varbinary && $daily_crc == 0 ]] || [[ $daily_model == blob && $daily_crc == 0 ]]; then
    need_daily=true
  else
    fail '日统计表处于部分迁移或结构不兼容状态；请先人工核对数据库。'
  fi

  if [[ $need_requests == true || $need_ranking == true || $need_daily == true ]]; then
    require_grants ALTER CREATE INSERT
  fi
  if [[ $need_ranking == true || $need_daily == true ]]; then require_grants UPDATE; fi
  if [[ $need_ranking == true ]]; then require_grants TRIGGER; fi

  if [[ -e $upgrade_marker || -L $upgrade_marker ]]; then
    [[ -f $upgrade_marker && ! -L $upgrade_marker && $(<"$upgrade_marker") == "$expected_database_id" ]] ||
      fail '发现无法核实的升级状态标记；服务和数据库均未修改，请人工核对。'
  else
    upgrade_marker=
  fi
  timing_phase 检查本机服务
  service_state=active
  if ! ready_check; then
    service_state=$(systemctl --user show "$service" --property=ActiveState --value) || fail '无法读取本机服务状态。'
    [[ -n $upgrade_marker && ( $service_state == inactive || $service_state == failed ) ]] ||
      fail '本机服务或登录页当前不健康；未停止服务或执行 DDL。'
  fi
  exec 9>"$target_dir/.relaygauge-deploy.lock"
  flock -n 9 || fail '已有本机部署操作正在运行。'
  verify_stop_target
  confirm_deploy '我已备份并验证数据库，已阻止所有旧版本节点写入且排空了在途工作；继续升级数据库并只启动新版？'

  digest=$(hash_file "$target")
  save_release "$target" "$digest"
  if [[ -f $previous_file && ! -L $previous_file ]]; then
    archived_previous="$releases/pre-database-upgrade-$digest"
    [[ ! -e $archived_previous && ! -L $archived_previous ]] || fail '升级前版本记录归档目标已存在。'
  fi
  if [[ -z $upgrade_marker ]]; then
    upgrade_marker="$target_dir/.relaygauge-upgrade-in-progress"
    printf '%s\n' "$expected_database_id" >"$upgrade_marker.tmp.$$"
    chmod 600 "$upgrade_marker.tmp.$$"
    mv -T -- "$upgrade_marker.tmp.$$" "$upgrade_marker"
  fi
  timing_phase 停止本机旧服务
  if [[ $service_state != inactive && $service_state != failed ]]; then
    stop_local || fail '无法确认本机服务、进程及端口已停止；未执行 DDL。'
  else
    verify_stop_target
    local listeners
    listeners=$(ss -H -lnt "sport = :$RELAYGAUGE_LOCAL_PORT") || fail '无法核对续跑端口。'
    [[ -z $listeners ]] || fail '续跑端口仍被占用；未执行 DDL。'
    local process_status=0
    pgrep -x relaygauge >/dev/null || process_status=$?
    [[ $process_status == 1 ]] || fail '无法确认旧进程已退出；未执行 DDL。'
  fi

  if [[ $need_requests == true ]]; then
    timing_phase 升级请求表结构
    migration_mysql < deploy/codex-requests-upgrade.sql ||
      fail '请求表 DDL 失败；服务保持停止，请核对数据库结构后再继续。'
  fi
  if [[ $need_ranking == true ]]; then
    timing_phase 退役旧排名结构
    awk '/^ALTER TABLE / { exit } { print }' deploy/ranking-retire.sql >"$work/ranking-retire-pre.sql"
    migration_mysql <"$work/ranking-retire-pre.sql" ||
      fail '旧排名退役前置语句失败；服务保持停止，请核对数据库结构。'
    mapfile -t ranking_source_tables < <(sed -nE 's/^ALTER TABLE ([a-zA-Z_][a-zA-Z0-9_]*) DROP COLUMN ranking_changed, ALGORITHM=INSTANT;.*/\1/p' deploy/ranking-retire.sql)
    [[ ${#ranking_source_tables[@]} == 6 ]] || fail '旧排名迁移脚本的来源表清单异常；服务保持停止。'
    for table in "${ranking_source_tables[@]}"; do
      column_present=$(migration_query "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='$table' AND column_name='ranking_changed'") ||
        fail '无法核对旧排名标记列；服务保持停止。'
      case $column_present in
        1) migration_query "ALTER TABLE \`$table\` DROP COLUMN ranking_changed, ALGORITHM=INSTANT" ||
             fail "旧排名表 $table 的标记列删除失败；服务保持停止，请核对已完成步骤。" ;;
        0) : ;; # Resume after a prior DDL committed and the process stopped.
        *) fail '旧排名标记列状态异常；服务保持停止。' ;;
      esac
    done
  fi
  if [[ $need_daily == true ]]; then
    timing_phase 升级日统计结构
    migration_mysql < deploy/ranking-daily-upgrade.sql ||
      fail '日统计 DDL 失败；服务保持停止，请核对数据库结构后再继续。'
  fi

  timing_phase 复核数据库结构
  local post_request_state post_requests post_node post_index post_status
  local post_ranking post_triggers post_daily
  post_request_state=$(migration_query "$request_state_sql") || fail '无法复核请求表迁移结果；服务保持停止。'
  IFS=$'\t' read -r post_requests post_node post_index post_status <<<"$post_request_state"
  post_ranking=$(migration_query "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name IN ('codex_relay_requests','codex_relay_request_stations','codex_relay_request_details','codex_relay_request_usage','codex_relay_request_costs','codex_cache_estimates') AND column_name='ranking_changed'") || fail '无法复核旧排名标记列；服务保持停止。'
  post_triggers=$(migration_query "SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND LEFT(trigger_name,8)='ranking_'") || fail '无法复核旧排名触发器；服务保持停止。'
  post_daily=$(migration_query "SELECT COUNT(*) FROM information_schema.tables t WHERE t.table_schema=DATABASE() AND t.table_name='codex_daily_stats' AND EXISTS (SELECT 1 FROM information_schema.columns c WHERE c.table_schema=t.table_schema AND c.table_name=t.table_name AND c.column_name='model' AND c.data_type='blob') AND EXISTS (SELECT 1 FROM information_schema.columns c WHERE c.table_schema=t.table_schema AND c.table_name=t.table_name AND c.column_name='data_crc' AND c.data_type='int' AND c.column_type LIKE '%unsigned')") || fail '无法复核日统计表结构；服务保持停止。'
  [[ $post_requests == "$request_columns" && $post_node == 1 && $post_index == '1:BTREE:1:node_id:-:A;2:status:-:A;3:id:-:A' && $post_status == 1 && $post_ranking == 0 && $post_triggers == 0 ]] ||
    fail '数据库升级后结构未达到预期；服务保持停止。'
  if (( daily_table == 1 )); then [[ $post_daily == 1 ]] || fail '日统计表升级后结构未达到预期；服务保持停止。'; fi

  if [[ -n $cutover_proof_digest ]]; then
    [[ -f $cutover_file && ! -L $cutover_file && $(hash_file "$cutover_file") == "$cutover_proof_digest" ]] ||
      fail '节点切换确认在升级期间被修改或移除；服务保持停止，请重新核对隔离、停写和排空证明。'
  fi
  timing_phase 安装新版程序
  install_binary "$work/relaygauge" "$(hash_file "$work/relaygauge")"
  if [[ -f $previous_file && ! -L $previous_file ]]; then
    mv -T -- "$previous_file" "$archived_previous"
  fi
  timing_phase 启动新版服务
  if ! systemctl --user start "$service"; then
    stop_local || fail '新版启动失败且无法确认服务已停止，请立即人工核对；旧版本不会自动启动。'
    fail '新版启动失败；服务保持停止，旧版本不会自动启动。'
  fi
  timing_phase 等待新版健康检查
  if ! wait_ready; then
    stop_local || fail '新版健康检查失败且无法确认服务已停止，请立即人工核对；旧版本不会自动启动。'
    fail '新版健康检查失败；服务保持停止，旧版本不会自动启动。'
  fi
  if [[ -n $cutover_proof_digest ]]; then
    if ! rm -f -- "$cutover_file"; then
      stop_local || fail '新版已健康运行但节点切换确认清理失败且无法确认服务已停止，请立即人工核对。'
      fail '新版已健康运行但节点切换确认清理失败；升级标记保留，请人工清理确认文件后再核对。'
    fi
  fi
  rm -f -- "$upgrade_marker"
  echo '数据库升级和新版部署成功。数据库已变更；旧程序不可直接回滚，需先恢复兼容数据库备份。'
}

if [[ $mode == --upgrade ]]; then
  work=$(mktemp -d "$target_dir/.relaygauge-deploy.XXXXXXXX")
  trap 'timing_finish "$?"; rm -rf -- "$work"' EXIT
  timing_phase 构建升级候选
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false \
    -o "$work/relaygauge" ./cmd/relaygauge
  compatible_build "$work/relaygauge" || fail '候选程序不支持仅估算和多端点。'
  timing_phase 核验数据库身份
  "$work/relaygauge" -config-dir "$config_dir" -check-db
  run_upgrade
  exit 0
fi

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
  verify_stop_target
  timing_phase 停止服务
  stop_local || fail '无法确认本机服务、进程及端口已停止，拒绝回滚。'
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
trap 'timing_finish "$?"; rm -rf -- "$work"' EXIT
timing_phase 构建程序
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false \
  -o "$work/relaygauge" ./cmd/relaygauge
compatible_build "$work/relaygauge" || fail "候选程序不支持仅估算和多端点。"
timing_phase 核验数据库
"$work/relaygauge" -config-dir "$config_dir" -check-db

if [[ $mode == --check ]]; then
  timing_phase 检查当前服务
  ready_check || fail "本机服务或登录页健康检查失败。"
  if ! compatible_build "$target" && ! (load_safe_previous) 2>/dev/null; then
    echo '[本机] 警告：未找到安全回滚版本，部署时需确认无法自动回滚。' >&2
  fi
  echo "本机预检通过。可执行 --deploy；未停止服务或修改程序。"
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
elif ! previous=$(load_safe_previous && printf '%s' "$previous"); then
  previous=
  echo '[本机] 警告：未找到安全回滚版本。' >&2
  echo '[本机] 如果新版本启动失败，将无法自动回滚。' >&2
  confirm_deploy '是否继续部署？'
fi
if [[ $release_main == true ]]; then
  # 构建和交互确认期间可能切换版本。在启用自动回滚前阻断，不重复网络读取。
  python3 -I -B scripts/release_source.py --check-local "$PWD" "$release_sha" || exit 1
  printf '%s\n' "$release_sha"
fi
verify_stop_target
rollback_on_exit=$current_was_healthy
if [[ -z $previous ]]; then rollback_on_exit=false; fi
rollback_deploy() {
  local status=$?
  trap - EXIT HUP INT TERM
  if [[ $rollback_on_exit == true && -z $previous ]]; then
    echo '[本机] 部署失败，无安全版本可自动回滚，请人工检查服务并重新部署。' >&2
    stop_local || echo '无法确认服务已停止，请人工核对。' >&2
    timing_finish "$status"
  elif [[ $rollback_on_exit == true ]]; then
    timing_phase 自动回滚 "$status"
    local recovery_status=1
    if ! stop_local; then
      echo '无法确认候选已停止，拒绝替换程序，请人工核对。' >&2
    elif ! rollback_allowed "$config_dir"; then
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
  rm -rf -- "$work"
  exit "$status"
}
trap rollback_deploy EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

timing_phase 停止服务
stop_local || fail '无法确认本机服务、进程及端口已停止，拒绝替换程序。'
rollback_on_exit=true
timing_phase 安装新版本
install_binary "$work/relaygauge" "$(hash_file "$work/relaygauge")"
timing_phase 启动服务
systemctl --user start "$service" || fail "候选程序启动失败。"
timing_phase 等待服务就绪
wait_ready || fail "候选服务或登录页健康检查失败。"
timing_phase 更新版本记录
write_previous "$previous"
rollback_on_exit=false
echo "本机部署成功。上一个健康版本为 ${previous:-无}。"
