#!/usr/bin/env bash
#
# install.sh - install cluster into ~/.local/bin, and check the cluster
#
# From a checkout with Go 1.23+, it builds that checkout. Otherwise, e.g.
# piped from the web on a fresh Ubuntu, it downloads the latest release
# binary (no Go, git or make needed):
#   wget -qO- https://raw.githubusercontent.com/lunar-photon/cluster/main/install.sh | bash
#
set -euo pipefail

REPO=https://github.com/lunar-photon/cluster
# CLUSTER_RELEASE_URL overrides where release binaries come from (tests).
RELEASE_URL="${CLUSTER_RELEASE_URL:-$REPO/releases/latest/download}"

# go_ok: Go is installed and at least the 1.23 that go.mod needs.
go_ok() {
    command -v go >/dev/null 2>&1 || return 1
    local v
    v=$(go env GOVERSION 2>/dev/null) || return 1
    v=${v#go}
    local major=${v%%.*} rest=${v#*.}
    local minor=${rest%%[!0-9]*}
    ((major > 1 || (major == 1 && minor >= 23)))
}

fetch() { # fetch URL FILE, with curl or wget (Ubuntu desktop ships only wget)
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL -o "$2" "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O "$2" "$1"
    else
        echo "Need curl or wget to download cluster (sudo apt install wget)." >&2
        return 1
    fi
}

# download_release DIR: the release binary for this OS and CPU, checked
# against the release's SHA256SUMS, saved as DIR/cluster.
download_release() {
    local os arch name
    os=$(uname -s | tr '[:upper:]' '[:lower:]')
    case "$(uname -m)" in
        x86_64 | amd64) arch=amd64 ;;
        aarch64 | arm64) arch=arm64 ;;
        *) echo "No prebuilt cluster for $(uname -m); install Go 1.23+ and run ./install.sh in a clone of $REPO." >&2; return 1 ;;
    esac
    case "$os" in linux | darwin) ;; *) echo "No prebuilt cluster for $os." >&2; return 1 ;; esac
    name="cluster-$os-$arch"
    echo "Downloading $name from $RELEASE_URL..."
    fetch "$RELEASE_URL/$name" "$1/$name" || { echo "Download failed." >&2; return 1; }
    fetch "$RELEASE_URL/SHA256SUMS" "$1/SHA256SUMS" || { echo "Could not download SHA256SUMS." >&2; return 1; }
    local want got
    want=$(awk -v n="$name" '$2 == n || $2 == "*" n {print $1}' "$1/SHA256SUMS")
    if command -v sha256sum >/dev/null 2>&1; then
        got=$(sha256sum "$1/$name" | awk '{print $1}')
    else
        got=$(shasum -a 256 "$1/$name" | awk '{print $1}')
    fi
    if [[ -z $want || $want != "$got" ]]; then
        echo "Checksum mismatch for $name; not installing it." >&2
        return 1
    fi
    mv "$1/$name" "$1/cluster"
    chmod 755 "$1/cluster"
}

main() {
    local PREFIX="${PREFIX:-$HOME/.local}"
    local BACKUP="${XDG_DATA_HOME:-$HOME/.local/share}/cluster/previous-install/$(date +%Y%m%d-%H%M%S)"

    # A checkout: the folder of this script, when it holds go.mod. Piped
    # into bash there is no script file, so never a checkout.
    local src="" new
    if [[ -n "${BASH_SOURCE[0]:-}" && -f "${BASH_SOURCE[0]}" ]]; then
        local d
        d=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
        [[ -f $d/go.mod ]] && src=$d
    fi

    tmp=$(mktemp -d) # global: the EXIT trap runs after main returns
    trap 'rm -rf "$tmp"' EXIT
    if [[ -n $src ]] && go_ok; then
        # Never falls back to a release when this build fails: that would
        # hide a compile error behind an older binary.
        local version
        version=$(git -C "$src" describe --tags --always --dirty 2>/dev/null || echo dev)
        echo "Building cluster $version..."
        (cd "$src" && CGO_ENABLED=0 go build -trimpath \
            -ldflags "-s -w -X github.com/lunar-photon/cluster/internal/cli.Version=$version" \
            -o bin/cluster ./cmd/cluster)
        new=$src/bin/cluster
    else
        [[ -n $src ]] && echo "Go 1.23+ not found, so installing the latest release instead of building this checkout."
        download_release "$tmp"
        new=$tmp/cluster
    fi

    # Keep the previous install instead of overwriting it. Each run gets its
    # own folder, so reinstalling never replaces an older backup.
    local saved=0 old
    for old in cluster cluster-tui cluster-jupyter; do
        if [[ $old == cluster ]] && cmp -s "$PREFIX/bin/cluster" "$new"; then
            continue # same build already installed
        fi
        if [[ -e "$PREFIX/bin/$old" ]]; then
            mkdir -p "$BACKUP"
            mv -f "$PREFIX/bin/$old" "$BACKUP/$old"
            saved=1
        fi
    done
    if [[ $saved == 1 ]]; then
        echo "Previous install moved to $BACKUP (move the files back to $PREFIX/bin to restore it)."
    fi

    install -Dm755 "$new" "$PREFIX/bin/cluster"
    echo "Installed $PREFIX/bin/cluster ($("$PREFIX/bin/cluster" --version 2>/dev/null || true))"

    case ":$PATH:" in
        *":$PREFIX/bin:"*) ;;
        *) echo "$PREFIX/bin is not on your PATH. On Ubuntu, log out and back in (~/.profile adds it once it exists), or run: export PATH=\"$PREFIX/bin:\$PATH\"" ;;
    esac

    # Tools cluster calls on this computer. ssh is needed; the rest only for
    # some commands.
    local missing=() t
    for t in ssh rsync sshfs; do
        command -v "$t" >/dev/null 2>&1 || missing+=("$t")
    done
    python3 -m pip --version >/dev/null 2>&1 || missing+=(pip)
    if ((${#missing[@]})); then
        echo "Not found here: ${missing[*]} (ssh: every command; rsync: sync and submit; sshfs: mount; pip: installing JupyterLab on the cluster)."
        if command -v apt-get >/dev/null 2>&1; then
            local pkgs=() m
            for m in "${missing[@]}"; do
                case $m in ssh) pkgs+=(openssh-client) ;; pip) pkgs+=(python3-pip) ;; *) pkgs+=("$m") ;; esac
            done
            echo "  sudo apt install ${pkgs[*]}"
        fi
    fi

    # Check the cluster and offer to install tmux there. Needs a configured
    # host. Its questions go to the terminal, never to a piped script.
    if "$PREFIX/bin/cluster" config show 2>/dev/null | grep -Eq '^host = ".+"'; then
        echo
        local in=/dev/null
        if [[ -t 1 ]] && { : </dev/tty; } 2>/dev/null; then in=/dev/tty; fi
        "$PREFIX/bin/cluster" setup <"$in" || echo "Cluster check failed; run 'cluster setup' later."
        if [[ ! -f "${XDG_CONFIG_HOME:-$HOME/.config}/cluster/config.toml" ]]; then
            echo
            echo "Your old config is read as-is; 'cluster config migrate' converts it to config.toml (the old file is kept)."
        fi
    else
        echo "Run 'cluster init' to set up your cluster."
    fi
}

# Last line: a download cut short never runs a partial script.
main "$@"
