#!/bin/sh
# cairn installer: curl -fsSL https://cairn.sushii.dev/install.sh | sh
#
# Downloads the latest release binary for this OS/arch into ~/.local/bin
# (or $CAIRN_INSTALL_DIR). Falls back to `go install` when no release
# binary is available.
set -eu

REPO="${CAIRN_REPO:-codingsushi79/cairn}"
VERSION="${CAIRN_VERSION:-latest}"
BASE="${CAIRN_BASE_URL:-https://github.com/$REPO/releases}"
DIR="${CAIRN_INSTALL_DIR:-$HOME/.local/bin}"

say() { printf '\033[1;38;5;150m▲\033[0m %s\n' "$*"; }
die() { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
  darwin|linux) ;;
  mingw*|msys*|cygwin*) die "on Windows, run: go install github.com/$REPO@latest" ;;
  *) die "unsupported OS: $os" ;;
esac
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) die "unsupported architecture: $arch" ;;
esac

asset="cairn_${os}_${arch}.tar.gz"
if [ "$VERSION" = latest ]; then
  url="$BASE/latest/download/$asset"
else
  url="$BASE/download/$VERSION/$asset"
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

say "downloading $asset"
if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL "$1" -o "$2"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -qO "$2" "$1"; }
else
  die "need curl or wget"
fi

if fetch "$url" "$tmp/$asset" 2>/dev/null; then
  # Verify against the release's checksums when they're available.
  if fetch "${url%/*}/checksums.txt" "$tmp/checksums.txt" 2>/dev/null; then
    want=$(grep " $asset\$" "$tmp/checksums.txt" | cut -d' ' -f1)
    if command -v sha256sum >/dev/null 2>&1; then
      got=$(sha256sum "$tmp/$asset" | cut -d' ' -f1)
    else
      got=$(shasum -a 256 "$tmp/$asset" | cut -d' ' -f1)
    fi
    [ -n "$want" ] && [ "$want" = "$got" ] || die "checksum mismatch for $asset; not installing"
    say "checksum ok"
  fi
  tar -xzf "$tmp/$asset" -C "$tmp"
  mkdir -p "$DIR"
  install -m 0755 "$tmp/cairn" "$DIR/cairn"
elif command -v go >/dev/null 2>&1; then
  say "no release binary found; building with go install"
  GOBIN="$DIR" go install "github.com/$REPO@$VERSION"
else
  die "could not download $url and Go is not installed (https://go.dev/dl)"
fi

say "installed $("$DIR/cairn" --version) to $DIR/cairn"
case ":$PATH:" in
  *":$DIR:"*) ;;
  *) say "add it to your PATH:  export PATH=\"$DIR:\$PATH\"" ;;
esac
# Give every installed AI CLI (Claude Code, Codex, Gemini CLI, Cursor,
# opencode) cairn's tools and skill right away.
if [ "${CAIRN_NO_INTEGRATE:-}" != 1 ]; then
  say "connecting to your installed AI CLIs"
  "$DIR/cairn" integrate || true
fi
cat <<'EOF'

  Next: give cairn a model, any of
    export ANTHROPIC_API_KEY=...     (or: ant auth login)
    export OPENAI_API_KEY=...        GEMINI_API_KEY, OPENROUTER_API_KEY, GROQ_API_KEY, ...
    ollama serve                     local models, free
    claude / codex / gemini          installed AI CLIs are detected too

  Then run:  cairn
  Later:     cairn update
EOF
