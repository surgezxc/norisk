#!/bin/sh
# Рендер PNG 1080x1920 через playwright-cli. Запуск: sh render.sh
cd "$(dirname "$0")"
python3 -m http.server 8791 >/dev/null 2>&1 & SRV=$!; sleep 1
for f in 0*.html; do
  playwright-cli -s=slides open "http://localhost:8791/$f" >/dev/null
  playwright-cli -s=slides resize 1080 1920 >/dev/null
  playwright-cli -s=slides screenshot --filename="${f%.html}.png" >/dev/null
done
playwright-cli -s=slides close; kill $SRV
