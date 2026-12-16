#!/usr/bin/env bash
# 在部署服务器上管理 LoopForge 平台容器（镜像从 Harbor 拉取）。
# 与 docker-compose.yml、.env 放在同一目录即可使用。
set -euo pipefail
IFS=$'\n\t'

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
COMPOSE_FILE="${COMPOSE_FILE:-$SCRIPT_DIR/docker-compose.yml}"
ENV_FILE="${ENV_FILE:-$SCRIPT_DIR/.env}"

log() { printf '[server-ops] %s\n' "$*"; }
die() { printf '[server-ops] 错误：%s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
用法：server-ops.sh <命令> [版本tag]

  up [tag]        部署：不指定 tag 时使用滚动标签 latest（始终拉取远端最新）；
                  指定 tag 时切换到该版本（例如 up 385c680）
  pull [tag]      只拉取镜像，不重启容器
  rollback <tag>  up <tag> 的语义化别名，用于回滚到指定版本
  versions [数量] 列出 Harbor 上可用的历史版本（默认 20 个）
  current         显示 .env 配置的版本与容器实际运行的版本
  restart         重启容器（不改版本）
  logs [-f]       查看平台日志（默认最后 200 行）
  status          查看容器状态与健康检查
  shell           进入平台容器（交互终端）
  down            停止并移除容器（数据保留在 LOOPFORGE_DATA_DIR）

可选环境变量：
  COMPOSE_FILE  compose 文件路径（默认同目录 docker-compose.yml）
  ENV_FILE      环境文件路径（默认同目录 .env）

升级提示：LoopForge 的数据迁移不在启动时自动执行。升级到包含 migrations/
新脚本的版本时，先停止平台，按 docs/deployment.md 手动执行对应 SQL，再 up。
EOF
}

require_tools() {
  command -v docker >/dev/null 2>&1 || die '缺少 docker'
  docker compose version >/dev/null 2>&1 || die 'Docker Compose v2 不可用'
  command -v curl >/dev/null 2>&1 || die '缺少 curl'
  [[ -f "$COMPOSE_FILE" ]] || die "缺少 compose 文件：$COMPOSE_FILE"
  [[ -f "$ENV_FILE" ]] || die "缺少环境文件：$ENV_FILE"
}

compose() { docker compose --env-file "$ENV_FILE" -f "$COMPOSE_FILE" "$@"; }

env_value() {
  local key="$1" line
  line="$(awk -F= -v key="$key" '$1 == key { line=$0 } END { print line }' "$ENV_FILE")"
  line="${line%$'\r'}"
  [[ -n "$line" ]] || return 0
  printf '%s' "${line#*=}"
}

# 原子改写单个键，避免半写入损坏 .env。
set_env_value() {
  local key="$1" value="$2" temp
  temp="$(mktemp "$ENV_FILE.tmp.XXXXXX")"
  chmod 600 "$temp"
  awk -v key="$key" -v value="$value" '
    BEGIN { found = 0 }
    $0 ~ ("^" key "=") { print key "=" value; found = 1; next }
    { print }
    END { if (!found) print key "=" value }
  ' "$ENV_FILE" >"$temp"
  mv -f "$temp" "$ENV_FILE"
}

# 镜像地址中最后一段路径里的冒号之后是标签，之前的部分（含仓库端口）是基础地址。
# 必须带标签，否则切换版本时无法判断该替换哪一段。
image_base() {
  local ref last
  ref="$(env_value LOOPFORGE_IMAGE)"
  last="${ref##*/}"
  [[ "$last" == *:* ]] || die "LOOPFORGE_IMAGE 缺少标签（应形如 <host>/<项目>/<镜像>:<标签>）：${ref:-未配置}"
  printf '%s' "${ref%:*}"
}

http_port() {
  local port
  port="$(env_value AGENTFLOW_HTTP_PORT)"
  printf '%s' "${port:-8090}"
}

