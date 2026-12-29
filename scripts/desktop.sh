#!/bin/sh
# Builds the cairn desktop app (beta).
#   macOS: dist/Cairn.app (universal) and dist/Cairn-<version>-macos.zip
#   Linux: dist/cairn-desktop-linux-<arch> (needs libgtk-3-dev and libwebkit2gtk-4.1-dev)
# Usage: scripts/desktop.sh [version]      e.g. scripts/desktop.sh 0.4.0
set -eu
cd "$(dirname "$0")/.."

VERSION="${1:-$(git describe --tags --always 2>/dev/null | sed 's/^v//')-beta}"
VERSION="${VERSION#v}"
LDFLAGS="-s -w -X main.Version=$VERSION"
mkdir -p dist

case "$(uname -s)" in
Darwin)
  APP=dist/Cairn.app
  rm -rf "$APP"
  mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
  for arch in arm64 amd64; do
    echo "building ${arch}…"
    CGO_ENABLED=1 GOOS=darwin GOARCH=$arch MACOSX_DEPLOYMENT_TARGET=13.0 \
      CGO_CFLAGS="-mmacosx-version-min=13.0 -Wno-deprecated-declarations" \
      CGO_LDFLAGS="-framework UniformTypeIdentifiers -mmacosx-version-min=13.0" \
      go build -tags desktop,production -trimpath -ldflags "$LDFLAGS" -o "dist/cairn-desktop-$arch" ./desktop
  done
  lipo -create -output "$APP/Contents/MacOS/Cairn" dist/cairn-desktop-arm64 dist/cairn-desktop-amd64
  rm dist/cairn-desktop-arm64 dist/cairn-desktop-amd64

  # The CLI rides along inside the app, so installing the app also gives
  # the terminal command and the MCP server other AI CLIs connect to.
  for arch in arm64 amd64; do
    CGO_ENABLED=0 GOOS=darwin GOARCH=$arch go build -trimpath \
      -ldflags "-s -w -X github.com/codingsushi79/cairn/internal/tui.Version=${VERSION}" -o "dist/cairn-cli-$arch" .
  done
  lipo -create -output "$APP/Contents/Resources/cairn" dist/cairn-cli-arm64 dist/cairn-cli-amd64
  rm dist/cairn-cli-arm64 dist/cairn-cli-amd64

  # Icon
  ICONSET=dist/cairn.iconset
  rm -rf "$ICONSET" && mkdir -p "$ICONSET"
  for s in 16 32 128 256 512; do
    sips -z $s $s desktop/build/appicon.png --out "$ICONSET/icon_${s}x${s}.png" >/dev/null
    d=$((s * 2))
    sips -z $d $d desktop/build/appicon.png --out "$ICONSET/icon_${s}x${s}@2x.png" >/dev/null
  done
  iconutil -c icns "$ICONSET" -o "$APP/Contents/Resources/icon.icns"
  rm -rf "$ICONSET"

  cat > "$APP/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key><string>Cairn</string>
  <key>CFBundleDisplayName</key><string>Cairn</string>
  <key>CFBundleExecutable</key><string>Cairn</string>
  <key>CFBundleIdentifier</key><string>dev.cairn.desktop</string>
  <key>CFBundleIconFile</key><string>icon</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>${VERSION%%-*}</string>
  <key>CFBundleVersion</key><string>$VERSION</string>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
  <key>LSApplicationCategoryType</key><string>public.app-category.developer-tools</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>NSHumanReadableCopyright</key><string>MIT License</string>
</dict>
</plist>
EOF
  # Ad-hoc signature: enough to run locally. Downloaded copies still need
  # right-click → Open the first time, until the app is notarized.
  codesign --force --deep --sign - "$APP" >/dev/null
  rm -f "dist/Cairn-$VERSION-macos.zip"
  ditto -c -k --keepParent "$APP" "dist/Cairn-$VERSION-macos.zip"
  echo "built $APP and dist/Cairn-$VERSION-macos.zip ($VERSION)"
  ;;
Linux)
  arch=$(go env GOARCH)
  CGO_ENABLED=1 go build -tags desktop,production,webkit2_41 -trimpath -ldflags "$LDFLAGS" -o "dist/cairn-desktop-linux-$arch" ./desktop
  echo "built dist/cairn-desktop-linux-$arch ($VERSION)"
  ;;
*)
  echo "unsupported OS: $(uname -s)" >&2
  exit 1
  ;;
esac
