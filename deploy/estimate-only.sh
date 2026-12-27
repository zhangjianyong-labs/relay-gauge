# Guard against accidentally reinstalling a pre-cutover build. Do not execute
# old programs to probe them. The marker is not a substitute for provenance.
compatible_build() {
  [[ -f $1 && -x $1 && ! -L $1 ]] &&
    LC_ALL=C grep -aFq 'relaygauge:estimate-only:v1' -- "$1" &&
    LC_ALL=C grep -aFq 'relaygauge:multi-endpoint:v1' -- "$1"
}

safe_release() {
  [[ $2 =~ ^[0-9a-f]{64}$ ]] && compatible_build "$1" && [[ $(hash_file "$1") == "$2" ]]
}

# A rollback should never consume a pending cutover assertion on startup.
rollback_allowed() {
  [[ ! -e $1/endpoint-upgrade.json && ! -L $1/endpoint-upgrade.json ]]
}

# Both deployment modes must confirm the candidate exited before replacing it.
stop_for_replacement() {
  local unit_name=$1 port=$2 pid listeners
  shift 2
  systemctl "$@" stop "$unit_name" || return 1
  pid=$(systemctl "$@" show "$unit_name" --property=MainPID --value) || return 1
  [[ $pid == 0 ]] || return 1
  listeners=$(ss -H -lnt "sport = :$port") || return 1
  [[ -z $listeners ]]
}

start_rollback() {
  local directory=$1 unit_name=$2
  shift 2
  rollback_allowed "$directory" && systemctl "$@" start "$unit_name"
}

# Bootstrap with a separately rehearsed build when the installed version is not eligible.
load_safe_previous() {
  if [[ -n ${RELAYGAUGE_SAFE_ROLLBACK_SHA256:-} ]]; then
    previous=$RELAYGAUGE_SAFE_ROLLBACK_SHA256
  else
    [[ -f $previous_file && ! -L $previous_file ]] || fail "缺少已演练的仅估算和多端点回滚版本。"
    previous=$(<"$previous_file")
  fi
  [[ $previous =~ ^[0-9a-f]{64}$ ]] || fail "回滚版本记录格式无效。"
  rollback_binary=$(release_path "$previous")
  safe_release "$rollback_binary" "$previous" || fail "回滚文件缺失、校验失败或不支持仅估算和多端点。"
}
