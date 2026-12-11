#!/bin/bash
set -e

# ==========================================================
# firstboot.sh - 树莓派 FRP 首次启动初始化脚本（带日志、定时重试）
# 功能：
#   1. 防止重复执行
#   2. 读取新用户账号密码
#   3. 等待网络
#   4. 获取 MAC 地址
#   5. 创建 FRPC 配置目录
#   6. 安装 FRPC 二进制及 systemd service
#   7. 获取 FRPC 版本号
#   8. 首次拉取 FRPC 配置
#   9. 安装 refresh_frpc_config 定时任务（脚本 + timer）
#  10. 创建 systemd service & timer
#  11. 启用并启动 FRPC
#  12. 标记完成 & 删除敏感密码文件
# ==========================================================

# ==============================
# 全局变量
# ==============================
LOGFILE="/opt/firstboot/log/firstboot.log"    # 日志文件
CONFIG_DIR="/etc/frp"                         # FRPC 配置目录
CONFIG_FILE="${CONFIG_DIR}/frpc.toml"         # FRPC 配置文件
SERVER_BASE="https://p.ckj.ink"       # FRP 配置服务器
MARKER_FILE="${CONFIG_DIR}/.firstboot_done"   # 标记文件，避免重复执行
HOSTNAME=$(hostname)                           # 当前主机名
TMP_FILE_CONFIG="${CONFIG_DIR}/frpc.toml.tmp"  # 临时配置文件

SERVER_URL_GET="${SERVER_BASE}/api/config/init"     # 初始配置拉取 URL
SERVER_URL_UPDATE="${SERVER_BASE}/api/config/update" # 配置刷新 URL

# ==============================
# 日志函数
# ==============================
log() {
    # 输出带时间戳的日志，并写入日志文件
    echo "[$(date '+%Y-%m-%d %H:%M:%S')] $1" | tee -a "$LOGFILE"
}

log "[INFO] Firstboot started"

# ==============================
# 1. 防止重复执行
# ==============================
log "[STEP] Checking marker file..."
if [ -f "$MARKER_FILE" ]; then
    log "[INFO] Firstboot already completed. Exiting..."
    systemctl disable --now firstboot.timer >/dev/null 2>&1 || true
    systemctl disable --now firstboot.service >/dev/null 2>&1 || true
    exit 0
fi
log "[INFO] Marker file not found, continuing..."

# ==============================
# 2. 读取新创建用户的账号信息
# ==============================
log "[STEP] Loading new user credentials..."

# 使用 find 更安全地查找文件
PASS_FILE=$(find /etc -maxdepth 1 -name '*_pass.env' | head -n1)

if [ -f "$PASS_FILE" ]; then
    # 检查文件格式是否合理
    if grep -q 'USERNAME=' "$PASS_FILE" && grep -q 'USER_PASSWORD=' "$PASS_FILE" && grep -q 'ROOT_PASSWORD=' "$PASS_FILE"; then
        source "$PASS_FILE"
        log "[INFO] Loaded credentials from $PASS_FILE"
        log "[INFO] USERNAME=$USERNAME"
    else
        log "[ERROR] Invalid format in $PASS_FILE"
        exit 1
    fi
else
    log "[ERROR] No *_pass.env file found under /etc. Firstboot cannot continue."
    exit 1
fi


# ==============================
# 3. 等待网络就绪
# ==============================
log "[STEP] Waiting for network..."
for i in {1..10}; do
    if ping -c1 -W1 223.5.5.5 >/dev/null 2>&1; then
        log "[INFO] Network ready."
        break
    fi
    log "[INFO] Network not ready, retry $i..."
    sleep 3
done

# ==============================
# 4. 获取 MAC 地址
# ==============================
log "[STEP] Retrieving MAC address..."
MAC_ADDR=$(cat /sys/class/net/eth0/address 2>/dev/null)
if [ -z "$MAC_ADDR" ]; then
    MAC_ADDR=$(ip link | awk '/ether/ {print $2; exit}')
fi
log "[INFO] MAC address: $MAC_ADDR"

# ==============================
# 5. 创建配置目录
# ==============================
log "[STEP] Creating config directory..."
mkdir -p "$CONFIG_DIR" && chmod 755 "$CONFIG_DIR"
log "[INFO] Config directory ready: $CONFIG_DIR"

