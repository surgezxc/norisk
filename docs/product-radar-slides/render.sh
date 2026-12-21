#!/bin/sh
# Рендер PNG 1080x1920 (01..05) и OG-обложки 1200x630 через playwright-cli. Запуск: sh render.sh
cd "$(dirname "$0")"
python3 -m http.server 8791 >/dev/null 2>&1 &
SRV=$!
trap 'kill $SRV 2>/dev/null || true' EXIT
sleep 1
for f in 0*.html; do
  playwright-cli -s=slides open "http://localhost:8791/$f" >/dev/null
  playwright-cli -s=slides resize 1080 1920 >/dev/null
  playwright-cli -s=slides screenshot --filename="${f%.html}.png" >/dev/null
done
if [ -f og-cover.html ]; then
  playwright-cli -s=slides open "http://localhost:8791/og-cover.html" >/dev/null
  playwright-cli -s=slides resize 1200 630 >/dev/null
  playwright-cli -s=slides screenshot --filename="og-cover.png" >/dev/null
fi
playwright-cli -s=slides close
rm -rf .playwright-cli
