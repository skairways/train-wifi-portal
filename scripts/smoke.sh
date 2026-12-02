#!/usr/bin/env bash
# Быстрая проверка стенда: ./scripts/smoke.sh http://10.10.0.1
# Запускать с машины в сети стенда (или на самом сервере). Проверяет портал, API,
# каталог, HLS и ответы captive-проверок для «чужих» хостов.
set -u
BASE="${1:-http://10.10.0.1}"
HOSTPORT="${BASE#http://}"
pass=0; fail=0
ok()   { echo "  ✓ $*"; pass=$((pass+1)); }
bad()  { echo "  ✗ $*"; fail=$((fail+1)); }
code() { curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$@"; }

echo "== Портал $BASE"
[ "$(code "$BASE/")" = 200 ] && ok "главная 200" || bad "главная"
[ "$(code "$BASE/welcome")" = 200 ] && ok "/welcome 200" || bad "/welcome"
[ "$(code "$BASE/vendor/hls.light.min.js")" = 200 ] && ok "hls.js локально" || bad "hls.js"
[ "$(code "$BASE/api/health")" = 200 ] && ok "api health" || bad "api health"

echo "== Каталог"
CAT=$(curl -s --max-time 5 "$BASE/api/catalog")
N=$(echo "$CAT" | grep -o '"id":"[^"]*"' | wc -l | tr -d ' ')
[ "$N" -gt 0 ] && ok "тайтлов: $N" || bad "каталог пуст"
FIRST=$(echo "$CAT" | grep -o '"id":"[^"]*"' | head -1 | cut -d'"' -f4)
if [ -n "$FIRST" ]; then
  HLS=$(curl -s "$BASE/api/titles/$FIRST" | grep -o '"hls":"[^"]*"' | head -1 | cut -d'"' -f4)
  [ "$(code "$BASE$HLS")" = 200 ] && ok "master.m3u8 ($FIRST)" || bad "master.m3u8 $HLS"
  CT=$(curl -sI "$BASE$HLS" | grep -i '^content-type' | tr -d '\r')
  echo "$CT" | grep -qi mpegurl && ok "Content-Type плейлиста: ${CT#*: }" || bad "Content-Type плейлиста: $CT"
fi

echo "== Captive-проверки (без подтверждения ожидаем 302, после — успех)"
for spec in "captive.apple.com/hotspot-detect.html" "connectivitycheck.gstatic.com/generate_204" \
            "www.msftconnecttest.com/connecttest.txt" "detectportal.firefox.com/success.txt"; do
  host="${spec%%/*}"; path="/${spec#*/}"
  c=$(code -H "Host: $host" "$BASE$path")
  echo "  · $host$path -> $c"
done
echo "  (на сервере статус зависит от того, нажимали ли «Продолжить» с этого IP)"

echo
echo "Итог: успешно $pass, ошибок $fail"
[ "$fail" -eq 0 ]