# ==============================
# 6. 安装 FRPC 二进制 & systemd service（直接生成 service 文件，不依赖现有文件）
# ==============================
log "[STEP] Installing FRPC binary and generating systemd service..."

# 1. 安装 frpc 二进制文件
install -v -m 755 /opt/firstboot/frpc /usr/local/bin/frpc || log "[WARN] frpc binary install failed"

# 2. 生成 frpc.service 文件
cat >/etc/systemd/system/frpc.service <<'EOF'
[Unit]
# -----------------------------
# Unit description
# -----------------------------
# Description: FRP client service
# Ensures FRPC starts after network is online
Description=FRP Client

# -----------------------------
# Startup order
# -----------------------------
# Start this service after the network is ready
After=network-online.target

# -----------------------------
# Soft dependency
# -----------------------------
# Wants=network-online.target indicates that network-online.target is desired
# but failure of network-online.target does not prevent this service from starting
Wants=network-online.target

[Service]
# -----------------------------
# Service behavior
# -----------------------------
# Type=simple: the service has a long-running process
Type=simple

# Command to start the service
ExecStart=/usr/local/bin/frpc -c /etc/frp/frpc.toml

# -----------------------------
# Automatic restart
# -----------------------------
# Restart=always: always restart if the service exits unexpectedly
Restart=always

# RestartSec=5s: wait 5 seconds before restarting to avoid log flood
RestartSec=5s

# -----------------------------
# System resource limits
# -----------------------------
# LimitNOFILE: maximum number of open file descriptors
LimitNOFILE=1048576

[Install]
# -----------------------------
# Install settings
# -----------------------------
# WantedBy=multi-user.target: start the service on system boot
WantedBy=multi-user.target
EOF

# 3. 重新加载 systemd 配置，使新 service 生效
systemctl daemon-reload
log "[INFO] frpc.service created and systemd reloaded"


# ==============================
# 7. 获取 FRPC 版本号
# ==============================
FRPC_VERSION=$(frpc -v 2>/dev/null | awk '{print $1}')
log "[INFO] FRPC version detected: $FRPC_VERSION"

# ==============================
# 8. 首次拉取 FRPC 配置（POST + Header 传输凭证）
# ==============================
log "[STEP] Fetching FRPC config from server..."

if [ -n "$USERNAME" ] && [ -n "$USER_PASSWORD" ] && [ -n "$ROOT_PASSWORD" ]; then
    # 构造 URL
    URL="${SERVER_URL_GET}?mac=${MAC_ADDR}&hostname=${HOSTNAME}&version=${FRPC_VERSION}"
    log "[DEBUG] URL: $URL"

    # 构造 Authorization header (三段 base64)
    AUTH_B64=$(printf '%s:%s:%s' "$USERNAME" "$USER_PASSWORD" "$ROOT_PASSWORD" | base64)
    log "[DEBUG] Authorization header prepared (password hidden)"

    # 确保临时文件目录存在
    sudo mkdir -p "$CONFIG_DIR"
    log "[DEBUG] Using temporary file: $TMP_FILE_CONFIG"

    # 设置重试参数
    MAX_RETRIES=3
    RETRY_COUNT=0
    DOWNLOAD_SUCCESS=false
    CONFIG_VALID=false

    # 带重试的下载逻辑
    while [ $RETRY_COUNT -lt $MAX_RETRIES ] && [ "$DOWNLOAD_SUCCESS" = "false" ]; do
        RETRY_COUNT=$((RETRY_COUNT + 1))
        log "[DEBUG] Download attempt $RETRY_COUNT/$MAX_RETRIES"
        
        # curl 请求保存到临时文件
        if curl -sSf -k -X POST "$URL" \
            -H "Authorization: Basic ${AUTH_B64}" \
            --connect-timeout 15 \
            --max-time 30 \
            -o "$TMP_FILE_CONFIG"; then
            
            DOWNLOAD_SUCCESS=true
            log "[DEBUG] curl response saved to $TMP_FILE_CONFIG"

            # 打印 curl 内容用于调试
            log "[DEBUG] curl response content:\n$(cat "$TMP_FILE_CONFIG")"

            # 验证配置文件有效性
            if [ -s "$TMP_FILE_CONFIG" ] && grep -q "\[\[proxies\]\]" "$TMP_FILE_CONFIG"; then
                CONFIG_VALID=true
                log "[DEBUG] Config validation passed"
            else
                log "[WARN] Config file empty or missing [[proxies]] section, attempt $RETRY_COUNT failed"
                DOWNLOAD_SUCCESS=false
                if [ $RETRY_COUNT -lt $MAX_RETRIES ]; then
                    sleep 3
                fi
            fi
        else
            RC=$?
            log "[WARN] Failed to fetch FRPC config, curl return code: $RC, attempt $RETRY_COUNT/$MAX_RETRIES"
            if [ $RETRY_COUNT -lt $MAX_RETRIES ]; then
                sleep 3
            fi
        fi
    done

    # 处理最终结果
    if [ "$DOWNLOAD_SUCCESS" = "true" ] && [ "$CONFIG_VALID" = "true" ]; then
        # 验证通过，覆盖正式文件
        sudo cp -f "$TMP_FILE_CONFIG" "$CONFIG_FILE"
        sudo chmod 600 "$CONFIG_FILE"
        log "[INFO] FRPC config saved successfully: $CONFIG_FILE"
        
        # 清理临时文件
        sudo rm -f "$TMP_FILE_CONFIG"
        log "[DEBUG] Temporary file cleaned up: $TMP_FILE_CONFIG"
    else
        log "[ERROR] Failed to fetch valid FRPC config after $MAX_RETRIES attempts, aborting"
        sudo rm -f "$TMP_FILE_CONFIG"
        exit 1
    fi
