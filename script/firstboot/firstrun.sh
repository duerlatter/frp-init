#!/bin/bash
set -e

# ==========================================================
# firstrun.sh - Raspberry Pi first boot initialization
#
# Features:
# 1. Ensure running as root
# 2. Set hostname (prefix + random suffix)
# 3. Create a random sudo user with password
# 4. Install and configure SSH (password login enabled, root disabled)
# 5. Setup firstboot systemd timer
# 6. Add global alias and set timezone
# 7. Log all operations
# ==========================================================

# ==========================================================
# 0. Root privilege check
# ==========================================================
if [ "$(id -u)" -ne 0 ]; then
    echo "[ERROR] This script must be run as root."
    echo "Please run: sudo bash $0"
    exit 1
fi

# ==========================================================
# 1. Logging setup
# ==========================================================
LOG_DIR="/opt/firstboot/log"
LOG_FILE="$LOG_DIR/firstrun.log"
mkdir -p "$LOG_DIR"
exec > >(tee -a "$LOG_FILE") 2>&1
echo "========== [$(date '+%Y-%m-%d %H:%M:%S')] firstrun.sh started =========="

# ==========================================================
# 2. Set hostname
# ==========================================================
PREFIX="zcckj"
SUFFIX=$(openssl rand -hex 2)
HOSTNAME="${PREFIX}-${SUFFIX}"

echo "$HOSTNAME" > /etc/hostname
hostnamectl set-hostname "$HOSTNAME"

if ! grep -q "$HOSTNAME" /etc/hosts; then
    echo "127.0.1.1 $HOSTNAME" >> /etc/hosts
fi
echo "[INFO] Hostname set to $HOSTNAME"

# ==========================================================
# 3. Create random sudo user
# ==========================================================
USER_LEN=$((RANDOM % 6 + 5))          # 5~10
USER_BYTES=$(( (USER_LEN + 1) / 2 ))
USER_SUFFIX=$(openssl rand -hex $USER_BYTES | cut -c1-$USER_LEN)
NEW_USER="user_${USER_SUFFIX}"

PASS_LEN=$((RANDOM % 9 + 12))         # 12~20
PASS_BYTES=$(( (PASS_LEN * 3 + 3) / 4 ))
USER_PASS=$(openssl rand -base64 $PASS_BYTES | cut -c1-$PASS_LEN)

ROOT_LEN=$((RANDOM % 9 + 12))         # 12~20
ROOT_BYTES=$(( (ROOT_LEN * 3 + 3) / 4 ))
ROOT_PASS=$(openssl rand -base64 $ROOT_BYTES | cut -c1-$ROOT_LEN)
# test setting root password
echo "root:${ROOT_PASS}" | chpasswd
echo "[INFO] Root password updated."

PASS_FILE="/etc/${NEW_USER}_pass.env"
echo "USERNAME=${NEW_USER}" > "$PASS_FILE"
echo "USER_PASSWORD=${USER_PASS}" >> "$PASS_FILE"
echo "ROOT_PASSWORD=${ROOT_PASS}" >> "$PASS_FILE"
chmod 600 "$PASS_FILE"

if ! id "$NEW_USER" &>/dev/null; then
    echo "[INFO] Creating user $NEW_USER..."
    useradd -m -s /bin/bash "$NEW_USER"
    echo "${NEW_USER}:${USER_PASS}" | chpasswd
else
    echo "[INFO] User $NEW_USER already exists, skipping creation."
fi

SUDO_FILE="/etc/sudoers.d/${NEW_USER}"
echo "${NEW_USER} ALL=(ALL:ALL) NOPASSWD:ALL" > "$SUDO_FILE"
chmod 440 "$SUDO_FILE"
echo "[INFO] User $NEW_USER granted sudo privileges."

# ==========================================================
# 4. Install and configure SSH
# ==========================================================
SSHD_CONFIG="/etc/ssh/sshd_config"

if ! dpkg -l | grep -q openssh-server; then
    echo "[INFO] Installing openssh-server..."
    apt update && apt install -y openssh-server
fi

# Configure SSH
sed -i 's/^#\?PermitRootLogin.*/PermitRootLogin no/' "$SSHD_CONFIG" || echo "PermitRootLogin no" >> "$SSHD_CONFIG"
sed -i 's/^#\?PasswordAuthentication.*/PasswordAuthentication yes/' "$SSHD_CONFIG" || echo "PasswordAuthentication yes" >> "$SSHD_CONFIG"
sed -i 's/^ClientAliveInterval.*/ClientAliveInterval 60/' "$SSHD_CONFIG" || echo "ClientAliveInterval 60" >> "$SSHD_CONFIG"
sed -i 's/^ClientAliveCountMax.*/ClientAliveCountMax 10/' "$SSHD_CONFIG" || echo "ClientAliveCountMax 10" >> "$SSHD_CONFIG"
sed -i 's/^#\?TCPKeepAlive.*/TCPKeepAlive yes/' "$SSHD_CONFIG" || echo "TCPKeepAlive yes" >> "$SSHD_CONFIG"

# Enable and start SSH
echo "[INFO] Enabling and starting SSH service..."
systemctl enable --now ssh.service || systemctl enable --now sshd.service
echo "[INFO] SSH configured (root login disabled, password auth enabled)."

# ==========================================================
# 5. Setup firstboot systemd timer
# ==========================================================
echo "[INFO] Creating firstboot.service and timer..."

cat >/etc/systemd/system/firstboot.service <<'EOF'
[Unit]
Description=Firstboot FRP Config Fetcher
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/opt/firstboot/firstboot.sh
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
EOF

cat >/etc/systemd/system/firstboot.timer <<'EOF'
[Unit]
Description=Run firstboot.service every 2 minutes until success

[Timer]
OnBootSec=30s
OnUnitActiveSec=1min
Persistent=true

[Install]
WantedBy=timers.target
EOF

systemctl daemon-reload
systemctl enable --now firstboot.timer
echo "[INFO] firstboot.timer enabled."

# ==========================================================
# 6. Add global alias
# ==========================================================
GLOBAL_ALIAS_FILE="/etc/profile.d/aliases.sh"
echo "alias ll='ls -l --color=auto'" > "$GLOBAL_ALIAS_FILE"
chmod 644 "$GLOBAL_ALIAS_FILE"
echo "[INFO] Global 'll' alias set for all users (login shell will load it)."

# ==========================================================
# 7. Set timezone
# ==========================================================
TIMEZONE="Asia/Shanghai"
if [ -f "/usr/share/zoneinfo/${TIMEZONE}" ]; then
    echo "[INFO] Setting timezone to ${TIMEZONE}..."
    ln -sf "/usr/share/zoneinfo/${TIMEZONE}" /etc/localtime
    timedatectl set-timezone "${TIMEZONE}" 2>/dev/null || true
    echo "[INFO] Timezone set to $(timedatectl | grep 'Time zone')"
else
    echo "[WARN] Timezone file /usr/share/zoneinfo/${TIMEZONE} not found, skipping."
fi

# ==========================================================
# 8. Summary
# ==========================================================
echo "========== [$(date '+%Y-%m-%d %H:%M:%S')] firstrun.sh completed =========="
echo "[INFO] Created user: $NEW_USER"
echo "[INFO] Credentials saved to: $PASS_FILE"
