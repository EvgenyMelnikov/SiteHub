#!/usr/bin/env bash
# Выпуск новой версии SiteHub: ./release.sh 0.1.1 "Что изменилось"
# Нужны: Go 1.24+, git и GitHub CLI (gh) с доступом на запись в репозиторий.
set -euo pipefail
VERSION="${1:?укажите номер версии, например 0.1.1}"
NOTES="${2:-Обновление $VERSION}"
REPO="EvgenyMelnikov/SiteHub"
cd "$(dirname "$0")"

go vet ./...
GOOS=windows GOARCH=amd64 go build -trimpath \
  -ldflags "-H windowsgui -s -w -X main.appVersion=$VERSION -X main.updateRepo=$REPO" \
  -o SiteHub.exe .
shasum -a 256 SiteHub.exe | cut -d' ' -f1 > SiteHub.exe.sha256

git add -A
git commit -m "Версия $VERSION" || true
git push origin HEAD

gh release create "v$VERSION" SiteHub.exe SiteHub.exe.sha256 --repo "$REPO" --title "SiteHub $VERSION" --notes "$NOTES"
echo "Готово: v$VERSION опубликована. Установленные копии обновятся в течение 10 минут."