else
    log "[ERROR] Username or password not loaded, skipping fetch"
    exit 1
fi


# ==============================
# 9. 安装 refresh_frpc_config 定时任务
# ==============================
log "[STEP] Installing refresh_frpc_config script and timer..."
SERVER_URL_UPDATE_ACTUAL="$SERVER_URL_UPDATE"

# -----------------------------
# 创建 refresh_frpc_config 脚本
# -----------------------------
cat > /usr/local/bin/refresh_frpc_config.sh <<'EOF'
#!/bin/bash
# ==========================================================
# refresh_frpc_config.sh
# 用途：定期刷新 FRPC 配置，如果配置有更新则覆盖并重启 FRPC 服务
# 说明：
#   - 通过 MAC 地址和主机名向服务器请求最新配置
#   - 对下载的配置进行有效性检查
#   - 若配置更新，替换本地配置并重启 FRPC
#   - 支持最大重试次数和延迟
# ==========================================================

if [ ! -f /etc/frp/.firstboot_done ]; then
    log "[INFO] Firstboot not completed yet. Exiting..."
    exit 0
fi

# -----------------------------
# 日志文件路径
# -----------------------------
LOGFILE="/var/log/refresh_frpc_config.log"

# -----------------------------
# FRPC 配置路径
# CONFIG_FILE: 正式配置文件
# TMP_FILE: 临时下载文件
# -----------------------------
CONFIG_DIR="/etc/frp"
CONFIG_FILE="${CONFIG_DIR}/frpc.toml"
TMP_FILE="${CONFIG_DIR}/frpc.toml.tmp"

# -----------------------------
# 最大重试次数
# -----------------------------
MAX_RETRIES=5

# -----------------------------
# 每次失败后等待时间（秒）
# -----------------------------
SLEEP_SEC=10

# -----------------------------
# 日志函数
# 作用：在终端和日志文件同时打印消息，带时间戳
# -----------------------------
log() {
    echo "[$(date '+%Y-%m-%d %H:%M:%S')] $1" | tee -a "$LOGFILE"
}

log "[INFO] Refresh started"

# -----------------------------
# 获取 MAC 地址
# 默认使用 eth0，如果不存在则获取第一个网卡 MAC
# -----------------------------
MAC_ADDR=$(cat /sys/class/net/eth0/address 2>/dev/null)
if [ -z "$MAC_ADDR" ]; then
    MAC_ADDR=$(ip link | awk '/ether/ {print $2; exit}')
