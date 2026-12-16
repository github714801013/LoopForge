#!/usr/bin/env bash
# 本地构建 LoopForge linux/amd64 镜像并推送到 Harbor。
# 远程服务器再从 Harbor 拉取运行，适合与目标服务器无法直连的场景。
set -euo pipefail
IFS=$'\n\t'

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
DOCKERFILE="$PROJECT_ROOT/Dockerfile"

HARBOR_REGISTRY="${HARBOR_REGISTRY:-}"
HARBOR_PROJECT="${HARBOR_PROJECT:-go}"
IMAGE_NAME="${IMAGE_NAME:-loopforge}"
TAG="${TAG:-latest}"
LOCAL_IMAGE="${IMAGE_NAME}:${TAG}"
IMAGE_BASE="${HARBOR_REGISTRY}/${HARBOR_PROJECT}/${IMAGE_NAME}"
TARGET_IMAGE="${IMAGE_BASE}:${TAG}"
# 每次推送同时打一个不可变版本标签，供回滚精确定位；latest 只是滚动指针。
# 版本标签取 git 提交短 SHA，与代码版本一一对应；已跟踪文件有未提交改动时追加 -dirty。
# 用子 shell 切目录而不是 git -C：后者在路径自动转换被禁用的环境下无法解析 MSYS 路径。
# 只看已跟踪文件：未跟踪产物（如 stackdump）不会进入镜像，不应影响版本标签。
GIT_COMMIT="$(cd "$PROJECT_ROOT" && git rev-parse --short HEAD 2>/dev/null || printf '')"
if [[ ! "$GIT_COMMIT" =~ ^[0-9a-f]{7,64}$ ]]; then
  GIT_COMMIT=""
fi
DEFAULT_RELEASE_TAG="${GIT_COMMIT:-nogit}"
if [[ -n "$(cd "$PROJECT_ROOT" && git status --porcelain --untracked-files=no 2>/dev/null || true)" ]]; then
  DEFAULT_RELEASE_TAG="${DEFAULT_RELEASE_TAG}-dirty"
fi
RELEASE_TAG="${RELEASE_TAG:-$DEFAULT_RELEASE_TAG}"
RELEASE_IMAGE="${IMAGE_BASE}:${RELEASE_TAG}"

log() { printf '[publish-image] %s\n' "$*"; }
die() { printf '[publish-image] 错误：%s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
使用说明：
  deploy/publish-image.sh                构建并推送（latest + 版本标签）
  deploy/publish-image.sh --build-only   仅本地构建，不推送
  deploy/publish-image.sh --help         显示帮助

每次推送会打两个标签：latest 作为服务器默认拉取的滚动指针，以及一个
不可变的版本标签（默认取 git 提交短 SHA，工作区有改动时追加 -dirty），
回滚时按它精确定位代码版本。

可用环境变量：
  HARBOR_REGISTRY  镜像仓库地址（必填，例如 registry.example.com:5000）
  HARBOR_PROJECT   Harbor 项目（默认 go）
  IMAGE_NAME       镜像名（默认 loopforge）
  TAG              滚动标签（默认 latest）
  RELEASE_TAG      版本标签（默认自动生成）

推送前需已登录：docker login <HARBOR_REGISTRY>
EOF
}

build() {
  command -v docker >/dev/null 2>&1 || die "缺少 docker"
  local args=()
  # 把提交号写进镜像的版本信息；无效提交号不传，构建脚本会退回读取 .git/HEAD。
  if [[ -n "$GIT_COMMIT" ]]; then
    args+=(--build-arg "LOOPFORGE_COMMIT=$GIT_COMMIT")
  fi
  log "构建 linux/amd64 镜像：$LOCAL_IMAGE"
  docker build --platform linux/amd64 --pull \
    -f "$DOCKERFILE" \
    "${args[@]}" \
    -t "$LOCAL_IMAGE" "$PROJECT_ROOT"
  log "本地镜像 ID：$(docker image inspect --format '{{.Id}}' "$LOCAL_IMAGE")"
}

require_registry() {
  [[ -n "$HARBOR_REGISTRY" ]] || die "缺少 HARBOR_REGISTRY（请设置为镜像仓库地址，例如 registry.example.com:5000）"
}

push_image() {
  docker tag "$LOCAL_IMAGE" "$TARGET_IMAGE"
  docker tag "$LOCAL_IMAGE" "$RELEASE_IMAGE"
  docker image inspect "$TARGET_IMAGE" >/dev/null 2>&1 || die "镜像标签创建失败：$TARGET_IMAGE"
  # 先推不可变版本标签，成功后再移动 latest，避免 latest 指向未推完的镜像。
  log "推送版本标签：$RELEASE_IMAGE"
  docker push "$RELEASE_IMAGE" || die "推送失败；请先执行：docker login $HARBOR_REGISTRY"
  log "推送滚动标签：$TARGET_IMAGE"
  docker push "$TARGET_IMAGE" || die "推送失败：$TARGET_IMAGE"
  printf '\n推送完成。\n'
  printf '  滚动标签（服务器默认拉取）：%s\n' "$TARGET_IMAGE"
  printf '  版本标签（回滚锚点）：%s\n' "$RELEASE_IMAGE"
  printf '\n远程服务器更新到最新：\n  ./server-ops.sh up\n'
  printf '需要回滚时切换版本：\n  ./server-ops.sh rollback %s\n' "$RELEASE_TAG"
}

main() {
  case "${1:-}" in
    '') require_registry; build; push_image ;;
    --build-only) build; log "仅构建完成，未推送。"; ;;
    --help|-h) usage; return 0 ;;
    *) usage >&2; exit 2 ;;
  esac
}

main "$@"
