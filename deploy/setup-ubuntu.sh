#!/usr/bin/env bash
# Подготовка чистого Ubuntu Server 24.04 под стенд. Запуск: sudo ./deploy/setup-ubuntu.sh enp2s0
# Нужен интернет (второй интерфейс) — только на время установки.
set -euo pipefail
LAN_IF="${1:?укажите LAN-интерфейс, например: sudo $0 enp2s0}"
REPO_DIR="$(cd "$(dirname "$0")/.." && pwd)"

echo "== Docker"
if ! command -v docker >/dev/null; then
  apt-get update
  apt-get install -y ca-certificates curl
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo $VERSION_CODENAME) stable" \
    > /etc/apt/sources.list.d/docker.list
  apt-get update
  apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin
fi
systemctl enable --now docker containerd

echo "== Пакеты для диагностики"
apt-get install -y tcpdump iptables-persistent lm-sensors sqlite3 || true

echo "== Статический адрес 10.10.0.1/23 на $LAN_IF"
sed "s/enp2s0/$LAN_IF/" "$REPO_DIR/deploy/01-portal-netplan.yaml" > /etc/netplan/01-portal.yaml
chmod 600 /etc/netplan/01-portal.yaml
netplan apply

echo "== Запрет маршрутизации из сети стенда (клиенты не должны попасть в интернет)"
# Docker включает ip_forward; цепочка DOCKER-USER проверяется до его правил
iptables -N DOCKER-USER 2>/dev/null || true
iptables -C DOCKER-USER -i "$LAN_IF" -j DROP 2>/dev/null || iptables -I DOCKER-USER -i "$LAN_IF" -j DROP
iptables -C FORWARD -i "$LAN_IF" -j DROP 2>/dev/null || iptables -I FORWARD -i "$LAN_IF" -j DROP
# HTTPS на портал отклоняем сразу (быстрый отказ вместо таймаута у проверок ОС)
iptables -C INPUT -i "$LAN_IF" -p tcp --dport 443 -j REJECT --reject-with tcp-reset 2>/dev/null || \
  iptables -I INPUT -i "$LAN_IF" -p tcp --dport 443 -j REJECT --reject-with tcp-reset
netfilter-persistent save || true

echo "== Журнал systemd: ограничение размера"
mkdir -p /etc/systemd/journald.conf.d
printf '[Journal]\nSystemMaxUse=200M\n' > /etc/systemd/journald.conf.d/portal.conf
systemctl restart systemd-journald

echo "== .env"
cd "$REPO_DIR"
if [ ! -f .env ]; then cp .env.example .env; fi
sed -i "s/^LAN_IF=.*/LAN_IF=$LAN_IF/" .env
mkdir -p data/dnsmasq content/inbox content/media

echo
echo "Готово. Дальше:"
echo "  1) make hashpw  -> вставьте хеш в ADMIN_PASSWORD_HASH в .env, поменяйте ADMIN_PATH"
echo "  2) make up      -> сборка и запуск (нужен интернет только на этот шаг)"
echo "  3) make prepare -> подготовка контента из content/inbox"