wait_healthy() {
  local port platform_id attempt status_line running restarts
  port="$(http_port)"
  for attempt in $(seq 1 60); do
    platform_id="$(compose ps -q platform 2>/dev/null || true)"
    if [[ -n "$platform_id" ]]; then
      status_line="$(docker inspect -f '{{.State.Running}} {{.RestartCount}}' "$platform_id" 2>/dev/null || true)"
      running="${status_line%% *}"
      restarts="${status_line##* }"
      if [[ "$running" == true && "$restarts" == 0 ]] \
        && curl -fsS --max-time 5 "http://127.0.0.1:${port}/api/health" >/dev/null 2>&1; then
        log "健康检查通过（第 ${attempt} 次探测）。"
        return 0
      fi
    fi
    sleep 5
  done
  printf '[server-ops] 健康检查未通过；保留容器现场，不自动回滚。\n' >&2
  compose ps >&2 || true
  printf '[server-ops] 排查：%s logs -f\n' "$0" >&2
  return 1
}

# 启动前校验：占位符未替换或关键配置缺失会在容器里变成晦涩的启动失败，这里提前拦住。
preflight_env() {
  local key value data_dir sock
  for key in LOOPFORGE_IMAGE AGENTFLOW_MYSQL_DSN AGENTFLOW_SESSION_SECRET LOOPFORGE_DATA_DIR; do
    value="$(env_value "$key")"
    [[ -n "$value" ]] || die "缺少配置：${key}（请检查 ENV_FILE=$ENV_FILE）"
    case "$value" in
      *'<'*|*'>'*|*GENERATED_*|*CHANGE_ME*|*REPLACE_ME*)
        die "${key} 仍是模板占位符，必须替换为真实值" ;;
    esac
  done
  # 没有标签时无法做版本切换与回滚。
  image_base >/dev/null
  value="$(env_value AGENTFLOW_MYSQL_DSN)"
  [[ "$value" == *'@tcp('* || "$value" == *'@unix('* ]] \
    || die "AGENTFLOW_MYSQL_DSN 格式不正确，应形如 user:password@tcp(host:port)/db"
  data_dir="$(env_value LOOPFORGE_DATA_DIR)"
  [[ "$data_dir" == /* ]] || die "LOOPFORGE_DATA_DIR 必须是绝对路径（当前：${data_dir}）"
  sock="$(env_value LOOPFORGE_DOCKER_SOCKET)"
  sock="${sock:-/var/run/docker.sock}"
  [[ -S "$sock" ]] || die "Docker socket 不存在：${sock}（平台需要它创建沙箱容器）"
}

prepare_data_dir() {
  local data_dir
  data_dir="$(env_value LOOPFORGE_DATA_DIR)"
  mkdir -p "$data_dir" || die "无法创建数据目录：${data_dir}（请检查权限）"
}

# 拉取镜像并保证滚动标签拿到远端最新内容。
# 本地已存在同名标签时，部分 Docker 环境会跳过远端 manifest 校验，导致
# "配置指向 latest 却一直跑旧镜像"。因此滚动标签先清除本地引用再拉取：
# 具体版本标签内容不可变，直接拉取即可。
pull_image() {
  local image tag before after
  image="$(env_value LOOPFORGE_IMAGE)"
  tag="${image##*:}"
  case "$tag" in
    latest|stable|main|master)
      log "滚动标签 ${tag}：清除本地引用，强制重新解析远端 manifest"
      docker rmi -f "$image" >/dev/null 2>&1 || true
      ;;
  esac
  before="$(docker image inspect --format '{{.Id}}' "$image" 2>/dev/null || printf '未安装')"
  docker pull "$image" || die "拉取失败：$image（若刚清除过本地引用，请确认网络与 Harbor 可达）"
  after="$(docker image inspect --format '{{.Id}}' "$image" 2>/dev/null || printf '未安装')"
  if [[ "$before" == "$after" ]]; then
    log "镜像内容未变化：${after}"
  else
    log "镜像已更新：${before} → ${after}"
  fi
}

# 切到指定版本：本地已有镜像直接复用，否则从 Harbor 拉取。
switch_image() {
  local tag="$1" base
  [[ -n "$tag" ]] || die '版本 tag 不能为空'
  base="$(image_base)"
  if docker image inspect "${base}:${tag}" >/dev/null 2>&1; then
    log "本地已存在镜像 ${base}:${tag}，直接复用。"
  else
    log "从 Harbor 拉取 ${base}:${tag}"
    docker pull "${base}:${tag}" \
      || die "拉取失败：版本 ${tag} 可能已被 Harbor 保留策略清理，请用 versions 查看现存版本"
  fi
  set_env_value LOOPFORGE_IMAGE "${base}:${tag}"
  log "已切换到版本 ${tag}"
}

deploy() {
  local tag="${1:-}"
  preflight_env
  prepare_data_dir
  if [[ -n "$tag" ]]; then
    switch_image "$tag"
  else
    # 未指定版本时跟随滚动标签 latest；pull_image 会清除本地引用后强制拉取远端最新内容。
    set_env_value LOOPFORGE_IMAGE "$(image_base):latest"
    pull_image
  fi
  compose up -d --force-recreate --no-deps platform
  wait_healthy
  compose ps
  log "部署完成，当前版本：$(env_value LOOPFORGE_IMAGE)"
}

list_versions() {
  local limit="${1:-20}" base host path project image
  base="$(image_base)"
  host="${base%%/*}"
  path="${base#*/}"
  project="${path%%/*}"
  image="${path#*/}"
  command -v python3 >/dev/null 2>&1 || die '缺少 python3，无法解析 Harbor 版本列表'
  curl -fsS --max-time 15 \
    "http://${host}/api/v2.0/projects/${project}/repositories/${image}/artifacts?page_size=${limit}&sort=-push_time" \
    | python3 -c '
import json, sys
rows = json.load(sys.stdin)
if not rows:
    print("（Harbor 上暂无版本）")
for item in rows:
    tags = ",".join(t["name"] for t in (item.get("tags") or [])) or "(untagged)"
    size = item.get("size") or 0
    print(f"{tags:<26} {str(item.get(\"push_time\",\"\"))[:19]}  {size // 1048576}MB")
'
}

