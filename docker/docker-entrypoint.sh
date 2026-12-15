#!/bin/sh
set -eu

export TRAE2API_ENTRYPOINT=1

IMAGE_BIN="/app/bin/trae2api"
DATA_BIN="/app/data/bin/trae2api"

# 比较两个版本号（返回 0 当且仅当 $1 严格大于 $2，纯 POSIX + awk，不依赖 sort -V）
ver_gt() {
    v1=$(printf '%s' "$1" | sed -E 's/^trae2api[[:space:]]+//; s/^v//; s/[-+].*$//')
    v2=$(printf '%s' "$2" | sed -E 's/^trae2api[[:space:]]+//; s/^v//; s/[-+].*$//')
    [ -n "$v1" ] && [ -n "$v2" ] || return 1
    awk -v a="$v1" -v b="$v2" 'BEGIN {
        n1 = split(a, x, "."); n2 = split(b, y, ".");
        m = (n1 > n2 ? n1 : n2);
        for (i = 1; i <= m; i++) {
            xv = (i <= n1 ? x[i]+0 : 0);
            yv = (i <= n2 ? y[i]+0 : 0);
            if (xv > yv) exit 0;
            if (xv < yv) exit 1;
        }
        exit 1;
    }'
}

select_bin() {
    mkdir -p /app/data/bin 2>/dev/null || true
    if [ -x "$DATA_BIN" ]; then
        img_ver=$("$IMAGE_BIN" version 2>/dev/null || true)
        data_ver=$("$DATA_BIN" version 2>/dev/null || true)
        if ver_gt "$data_ver" "$img_ver"; then
            printf '%s' "$DATA_BIN"
            return
        fi
        # 镜像本身已升级到同版本或更高版本 → 清理旧的热更新副本
        rm -f "$DATA_BIN" 2>/dev/null || true
    fi
    printf '%s' "$IMAGE_BIN"
}

child_pid=""
forward_signal() {
    if [ -n "$child_pid" ]; then
        kill -TERM "$child_pid" 2>/dev/null || true
    fi
}
trap forward_signal TERM INT QUIT

while :; do
    BIN="$(select_bin)"
    "$BIN" "$@" &
    child_pid=$!
    set +e
    wait "$child_pid"
    rc=$?
    set -e
    child_pid=""

    # 退出码 42：由自更新引擎触发的容器内热重启
    if [ "$rc" -eq 42 ]; then
        echo "[entrypoint] 检测到热更新重启请求 (code 42)，正在以新版本重新启动..."
        continue
    fi
    exit "$rc"
done
