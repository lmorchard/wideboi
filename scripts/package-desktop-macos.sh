#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "desktop-app requires macOS" >&2
  exit 1
fi

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
icon_source="$repo_root/cmd/wideboi/assets/appicon.png"
binary="${1:?binary path required}"
bundle="${2:?app bundle path required}"

mkdir -p "$bundle/Contents/MacOS" "$bundle/Contents/Resources"
cp "$binary" "$bundle/Contents/MacOS/wideboi-desktop"
chmod 755 "$bundle/Contents/MacOS/wideboi-desktop"

# macOS takes the Finder and Dock icon from the bundle, not from the running
# process, so build a .icns from the same PNG the binary embeds. iconutil needs
# an iconset whose file names map to pixel sizes; larger sizes reuse the 512px
# source, so there is no 1024px entry.
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
iconset="$work/wideboi.iconset"
mkdir -p "$iconset"
sips -z 16 16 "$icon_source" --out "$iconset/icon_16x16.png" >/dev/null
sips -z 32 32 "$icon_source" --out "$iconset/icon_16x16@2x.png" >/dev/null
sips -z 32 32 "$icon_source" --out "$iconset/icon_32x32.png" >/dev/null
sips -z 64 64 "$icon_source" --out "$iconset/icon_32x32@2x.png" >/dev/null
sips -z 128 128 "$icon_source" --out "$iconset/icon_128x128.png" >/dev/null
sips -z 256 256 "$icon_source" --out "$iconset/icon_128x128@2x.png" >/dev/null
sips -z 256 256 "$icon_source" --out "$iconset/icon_256x256.png" >/dev/null
sips -z 512 512 "$icon_source" --out "$iconset/icon_256x256@2x.png" >/dev/null
sips -z 512 512 "$icon_source" --out "$iconset/icon_512x512.png" >/dev/null
iconutil -c icns "$iconset" -o "$bundle/Contents/Resources/wideboi.icns"

cat > "$bundle/Contents/Info.plist" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>io.github.lmorchard.wideboi</string>
  <key>CFBundleName</key><string>wideboi</string>
  <key>CFBundleDisplayName</key><string>wideboi</string>
  <key>CFBundleExecutable</key><string>wideboi-desktop</string>
  <key>CFBundleIconFile</key><string>wideboi.icns</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict>
</plist>
EOF