show_current() {
  local platform_id
  printf '配置版本：%s\n' "$(env_value LOOPFORGE_IMAGE)"
  platform_id="$(compose ps -q platform 2>/dev/null || true)"
  if [[ -n "$platform_id" ]]; then
    docker inspect -f '运行镜像：{{.Config.Image}}' "$platform_id"
    docker inspect -f '启动时间：{{.State.StartedAt}}  重启次数：{{.RestartCount}}' "$platform_id"
  else
    printf '运行镜像：（容器未运行）\n'
  fi
}

show_status() {
  local port
  port="$(http_port)"
  compose ps
  printf '健康检查：'
  if curl -fsS --max-time 5 "http://127.0.0.1:${port}/api/health" >/dev/null 2>&1; then
    printf '通过\n'
  else
    printf '失败\n'
  fi
}

open_shell() {
  local platform_id
  platform_id="$(compose ps -q platform 2>/dev/null || true)"
  [[ -n "$platform_id" ]] || die '平台容器未运行，先执行 up 启动'
  [[ -t 0 && -t 1 ]] || die '需要交互终端，请直接在服务器终端执行（或 ssh -t）'
  compose exec platform bash
}

case "${1:-}" in
  up)
    require_tools
    deploy "${2:-}"
    ;;
  pull)
    require_tools
    if [[ -n "${2:-}" ]]; then switch_image "$2"; else pull_image; fi
    log "镜像已就绪。"
    ;;
  rollback)
    require_tools
    [[ -n "${2:-}" ]] || die "用法：server-ops.sh rollback <版本tag>（先用 versions 查看可用版本）"
    deploy "$2"
    printf '[server-ops] 如需恢复最新版本：server-ops.sh up latest\n'
    ;;
  versions)
    require_tools
    list_versions "${2:-20}"
    ;;
  current)
    require_tools
    show_current
    ;;
  restart)
    require_tools
    compose restart platform
    wait_healthy
    log "重启完成。"
    ;;
  logs)
    require_tools
    # 用法：logs [行数] [-f]；崩溃循环时堆栈很长，默认 200 行会截掉关键的错误行。
    log_lines="200"
    log_follow=""
    for log_arg in "${@:2}"; do
      case "$log_arg" in
        -f) log_follow="-f" ;;
        ''|*[!0-9]*) ;;
        *) log_lines="$log_arg" ;;
      esac
    done
    compose logs $log_follow --tail="$log_lines" platform
    ;;
  status)
    require_tools
    show_status
    ;;
  shell)
    require_tools
    open_shell
    ;;
  down)
    require_tools
    compose down --remove-orphans
    log "容器已移除，数据保留在 $(env_value LOOPFORGE_DATA_DIR)。"
    ;;
  --help|-h|help)
    usage
    ;;
  *)
    usage >&2
    exit 2
    ;;
esac
