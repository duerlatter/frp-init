#!/bin/bash
# ==========================================================
# uninstall_firstboot.sh - 安全可重复执行的卸载 firstboot + FRPC 服务脚本
# ==========================================================

set -e

echo "[INFO] Starting firstboot uninstall at $(date)"

# -----------------------------
# 1. 停止并禁用 firstboot 服务/定时器
# -----------------------------
echo "[INFO] Stopping firstboot services..."
if systemctl list-unit-files | grep -q "^firstboot.service"; then
    systemctl disable --now firstboot.service >/dev/null 2>&1 || true
fi
if systemctl list-unit-files | grep -q "^firstboot.timer"; then
    systemctl disable --now firstboot.timer >/dev/null 2>&1 || true
fi
[ -f /etc/systemd/system/firstboot.service ] && rm -f /etc/systemd/system/firstboot.service
[ -f /etc/systemd/system/firstboot.timer ] && rm -f /etc/systemd/system/firstboot.timer

# -----------------------------
# 2. 停止并卸载 frpc 服务
# -----------------------------
echo "[INFO] Stopping frpc service..."
if systemctl list-unit-files | grep -q "^frpc.service"; then
    systemctl stop frpc >/dev/null 2>&1 || true
    systemctl disable frpc >/dev/null 2>&1 || true
fi
[ -f /etc/systemd/system/frpc.service ] && rm -f /etc/systemd/system/frpc.service
[ -f /usr/local/bin/frpc ] && rm -f /usr/local/bin/frpc

# -----------------------------
# 3. 停止并卸载 refresh_frpc 服务/定时器
# -----------------------------
echo "[INFO] Stopping refresh_frpc services..."
if systemctl list-unit-files | grep -q "^refresh_frpc.service"; then
    systemctl stop refresh_frpc.service >/dev/null 2>&1 || true
    systemctl disable refresh_frpc.service >/dev/null 2>&1 || true
fi
if systemctl list-unit-files | grep -q "^refresh_frpc.timer"; then
    systemctl disable --now refresh_frpc.timer >/dev/null 2>&1 || true
fi
[ -f /etc/systemd/system/refresh_frpc.service ] && rm -f /etc/systemd/system/refresh_frpc.service
[ -f /etc/systemd/system/refresh_frpc.timer ] && rm -f /etc/systemd/system/refresh_frpc.timer
[ -f /usr/local/bin/refresh_frpc.sh ] && rm -f /usr/local/bin/refresh_frpc.sh

# -----------------------------
# 4. 删除 firstboot 日志和配置
# -----------------------------
echo "[INFO] Removing firstboot log and config files..."
[ -f /opt/firstboot/log/firstboot.log ] && rm -f /opt/firstboot/log/firstboot.log
[ -d /etc/frp ] && rm -rf /etc/frp
[ -f /etc/root_pass.env ] && rm -f /etc/root_pass.env

# -----------------------------
# 5. 重新加载 systemd
# -----------------------------
systemctl daemon-reload

echo "[INFO] Uninstall completed at $(date)"
exit 0