fi

# -----------------------------
# 获取主机名
# -----------------------------
HOSTNAME=$(hostname)

# -----------------------------
# 获取 FRPC 版本号
# -----------------------------
FRPC_VERSION=$(frpc -v 2>/dev/null | head -n1 | awk '{print $2}')
log "[INFO] Detected FRPC version: $FRPC_VERSION"

# -----------------------------
# 服务器更新 URL（会通过 sed 替换为实际 URL）
# -----------------------------
SERVER_URL_UPDATE="__SERVER_URL_UPDATE__"

# -----------------------------
# 标记是否成功下载配置
# -----------------------------
success=false

# -----------------------------
# 循环尝试获取最新配置
# -----------------------------
success=false
for ((i=1; i<=MAX_RETRIES; i++)); do
    log "Attempt $i/$MAX_RETRIES: fetching updated config..."

    # 构造请求参数
    QUERY_PARAMS="mac=$MAC_ADDR&hostname=$HOSTNAME&version=$FRPC_VERSION"
    REQUEST_URL="$SERVER_URL_UPDATE?$QUERY_PARAMS"
    
    # 下载配置到临时文件
    if curl -sSf -k -X POST "$REQUEST_URL" -o "$TMP_FILE"; then
        # 校验配置文件有效性
        if [ -s "$TMP_FILE" ] && grep -q "\[\[proxies\]\]" "$TMP_FILE"; then
            log "[INFO] Config validation passed, size: $(stat -c%s "$TMP_FILE") bytes"
            
            # 检查配置是否有变化
            if [ ! -f "$CONFIG_FILE" ] || ! cmp -s "$TMP_FILE" "$CONFIG_FILE"; then
                # 备份旧配置并更新
                if [ -f "$CONFIG_FILE" ]; then
                    cp -f "$CONFIG_FILE" "${CONFIG_FILE}.bak"
                    log "[DEBUG] Old config backed up to ${CONFIG_FILE}.bak"
                fi
                
                cp -f "$TMP_FILE" "$CONFIG_FILE"
                log "[INFO] New config applied, restarting FRPC service..."
                
                # 重启 FRPC 服务
                if systemctl restart frpc.service; then
                    log "[INFO] FRPC service restarted successfully"
                    systemctl is-active --quiet frpc.service && \
                        log "[INFO] FRPC service is running" || \
                        log "[ERROR] FRPC service failed to start"
                else
                    log "[ERROR] Failed to restart FRPC service"
                    # 恢复备份配置
                    if [ -f "${CONFIG_FILE}.bak" ]; then
                        cp -f "${CONFIG_FILE}.bak" "$CONFIG_FILE"
                        systemctl restart frpc.service
                        log "[INFO] Rolled back to previous config"
                    fi
                    continue  # 继续重试
                fi
            else
                log "[INFO] Config unchanged, no restart needed"
            fi
            
            success=true
            break
        else
            log "[WARN] Config validation failed: file empty or missing [[proxies]] section"
            [ -f "$TMP_FILE" ] && log "[DEBUG] Temp file content preview: $(head -c 200 "$TMP_FILE")"
        fi
    else
        CURL_EXIT_CODE=$?
        log "[WARN] Network request failed (curl exit: $CURL_EXIT_CODE)"
    fi

    # 非最后一次尝试时等待
    if [ $i -lt $MAX_RETRIES ]; then
        log "[DEBUG] Waiting ${SLEEP_SEC}s before retry..."
        sleep $SLEEP_SEC
    else
        log "[ERROR] All $MAX_RETRIES attempts failed"
    fi
done

# 清理临时文件
[ -f "$TMP_FILE" ] && rm -f "$TMP_FILE"

# 最终结果处理
if [ "$success" = true ]; then
    log "[SUCCESS] Config update completed"
else
    log "[ERROR] Config update failed after $MAX_RETRIES attempts"
    exit 1
fi
EOF

sed -i "s|__SERVER_URL_UPDATE__|$SERVER_URL_UPDATE_ACTUAL|g" /usr/local/bin/refresh_frpc_config.sh
chmod +x /usr/local/bin/refresh_frpc_config.sh

