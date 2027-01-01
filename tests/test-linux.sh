#!/usr/bin/env bash
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

fail() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

assert_file() {
    local expected="$1" file="$2"
    local actual
    actual="$(cat "$file")"
    [[ "$actual" == "$expected" ]] || fail "$file: expected [$expected], got [$actual]"
}

chmod +x "$repo/tests/fake-ssh.sh" "$repo/tests/fake-sshfs.sh"
mkdir -p "$work/home/.config/ssh-client-relay" "$work/fake-bin"
cat >"$work/home/.config/ssh-client-relay/config" <<EOF
SSH=$repo/tests/fake-ssh.sh
RELAY_HOST=relay.example
TARGET_ALIAS=compute
TARGET_HOST=compute.example.org
REMOTE_HELPER=\~/.local/bin/ssh-client-relay-helper
EOF

export HOME="$work/home"
export TEST_ARGS="$work/args"
export TEST_STDIN="$work/stdin"

assert_file 'ssh-client-relay 0.2.0' <("$repo/bin/ssh-client-relay" --version)

output="$(printf payload | "$repo/bin/ssh-client-relay" other 'arg with space')"
[[ "$output" == fake-ssh-output ]] || fail 'direct output was not relayed'
assert_file $'other\narg with space' "$TEST_ARGS"
assert_file payload "$TEST_STDIN"

printf payload | "$repo/bin/ssh-client-relay" -T -D 1080 compute 'printf hello' >/dev/null
assert_file $'-x\n-T\n-L\n1080:127.0.0.1:1080\nrelay.example\n~/.local/bin/ssh-client-relay-helper' "$TEST_ARGS"
perl -0 -e '
    use strict; use warnings;
    my $file = shift;
    open my $fh, "<", $file or die $!;
    local $/; my $data = <$fh>;
    my @expected = ("SSH_CLIENT_RELAY_ARGS_V1", "5", "-T", "-D", "1080",
                    "compute.example.org", "printf hello");
    for my $expected (@expected) {
        $data =~ s/^([^\0]*)\0// or die "missing framed field\n";
        die "expected [$expected], got [$1]\n" unless $1 eq $expected;
    }
    die "payload mismatch\n" unless $data eq "payload";
' "$TEST_STDIN"

printf x | "$repo/bin/ssh-client-relay" -D1081 compute true >/dev/null
grep -qx '1081:127.0.0.1:1081' "$TEST_ARGS" || fail 'attached -D was not bridged'

cp "$HOME/.config/ssh-client-relay/config" "$work/config.safe"
sed 's|^REMOTE_HELPER=.*|REMOTE_HELPER=~/../unsafe;command|' \
    "$work/config.safe" >"$HOME/.config/ssh-client-relay/config"
if "$repo/bin/ssh-client-relay" compute true >"$work/unsafe.out" 2>&1; then
    fail 'unsafe configured helper path was accepted'
fi
grep -q 'REMOTE_HELPER must be a safe path' "$work/unsafe.out" ||
    fail 'unsafe configured helper path did not produce a useful error'
mv "$work/config.safe" "$HOME/.config/ssh-client-relay/config"

if "$repo/bin/ssh-client-relay" --ssh-stdio compute >"$work/stdio.out" 2>&1; then
    fail 'SSH stdio started without a ControlPath'
fi
grep -q 'requires an absolute RELAY_CONTROL_PATH' "$work/stdio.out" ||
    fail 'missing control path was not diagnosed'

export RELAY_CONTROL_PATH="$work/outer.sock"
printf 'SSH-2.0-test\r\n' | "$repo/bin/ssh-client-relay" --ssh-stdio compute >/dev/null
assert_file $'-x\n-T\n-S\n'"$RELAY_CONTROL_PATH"$'\n-o\nControlMaster=no\n-o\nProxyCommand=false\n-o\nBatchMode=yes\n-o\nClearAllForwardings=yes\nrelay.example\n~/.local/bin/ssh-client-relay-helper-stdio compute.example.org' "$TEST_ARGS"
printf 'SSH-2.0-test\r\n' | cmp - "$TEST_STDIN" || fail 'SSH stdio bytes were altered'

if "$repo/bin/ssh-client-relay" --ssh-stdio other >"$work/stdio.out" 2>&1; then
    fail 'SSH stdio accepted an unconfigured target'
fi

# Several targets, and a config without them (above), use the same wrapper.
cp "$HOME/.config/ssh-client-relay/config" "$work/config.single"
cat >>"$HOME/.config/ssh-client-relay/config" <<'EOF'
EXTRA_TARGETS='storage=storage.internal gpu=gpu'
EOF

framed_args() {
    perl -0 -ne 'chomp; push @f, $_; END { print join("\n", @f[2 .. $f[1] + 1]) }' "$TEST_STDIN"
}

"$repo/bin/ssh-client-relay" storage ls compute gpu storage </dev/null >/dev/null
assert_file $'storage.internal\nls\ncompute\ngpu\nstorage.internal' <(framed_args)
"$repo/bin/ssh-client-relay" -T gpu true </dev/null >/dev/null
assert_file $'-T\ngpu\ntrue' <(framed_args)
"$repo/bin/ssh-client-relay" compute true </dev/null >/dev/null
assert_file $'compute.example.org\ntrue' <(framed_args)
"$repo/bin/ssh-client-relay" other true </dev/null >/dev/null
assert_file $'other\ntrue' "$TEST_ARGS"

