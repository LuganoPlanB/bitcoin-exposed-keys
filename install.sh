#!/bin/sh
# SPDX-License-Identifier: MIT
set -eu

download() {
    curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
        --retry 2 --connect-timeout 15 --max-time 180 "$@"
}

cleanup() {
    if [ -n "${pending_file:-}" ]; then
        rm -f -- "$pending_file"
    fi
    rm -rf -- "$stage"
}

install_file() {
    target_file=$prefix/$1
    [ ! -d "$target_file" ] || {
        printf 'Install target is a directory: %s\n' "$target_file" >&2
        return 1
    }
    install -d -- "${target_file%/*}"
    pending_file=$(mktemp "$target_file.tmp.XXXXXXXX")
    install -m "$2" -- "$stage/$1" "$pending_file"
    mv -fT -- "$pending_file" "$target_file"
    pending_file=
}

main() {
    if [ "${1:-}" = "--help" ]; then
        printf 'Usage: PREFIX=/path sh install.sh [latest|vMAJOR.MINOR.PATCH]\n'
        return
    fi
    if [ "$#" -gt 1 ]; then
        printf 'Expected at most one release version. See --help.\n' >&2
        return 2
    fi
    if [ "$(uname -s)" != Linux ] || [ "$(uname -m)" != x86_64 ]; then
        printf 'The released package requires Linux x86_64.\n' >&2
        return 1
    fi
    for tool in curl awk install mktemp mv rm sha256sum tar; do
        command -v "$tool" >/dev/null 2>&1 || {
            printf 'Missing required command: %s\n' "$tool" >&2
            return 1
        }
    done
    prefix=${PREFIX:-${HOME:?Set HOME or PREFIX}/.local}
    case "$prefix" in
        /*) ;;
        *) printf 'PREFIX must be an absolute path.\n' >&2; return 2 ;;
    esac

    releases=https://github.com/LuganoPlanB/bitcoin-exposed-keys/releases
    version=${1:-latest}
    if [ "$version" = latest ]; then
        tag_url=$(download -o /dev/null -w '%{url_effective}' "$releases/latest")
        case "$tag_url" in
            "$releases/tag/"*) version=${tag_url#"$releases/tag/"} ;;
            *) printf 'Could not resolve the latest GitHub release.\n' >&2; return 1 ;;
        esac
    fi
    if ! printf '%s\n' "$version" | awk '
        /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/ { valid=1 }
        END { exit !(NR == 1 && valid) }'; then
        printf 'Invalid release version: %s\n' "$version" >&2
        return 2
    fi

    stage=$(mktemp -d)
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    archive=bitcoin-exposed-keys-linux-x86_64.tar.gz
    download "$releases/download/$version/$archive" -o "$stage/$archive"
    download "$releases/download/$version/$archive.sha256" -o "$stage/$archive.sha256"
    digest=$(awk -v name="$archive" '
        NF == 2 && $2 == name && length($1) == 64 && $1 ~ /^[0-9a-fA-F]+$/ { digest=$1; matched++ }
        END { if (matched != 1) exit 1; print digest }' "$stage/$archive.sha256") || {
        printf 'Invalid release checksum.\n' >&2
        return 1
    }
    (
        cd -- "$stage"
        printf '%s  %s\n' "$digest" "$archive" | sha256sum -c -
        tar -xzf "$archive" -- bin/bitcoin-exposed-keys share/man/man1/bitcoin-exposed-keys.1 \
            share/doc/bitcoin-exposed-keys
    )
    test "$("$stage/bin/bitcoin-exposed-keys" version)" = "$version"
    install_file share/man/man1/bitcoin-exposed-keys.1 644
    for doc in LICENSE README.md THIRD_PARTY_NOTICES; do
        install_file "share/doc/bitcoin-exposed-keys/$doc" 644
    done
    install_file bin/bitcoin-exposed-keys 755
    printf 'Installed bitcoin-exposed-keys %s in %s/bin\n' "$version" "$prefix"
}

main "$@"
