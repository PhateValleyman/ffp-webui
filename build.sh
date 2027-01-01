#!/bin/sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
DIST="$ROOT/dist"
VERSION=${VERSION:-2.1.0}
STAGE="$DIST/stage-$VERSION"

case "$VERSION" in
    ''|*[!0-9A-Za-z._-]*)
        echo "Invalid VERSION: $VERSION" >&2
        exit 2
        ;;
esac

PKG_NAME="ffp-webui-${VERSION}-python3.13-static-UNVERIFIED.txz"
SRC_NAME="ffp-webui-${VERSION}-source.tgz"
GO_NAME="ffp-webui-${VERSION}-go-armv5-UNVERIFIED"
PKG="$DIST/$PKG_NAME"
SRC="$DIST/$SRC_NAME"
GO_BIN="$DIST/$GO_NAME"

mkdir -p "$DIST"
rm -rf "$STAGE"
rm -f "$PKG" "$SRC" "$GO_BIN"

# Stage the Python executable, FFP startup/config files, and browser assets.
mkdir -p "$STAGE/ffp/bin" \
         "$STAGE/ffp/start" \
         "$STAGE/ffp/etc/ffp-webui" \
         "$STAGE/ffp/share/ffp-webui/assets"
cp "$ROOT/ffp/ffp/bin/ffp-webui" "$STAGE/ffp/bin/ffp-webui"
cp "$ROOT/ffp/ffp/bin/ffp_webui_common.py" "$STAGE/ffp/bin/ffp_webui_common.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_terminal.py" "$STAGE/ffp/bin/ffp_webui_terminal.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_backend.py" "$STAGE/ffp/bin/ffp_webui_backend.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_handler.py" "$STAGE/ffp/bin/ffp_webui_handler.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_accounts.py" "$STAGE/ffp/bin/ffp_webui_routes_accounts.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_adb.py" "$STAGE/ffp/bin/ffp_webui_routes_adb.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_files.py" "$STAGE/ffp/bin/ffp_webui_routes_files.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_luanti.py" "$STAGE/ffp/bin/ffp_webui_routes_luanti.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_packages.py" "$STAGE/ffp/bin/ffp_webui_routes_packages.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_rclone.py" "$STAGE/ffp/bin/ffp_webui_routes_rclone.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_system.py" "$STAGE/ffp/bin/ffp_webui_routes_system.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_routes_tweaks.py" "$STAGE/ffp/bin/ffp_webui_routes_tweaks.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_rclone.py" "$STAGE/ffp/bin/ffp_webui_rclone.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_luanti.py" "$STAGE/ffp/bin/ffp_webui_luanti.py"
cp "$ROOT/ffp/ffp/bin/ffp_webui_update.py" "$STAGE/ffp/bin/ffp_webui_update.py"
cp "$ROOT/ffp/ffp/start/ffp-webui.sh" "$STAGE/ffp/start/ffp-webui.sh"
cp "$ROOT/ffp/ffp/etc/ffp-webui/config.json" "$STAGE/ffp/etc/ffp-webui/config.json"
cp "$ROOT/internal/webui/assets/index.html" "$ROOT/internal/webui/assets/style.css" \
   "$ROOT/internal/webui/assets/app.js" "$ROOT/internal/webui/assets/icon.png" \
   "$STAGE/ffp/share/ffp-webui/assets/"

# Keep the server executable, startup hook executable, and config root-readable.
chmod 0755 "$STAGE/ffp/bin/ffp-webui" "$STAGE/ffp/start/ffp-webui.sh"
chmod 0644 \
           "$STAGE/ffp/bin/ffp_webui_common.py" \
           "$STAGE/ffp/bin/ffp_webui_terminal.py" \
           "$STAGE/ffp/bin/ffp_webui_backend.py" \
           "$STAGE/ffp/bin/ffp_webui_handler.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_accounts.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_adb.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_files.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_luanti.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_packages.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_rclone.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_system.py" \
           "$STAGE/ffp/bin/ffp_webui_routes_tweaks.py" \
           "$STAGE/ffp/bin/ffp_webui_rclone.py" \
           "$STAGE/ffp/bin/ffp_webui_luanti.py" \
           "$STAGE/ffp/bin/ffp_webui_update.py" \
           "$STAGE/ffp/etc/ffp-webui/config.json" \
           "$STAGE/ffp/share/ffp-webui/assets/index.html" \
           "$STAGE/ffp/share/ffp-webui/assets/style.css" \
           "$STAGE/ffp/share/ffp-webui/assets/app.js" \
           "$STAGE/ffp/share/ffp-webui/assets/icon.png"

# Build a root-owned xz-compressed FFP .txz package for the target funpkg.
# Keep the established UNVERIFIED suffix: the updater validates this exact asset name.
cd "$STAGE"
tar --owner=0 --group=0 --numeric-owner -cJf "$PKG" ffp

# Create a clean source archive without private request notes, NAS probes, or caches.
cd "$ROOT"
tar --exclude='__pycache__' --exclude='*.pyc' -czf "$SRC" \
    README.md CHANGELOG.md build.sh go.mod cmd internal ffp tests \
    references/rclone-webui-integration-research.md \
    references/next-release-design-notes.md \
    references/luanti-management-sources.md \
    references/github-release-update-research.md

# Cross-compile the Go backend for the ARMv5 target when a Go toolchain is
# available. The binary is a release asset next to the Python package; it is
# not part of the .txz and stays UNVERIFIED until it runs on the NSA320.
if command -v go >/dev/null 2>&1; then
    cd "$ROOT"
    CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=5 \
        go build -trimpath -ldflags '-s -w' -o "$GO_BIN" ./cmd/ffp-webui
    chmod 0755 "$GO_BIN"
else
    echo "warning: go toolchain not found; skipping $GO_NAME" >&2
fi

# Show artifact sizes and staged entry points for review.
cd "$DIST"
ls -lh "$PKG_NAME" "$SRC_NAME"
if [ -f "$GO_NAME" ]; then
    ls -lh "$GO_NAME"
fi
find "$STAGE/ffp" -type f -printf '%P %m %s bytes\n' | sort
