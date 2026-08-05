#!/bin/sh
# 验证 Go 归档的身份、精确清单、目标架构和本机可执行性。
set -eu

if [ "$#" -ne 4 ]; then
    echo "usage: $0 DARWIN_AMD64 DARWIN_ARM64 LINUX_AMD64 LINUX_ARM64" >&2
    exit 2
fi

host_os=$(uname -s | tr '[:upper:]' '[:lower:]')
host_arch=$(uname -m)
case "$host_arch" in
    x86_64) host_arch=amd64 ;;
    arm64|aarch64) host_arch=arm64 ;;
esac

host_archive=
common_version=
seen_targets='|'
for archive in "$@"; do
    if [ ! -f "$archive" ]; then
        echo "distribution artifact not found: $archive" >&2
        exit 1
    fi
    filename=$(basename "$archive")
    identity=${filename%.tar.gz}
    case "$identity" in
        nanocode_*_darwin_amd64|nanocode_*_darwin_arm64|nanocode_*_linux_amd64|nanocode_*_linux_arm64) ;;
        *) echo "invalid archive name: $filename" >&2; exit 1 ;;
    esac
    without_name=${identity#nanocode_}
    target_arch=${without_name##*_}
    without_arch=${without_name%_*}
    target_os=${without_arch##*_}
    version=${without_arch%_*}
    if [ -z "$version" ]; then
        echo "archive version is empty: $archive" >&2
        exit 1
    fi
	if [ -z "$common_version" ]; then
		common_version=$version
	elif [ "$version" != "$common_version" ]; then
		echo "archive versions do not match: $version != $common_version" >&2
		exit 1
	fi
	target=$target_os/$target_arch
	case "$seen_targets" in
		*"|$target|"*) echo "duplicate archive target: $target" >&2; exit 1 ;;
	esac
	seen_targets=$seen_targets$target'|'

    expected=$(printf '%s\n' \
        "$identity/" \
        "$identity/CHANGELOG.md" \
        "$identity/LICENSE" \
        "$identity/README.md" \
        "$identity/nanocode")
    actual=$(tar -tzf "$archive" | LC_ALL=C sort)
    if [ "$actual" != "$expected" ]; then
        echo "archive file list mismatch: $archive" >&2
        printf 'expected:\n%s\nactual:\n%s\n' "$expected" "$actual" >&2
        exit 1
    fi

    temp_dir=$(mktemp -d "${TMPDIR:-/tmp}/nanocode-dist.XXXXXX")
    trap 'rm -rf "$temp_dir"' EXIT HUP INT TERM
    tar -xzf "$archive" -C "$temp_dir"
    binary=$temp_dir/$identity/nanocode
    build_info=$(go version -m "$binary")
    if ! printf '%s\n' "$build_info" | grep -Fq "GOOS=$target_os" || \
       ! printf '%s\n' "$build_info" | grep -Fq "GOARCH=$target_arch"; then
        echo "binary target does not match archive name: $archive" >&2
        exit 1
    fi
    if [ "$target_os" = "$host_os" ] && [ "$target_arch" = "$host_arch" ]; then
        binary_version=$($binary --version)
        if [ "$binary_version" != "$version" ]; then
            echo "binary version $binary_version does not match archive version $version" >&2
            exit 1
        fi
        host_archive=$archive
    fi
    rm -rf "$temp_dir"
    trap - EXIT HUP INT TERM
done

if [ -z "$host_archive" ]; then
    echo "no archive matches host ${host_os}/${host_arch}" >&2
    exit 1
fi

for required in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
    case "$seen_targets" in
        *"|$required|"*) ;;
        *) echo "missing archive target: $required" >&2; exit 1 ;;
    esac
done