"$repo/bin/ssh-client-relay" --ssh-stdio --allow shell,tcp storage </dev/null >/dev/null
[[ "$(tail -n 1 "$TEST_ARGS")" == '~/.local/bin/ssh-client-relay-helper-stdio --allow shell,tcp storage.internal' ]] ||
    fail 'SSH stdio did not select the extra target with its features'
if "$repo/bin/ssh-client-relay" --ssh-stdio --allow 'shell;command' storage \
    </dev/null >"$work/stdio.out" 2>&1; then
    fail 'SSH stdio accepted an unsafe feature list'
fi
RELAY_CONTROL_MASTER=auto "$repo/bin/ssh-client-relay" --ssh-stdio gpu </dev/null >/dev/null
grep -qx ControlMaster=auto "$TEST_ARGS" || fail 'outer master was not opened on demand'
if grep -qx ProxyCommand=false "$TEST_ARGS"; then
    fail 'on-demand outer master has no route'
fi

echo "EXTRA_TARGETS='storage=-oProxyCommand=x'" >>"$HOME/.config/ssh-client-relay/config"
if "$repo/bin/ssh-client-relay" storage true </dev/null >"$work/targets.out" 2>&1; then
    fail 'unsafe extra target was accepted'
fi
grep -q 'EXTRA_TARGETS entries must be ALIAS=HOST' "$work/targets.out" ||
    fail 'unsafe extra target did not produce a useful error'
mv "$work/config.single" "$HOME/.config/ssh-client-relay/config"

if REMOTE_HELPER='../unsafe;command' \
    "$repo/install.sh" relay.example compute compute.example.org \
    >"$work/unsafe-install.out" 2>&1; then
    fail 'unsafe installer helper path was accepted'
fi
grep -q 'REMOTE_HELPER must be a safe path' "$work/unsafe-install.out" ||
    fail 'unsafe installer helper path did not produce a useful error'

if SSH_STDIO_BRIDGE="$repo/bin/ssh-client-relay" \
    "$repo/install.sh" relay.example compute compute.example.org \
    >"$work/incomplete-stdio.out" 2>&1; then
    fail 'installer accepted missing SSH stdio public key'
fi
grep -q 'installation requires RELAY_CONTROL_PATH' "$work/incomplete-stdio.out" ||
    fail 'installer did not diagnose incomplete SSH stdio configuration'

ln -s "$repo/tests/fake-ssh.sh" "$work/fake-bin/ssh"
ln -s "$repo/tests/fake-ssh.sh" "$work/fake-bin/scp"
ssh-keygen -q -t ed25519 -N '' -f "$work/client"
PATH="$work/fake-bin:$PATH" CONFIG_DIR="$work/stdio-config" \
    EXTRA_TARGETS='storage=storage.internal' RELAY_CONTROL_MASTER=auto \
    SSH_STDIO_BRIDGE="$repo/bin/ssh-client-relay" SSH_STDIO_CLIENT_PUBKEY="$work/client.pub" \
    "$repo/install.sh" relay.example compute compute.example.org </dev/null >"$work/stdio-install.out"
grep -Fx "RELAY_CONTROL_PATH=$RELAY_CONTROL_PATH" "$work/stdio-config/config" >/dev/null ||
    fail 'installer did not persist the outer control path'
(
    unset RELAY_CONTROL_PATH RELAY_CONTROL_MASTER EXTRA_TARGETS
    source "$work/stdio-config/config"
    [[ "$EXTRA_TARGETS $RELAY_CONTROL_MASTER" == 'storage=storage.internal auto' ]]
) || fail 'installer did not persist the extra targets'
grep -Fx "ControlPath=$RELAY_CONTROL_PATH" "$TEST_ARGS" >/dev/null ||
    fail 'installer did not use the existing outer control path'
grep -Fx 'ProxyCommand=false' "$TEST_ARGS" >/dev/null ||
    fail 'installer did not disable fresh SSH logins'
grep -q 'Installed SSH stdio bridge' "$work/stdio-install.out" ||
    fail 'installer did not run the optional SSH stdio deployment'

printf 'SSH_CLIENT_RELAY_ARGS_V1\0' >"$work/helper-input"
printf '1\0-V\0' >>"$work/helper-input"
"$repo/libexec/ssh-client-relay-helper" <"$work/helper-input" 2>&1 |
    grep -q OpenSSH || fail 'helper did not execute framed ssh -V'
printf '\xEF\xBB\xBFSSH_CLIENT_RELAY_ARGS_V1\0' >"$work/helper-input"
printf '1\0-V\0' >>"$work/helper-input"
"$repo/libexec/ssh-client-relay-helper" <"$work/helper-input" 2>&1 |
    grep -q OpenSSH || fail 'helper did not accept UTF-8 BOM'

ln -s "$repo/tests/fake-sshfs.sh" "$work/fake-bin/sshfs"
PATH="$work/fake-bin:$PATH" SSH_CLIENT_RELAY_BIN="$repo/bin/ssh-client-relay" \
    "$repo/bin/ssh-client-relay-sshfs" -f compute:/data "$work/mount"
assert_file $'-o\nssh_command='"$repo"$'/bin/ssh-client-relay\n-f\ncompute:/data\n'"$work/mount" "$TEST_ARGS"

printf 'Linux tests passed\n'
