#!/usr/bin/env bash
# Syncs the local dux-music fork with upstream/master (rebasing local patches on
# top), pushes the updated fork to origin, and rebuilds/installs the Arch
# package whenever HEAD changed or dux-music-custom-git is not yet installed.
set -euo pipefail

UPSTREAM_URL="https://github.com/duxlabs-dev/dux-music.git"
UPSTREAM_BRANCH="master"
PKGNAME="dux-music-custom-git"

repo=$(cd "$(dirname "$0")/../.." && pwd)
build_dir="${XDG_CACHE_HOME:-$HOME/.cache}/dux-music-pkgbuild"

do_sync=1
do_push=1
do_force=0

for arg in "$@"; do
    case "$arg" in
        --no-sync) do_sync=0 ;;
        --no-push) do_push=0 ;;
        --push) do_push=1 ;;
        --force) do_force=1 ;;
        -h|--help)
            cat <<EOF
Usage: $(basename "$0") [--no-sync] [--no-push] [--force]

  --no-sync  Skip fetching/rebasing upstream; build current HEAD as-is.
  --no-push  Do not push the rebased branch to origin.
  --force    Rebuild and reinstall even if $PKGNAME already matches HEAD.
EOF
            exit 0
            ;;
        *)
            echo "unknown option: $arg" >&2
            exit 2
            ;;
    esac
done

cd "$repo"

if [ "$do_sync" -eq 1 ]; then
    if [ -n "$(git status --porcelain)" ]; then
        echo "dux-music: working tree has uncommitted changes; commit or stash them first." >&2
        exit 1
    fi

    branch=$(git symbolic-ref --short HEAD 2>/dev/null || true)
    if [ -z "$branch" ]; then
        echo "dux-music: HEAD is detached; check out your fork branch first." >&2
        exit 1
    fi

    if ! git remote get-url upstream >/dev/null 2>&1; then
        git remote add upstream "$UPSTREAM_URL"
    elif [ "$(git remote get-url upstream)" != "$UPSTREAM_URL" ]; then
        git remote set-url upstream "$UPSTREAM_URL"
    fi

    echo "dux-music: fetching upstream ($UPSTREAM_URL)..."
    git fetch upstream --tags

    behind=$(git rev-list --count "HEAD..upstream/$UPSTREAM_BRANCH")
    if [ "$behind" -gt 0 ]; then
        echo "dux-music: rebasing $branch onto upstream/$UPSTREAM_BRANCH ($behind new commits)..."
        if ! git rebase "upstream/$UPSTREAM_BRANCH"; then
            git rebase --abort || true
            echo "dux-music: rebase hit conflicts and was aborted to keep the repo clean." >&2
            echo "Resolve manually with:" >&2
            echo "  git -C \"$repo\" rebase upstream/$UPSTREAM_BRANCH" >&2
            exit 1
        fi
        git submodule update --init dux-qml-common
        if [ "$do_push" -eq 1 ] && git remote get-url origin >/dev/null 2>&1; then
            echo "dux-music: updating origin/$branch..."
            git push --force-with-lease origin "$branch"
        fi
    else
        echo "dux-music: already up to date with upstream/$UPSTREAM_BRANCH."
        git submodule update --init dux-qml-common
    fi
fi

base=$(git describe --tags --match 'v[0-9]*' --abbrev=0 2>/dev/null | sed 's/^v//')
base=${base:-0.2.0}
want_ver="${base}.r$(git rev-list --count HEAD).g$(git rev-parse --short=8 HEAD)-1"
installed_ver=$(pacman -Q "$PKGNAME" 2>/dev/null | awk '{print $2}' || true)

if [ "$do_force" -eq 0 ] && [ "$installed_ver" = "$want_ver" ]; then
    echo "dux-music: $PKGNAME $installed_ver is already installed and up to date."
    exit 0
fi

echo "dux-music: building $PKGNAME $want_ver (installed: ${installed_ver:-none})..."
mkdir -p "$build_dir"
cp -f "$repo/distro/arch/PKGBUILD" "$build_dir/PKGBUILD"

build_branch=$(git symbolic-ref --short HEAD 2>/dev/null || true)
(
    cd "$build_dir"
    DUX_MUSIC_REPO="$repo" DUX_MUSIC_BRANCH="$build_branch" makepkg -si --needed --clean
)

if pgrep -xu "$USER" dmusic >/dev/null 2>&1; then
    echo "dux-music: updated. Restart the running daemon when ready: dmusic quit"
fi
