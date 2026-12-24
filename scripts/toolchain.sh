# Sourced from the project root: puts the go that go.mod's `toolchain` line pins
# on PATH, installing what is missing.
toolchain="${TOOLCHAIN_DIR:-$HOME/.local/share/toolchain}"
go_version="$(sed -n 's/^toolchain go//p' go.mod)"
host_os="$(uname -s | tr '[:upper:]' '[:lower:]')" # linux or darwin
case "$(uname -m)" in aarch64 | arm64) go_arch=arm64 ;; *) go_arch=amd64 ;; esac

# with no go to start from: a tarball, unpacked aside and then moved into place
case "$(command -v go || true)" in
  '' | */mise/*)
    go_dir="$toolchain/go-$go_version"
    if [ ! -d "$go_dir" ]; then
      mkdir -p "$toolchain"
      tmp="$(mktemp -d "$toolchain/.tmp.XXXXXX")"
      if curl -fsSL "https://go.dev/dl/go$go_version.$host_os-$go_arch.tar.gz" | tar xz -C "$tmp" --strip-components=1; then
        mv "$tmp" "$go_dir" 2>/dev/null || rm -rf "$tmp"
      else
        rm -rf "$tmp"
        echo "✗ could not install go $go_version" >&2
        return 1
      fi
    fi
    export PATH="$go_dir/bin:$PATH"
    ;;
esac
# any other go fetches exactly this version itself
export GOTOOLCHAIN="go$go_version"
