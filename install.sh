#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"

relay_host="${RELAY_HOST:-${1:-}}"
target_alias="${TARGET_ALIAS:-${2:-}}"
target_host="${TARGET_HOST:-${3:-}}"
local_bin="${LOCAL_BIN:-$HOME/.local/bin}"
config_dir="${CONFIG_DIR:-$HOME/.config/ssh-client-relay}"
remote_helper="${REMOTE_HELPER:-.local/bin/ssh-client-relay-helper}"
relay_control_path="${RELAY_CONTROL_PATH:-}"
relay_control_master="${RELAY_CONTROL_MASTER:-}"
extra_targets="${EXTRA_TARGETS:-}"
stdio_bridge="${SSH_STDIO_BRIDGE:-}"
stdio_client_key="${SSH_STDIO_CLIENT_PUBKEY:-}"
remote_tmp="${remote_helper}.new.$$.${RANDOM}"

valid_remote_path() {
    local path="$1" part LC_ALL=C
    local -a parts
    [[ -n "$path" && "$path" != /* && "$path" != */ && "$path" != *//* ]] ||
        return 1
    [[ "$path" =~ ^[A-Za-z0-9._/-]+$ ]] || return 1
    IFS=/ read -r -a parts <<<"$path"
    for part in "${parts[@]}"; do
        [[ "$part" != . && "$part" != .. ]] || return 1
    done
}

if [[ -z "$relay_host" || -z "$target_alias" || -z "$target_host" ]]; then
    printf 'Usage: %s RELAY_HOST TARGET_ALIAS TARGET_HOST\n' "$0" >&2
    printf 'The same values may be set as environment variables.\n' >&2
    exit 64
fi

if ! valid_remote_path "$remote_helper"; then
    printf 'REMOTE_HELPER must be a safe path relative to the relay home: %s\n' \
        "$remote_helper" >&2
    exit 64
fi

for entry in $extra_targets; do
    if [[ ! "$entry" =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.-]*=[a-zA-Z0-9_][a-zA-Z0-9_.-]*$ ]]; then
        printf 'EXTRA_TARGETS entries must be ALIAS=HOST: %s\n' "$entry" >&2
        exit 64
    fi
done
if [[ ! "$relay_control_master" =~ ^(no|auto)?$ ]]; then
    printf 'RELAY_CONTROL_MASTER must be no or auto.\n' >&2
    exit 64
fi

ssh_options=()
if [[ -n "$relay_control_path" ]]; then
    if [[ "$relay_control_path" != /* ]]; then
        printf 'RELAY_CONTROL_PATH must be an absolute path.\n' >&2
        exit 64
    fi
    ssh_options=(-o "ControlPath=$relay_control_path" -o ControlMaster=no
                 -o ProxyCommand=false -o BatchMode=yes)
fi
if [[ -n "$stdio_bridge" || -n "$stdio_client_key" ]]; then
    if [[ -z "$relay_control_path" || ! -f "$stdio_bridge" || ! -x "$stdio_bridge" || ! -f "$stdio_client_key" ]]; then
        printf 'SSH stdio installation requires RELAY_CONTROL_PATH, an executable SSH_STDIO_BRIDGE, and SSH_STDIO_CLIENT_PUBKEY.\n' >&2
        exit 64
    fi
    if ! ssh-keygen -lf "$stdio_client_key" >/dev/null; then
        printf 'SSH_STDIO_CLIENT_PUBKEY must contain a valid SSH public key.\n' >&2
        exit 64
    fi
    stdio_bridge="$(realpath -- "$stdio_bridge")"
    stdio_client_key="$(realpath -- "$stdio_client_key")"
fi

remote_dir="${remote_helper%/*}"
[[ "$remote_dir" != "$remote_helper" ]] || remote_dir=.

for command in ssh scp install; do
    command -v "$command" >/dev/null || {
        printf 'Missing required command: %s\n' "$command" >&2
        exit 69
    }
done

install -d -m 700 "$local_bin" "$config_dir"
install -m 700 "$script_dir/bin/ssh-client-relay" "$local_bin/ssh-client-relay"
install -m 700 "$script_dir/bin/ssh-client-relay-sshfs" \
    "$local_bin/ssh-client-relay-sshfs"

config_tmp="$config_dir/config.new.$$"
trap 'rm -f "$config_tmp"' EXIT
{
    printf 'RELAY_HOST=%q\n' "$relay_host"
    printf 'TARGET_ALIAS=%q\n' "$target_alias"
    printf 'TARGET_HOST=%q\n' "$target_host"
    printf 'REMOTE_HELPER=%q\n' "~/$remote_helper"
    if [[ -n "$relay_control_path" ]]; then
        printf 'RELAY_CONTROL_PATH=%q\n' "$relay_control_path"
    fi
    if [[ -n "$relay_control_master" ]]; then
        printf 'RELAY_CONTROL_MASTER=%q\n' "$relay_control_master"
    fi
    if [[ -n "$extra_targets" ]]; then
        printf 'EXTRA_TARGETS=%q\n' "$extra_targets"
    fi
} >"$config_tmp"
chmod 600 "$config_tmp"

ssh "${ssh_options[@]}" -x -T "$relay_host" \
    "mkdir -p ~/$remote_dir && chmod 700 ~/$remote_dir"
scp "${ssh_options[@]}" -q "$script_dir/libexec/ssh-client-relay-helper" "$relay_host:$remote_tmp"
ssh "${ssh_options[@]}" -x -T "$relay_host" \
    "chmod 700 ~/$remote_tmp && mv -f ~/$remote_tmp ~/$remote_helper"

if [[ -n "$stdio_bridge" ]]; then
    scp "${ssh_options[@]}" -q "$stdio_bridge" "$relay_host:$remote_tmp-stdio"
    scp "${ssh_options[@]}" -q "$stdio_client_key" "$relay_host:$remote_tmp-stdio.authorized-key"
    ssh "${ssh_options[@]}" -x -T "$relay_host" \
        "bash -s -- '$remote_helper-stdio' '$remote_tmp-stdio'" <<'REMOTE'
set -euo pipefail
umask 077
bridge="$HOME/$1"
staged="$HOME/$2"
trap 'rm -f -- "$staged" "$staged.authorized-key" "$staged.host-key" "$staged.host-key.pub"' EXIT
if [[ -e "$bridge.authorized-key" ]]; then
    # Keep an existing key file: it may list more clients.
    read -r type key _ <"$staged.authorized-key"
    if ! grep -qF -- "$type $key" "$bridge.authorized-key"; then
        printf 'The existing bridge does not accept this client key. Install stopped.\n' >&2
        printf 'To accept it too, add it as a line to %s.authorized-key\n' "$bridge" >&2
        exit 73
    fi
    cp -- "$bridge.authorized-key" "$staged.authorized-key"
fi
if [[ ! -e "$bridge.host-key" ]]; then
    ssh-keygen -q -t ed25519 -N '' -f "$staged.host-key"
    mv -- "$staged.host-key" "$bridge.host-key"
fi
chmod 600 "$bridge.host-key" "$staged.authorized-key"
chmod 700 "$staged"
ssh-keygen -lf "$bridge.host-key"
mv -f -- "$staged.authorized-key" "$bridge.authorized-key"
mv -f -- "$staged" "$bridge"
REMOTE
    printf 'Installed SSH stdio bridge: %s:~/%s-stdio\n' "$relay_host" "$remote_helper"
fi
mv -f "$config_tmp" "$config_dir/config"

printf 'Installed local wrapper: %s/ssh-client-relay\n' "$local_bin"
printf 'Installed SSHFS wrapper: %s/ssh-client-relay-sshfs\n' "$local_bin"
printf 'Installed remote helper: %s:~/%s\n' "$relay_host" "$remote_helper"
printf 'Dispatch route: %s -> %s -> %s\n' \
    "$target_alias" "$relay_host" "$target_host"