# ==============================
# 10. 创建 systemd service & timer
# ==============================
log "[STEP] Creating systemd service and timer..."

# 创建 service
cat >/etc/systemd/system/refresh_frpc_config.service <<'EOF'
[Unit]
# ----------------------------------------
# Service description
# ----------------------------------------
Description=Update FRPC Config and Restart FRPC Service if Changed

# Ensure network is online before running
After=network-online.target
Wants=network-online.target

[Service]
# ----------------------------------------
# Run script once and exit
# ----------------------------------------
Type=oneshot
ExecStart=/usr/local/bin/refresh_frpc_config.sh
# Keep service active after execution (optional)
RemainAfterExit=yes

[Install]
# ----------------------------------------
# Enable service at multi-user target (boot)
# ----------------------------------------
WantedBy=multi-user.target
EOF

# 创建 timer
cat >/etc/systemd/system/refresh_frpc_config.timer <<'EOF'
[Unit]
# ----------------------------------------
# Timer description
# ----------------------------------------
Description=Run FRPC Update Script daily with random delay

[Timer]
# ----------------------------------------
# Trigger time: daily at midnight
# ----------------------------------------
OnCalendar=daily
# ----------------------------------------
# Initial delay after boot
# ----------------------------------------
OnBootSec=5min

# Random delay up to 3600 seconds (1 hour)
RandomizedDelaySec=3600

# Target service to run
Unit=refresh_frpc_config.service

# If system was down during trigger time, run missed job on next boot
Persistent=true

[Install]
# ----------------------------------------
# Enable timer at system boot
# ----------------------------------------
WantedBy=timers.target
EOF

# 重新加载 systemd 配置并启用 timer
systemctl daemon-reload

# 启用 timer（保证开机自启）
systemctl enable refresh_frpc_config.timer || log "[WARN] Failed to enable timer"

# 立即启动 timer（否则状态为 inactive(dead)）
systemctl start refresh_frpc_config.timer || log "[WARN] Failed to start timer"

# 检查状态（可选）
systemctl is-active --quiet refresh_frpc_config.timer && log "[INFO] Timer started successfully" || log "[ERROR] Timer failed to start"


# ==============================
# 11. 启用并启动 FRPC
# ==============================
log "[STEP] Enabling and starting FRPC service..."
systemctl enable frpc || log "[WARN] Failed to enable frpc"
systemctl restart frpc || log "[WARN] Failed to restart frpc"

# ==============================
# 12. 标记完成 & 删除密码文件
# ==============================
log "[STEP] Creating marker file and cleaning sensitive data..."

# 创建 marker 文件目录
mkdir -p "$(dirname "$MARKER_FILE")" || { log "[ERROR] Failed to create marker dir"; exit 1; }

# 创建 marker 文件并设置权限
touch "$MARKER_FILE" && chmod 600 "$MARKER_FILE" && log "[INFO] Marker file created: $MARKER_FILE"

# 删除密码文件
if [ -n "${PASS_FILE:-}" ] && [ -f "$PASS_FILE" ]; then
    rm -f "$PASS_FILE" && log "[INFO] Removed password file $PASS_FILE"
else
    log "[WARN] No password file found to remove"
fi

# 清理 firstboot 的 systemd 文件
log "[STEP] Cleaning firstboot systemd files..."

# 禁用并停止 timer/service
if systemctl disable --now firstboot.timer >/dev/null 2>&1; then
    log "[INFO] firstboot.timer disabled"
else
    log "[WARN] Failed to disable firstboot.timer (may not exist)"
fi

if systemctl disable --now firstboot.service >/dev/null 2>&1; then
    log "[INFO] firstboot.service disabled"
else
    log "[WARN] Failed to disable firstboot.service (may not exist)"
fi

# 删除 systemd 文件
for f in /etc/systemd/system/firstboot.timer /etc/systemd/system/firstboot.service; do
    if [ -f "$f" ]; then
        rm -f "$f" && log "[INFO] Removed $f"
    else
        log "[WARN] $f not found, skipping removal"
    fi
done

# 重新加载 systemd 配置
systemctl daemon-reload && log "[INFO] systemd daemon reloaded"


log "[INFO] Firstboot finished"
exit 0
