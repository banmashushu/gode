#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
APP_DIR="$ROOT_DIR/dist/Gode.app"
BIN_DIR="$APP_DIR/Contents/MacOS"
RES_DIR="$APP_DIR/Contents/Resources"
ASSETS_DIR="$ROOT_DIR/assets"
VERSION="${VERSION:-$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["version"])' "$ROOT_DIR/mygo.json")}"

echo "Building Gode v$VERSION for macOS..."
mkdir -p "$BIN_DIR" "$RES_DIR" "$ASSETS_DIR"

if [ ! -f "$ASSETS_DIR/Gode.icns" ]; then
  echo "Generating Gode.icns..."
  (cd "$ROOT_DIR" && go run ./scripts/gen_icon.go "$ASSETS_DIR/icon_1024.png" "$ASSETS_DIR/Gode.icns")
fi

(cd "$ROOT_DIR" && go build -ldflags="-s -w" -o "$BIN_DIR/Gode" .)
cp "$ASSETS_DIR/Gode.icns" "$RES_DIR/Gode.icns"

cat > "$APP_DIR/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleExecutable</key>
  <string>Gode</string>
  <key>CFBundleIconFile</key>
  <string>Gode</string>
  <key>CFBundleIdentifier</key>
  <string>dev.gode.ide</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>Gode</string>
  <key>CFBundleDisplayName</key>
  <string>Gode</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
EOF

# Advertise the same Finder document types as the MyGo release build.
python3 - "$ROOT_DIR/mygo.json" "$APP_DIR/Contents/Info.plist" <<'PYPLIST'
import json
import plistlib
import sys

manifest_path, plist_path = sys.argv[1:]
with open(manifest_path, encoding="utf-8") as manifest:
    types = json.load(manifest)["macos"]["infoPlist"]["CFBundleDocumentTypes"]
with open(plist_path, "rb") as plist:
    info = plistlib.load(plist)
info["CFBundleDocumentTypes"] = types
with open(plist_path, "wb") as plist:
    plistlib.dump(info, plist)
PYPLIST

if command -v codesign >/dev/null 2>&1; then
  codesign --force --deep --sign - "$APP_DIR" >/dev/null 2>&1 || true
fi

echo "Built $APP_DIR"
