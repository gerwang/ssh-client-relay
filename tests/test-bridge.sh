#!/usr/bin/env bash
# End-to-end test of the SSH-over-stdio bridge with real OpenSSH programs.
# A private sshd on the loopback address plays the target. No other host is
# contacted. Usage: tests/test-bridge.sh BRIDGE_BINARY
set -euo pipefail

bridge_binary="$(realpath -- "${1:?Usage: tests/test-bridge.sh BRIDGE_BINARY}")"

free_port() {
    python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'
}

if [[ -z "${BRIDGE_TEST_WORK:-}" ]]; then
    # Outer part: the target. It stays outside the sandbox because sshd cannot
    # set up terminals in a user namespace.
    work="$(mktemp -d)"
    cleanup() {
        [[ ! -s "$work/sshd.pid" ]] || kill "$(cat "$work/sshd.pid")" 2>/dev/null || true
        rm -rf "$work"
    }
    trap cleanup EXIT
    for key in target login client bridge.host-key; do
        ssh-keygen -q -t ed25519 -N '' -f "$work/$key"
    done
    target_port="$(free_port)"
    cat >"$work/sshd.conf" <<EOF
ListenAddress 127.0.0.1
Port $target_port
HostKey $work/target
AuthorizedKeysFile $work/login.pub
PidFile $work/sshd.pid
StrictModes no
UsePAM no
MaxSessions 50
Subsystem sftp internal-sftp
SetEnv ZDOTDIR=/nonexistent
EOF
    sshd="$(command -v sshd || echo /usr/sbin/sshd)"
    "$sshd" -f "$work/sshd.conf" -E "$work/sshd.log"

    # ssh always reads ~/.ssh of the real account, so give the test its own.
    # Hide the system configuration too: the result must not depend on the
    # machine.
    sandbox=()
    if [[ -z "${BRIDGE_TEST_NO_SANDBOX:-}" ]]; then
        command -v bwrap >/dev/null || {
            printf 'bwrap is required (or set BRIDGE_TEST_NO_SANDBOX=1 on a disposable machine)\n' >&2
            exit 69
        }
        sandbox=(bwrap --dev-bind / / --tmpfs "$HOME/.ssh" --tmpfs /etc/ssh --die-with-parent)
    fi
    BRIDGE_TEST_WORK="$work" BRIDGE_TEST_PORT="$target_port" \
        "${sandbox[@]}" "$BASH" "$0" "$bridge_binary"
    exit
fi

# Inner part: the relay with its login, and the client.
work="$BRIDGE_TEST_WORK"
target_port="$BRIDGE_TEST_PORT"
client=(-F "$work/client.conf")
[[ ! -e "$HOME/.ssh/config" ]] || {
    printf 'Refusing to replace an existing %s\n' "$HOME/.ssh/config" >&2
    exit 73
}
cleanup() {
    ssh "${client[@]}" -O exit via 2>/dev/null || true
    ssh "${client[@]}" -O exit plain 2>/dev/null || true
    ssh -O exit target 2>/dev/null || true
    kill $(jobs -p) 2>/dev/null || true
}
trap cleanup EXIT

mkdir -p -m 700 "$HOME/.ssh"
cat >"$HOME/.ssh/config" <<EOF
Host target
    ControlPath $work/login.sock
Host expired
    ControlPath $work/expired.sock
Host *
    HostName 127.0.0.1
    Port $target_port
    IdentityFile $work/login
    IdentitiesOnly yes
    UserKnownHostsFile $work/known_hosts
    StrictHostKeyChecking accept-new
EOF
for ((i = 0; i < 50; i++)); do
    ssh -q -MNf -o ControlPersist=yes target 2>/dev/null && break
    sleep 0.1
done
login_before="$(ssh -O check target 2>&1)" || {
    printf 'The test login did not start: %s\n' "$login_before" >&2
    cat "$work/sshd.log" >&2
    exit 1
}

# Bridge and its client.
cp "$bridge_binary" "$work/bridge"
cp "$work/client.pub" "$work/bridge.authorized-key"
cat >"$work/client.conf" <<EOF
Host via
    ProxyCommand $work/bridge --allow shell,tcp target
Host plain
    ProxyCommand $work/bridge target
Host expired
    ProxyCommand $work/bridge --allow shell,tcp expired
Host *
    HostKeyAlias bridge
    IdentityFile $work/client
    IdentitiesOnly yes
    UserKnownHostsFile $work/known_hosts_bridge
    StrictHostKeyChecking accept-new
    BatchMode yes
    ControlMaster auto
    ControlPath $work/client-%n.sock
    ControlPersist yes
EOF
ssh "${client[@]}" via true
head -c 50000000 /dev/urandom >"$work/data"

check_exit_status() {
    local status=0
    ssh "${client[@]}" via 'echo out; echo err >&2; exit 7' >"$work/o" 2>"$work/e" || status=$?
    [[ "$status $(cat "$work/o") $(cat "$work/e")" == '7 out err' ]]
}

check_streams() {
    ssh "${client[@]}" via cat <"$work/data" | cmp - "$work/data"
}

check_signal_status() {
    local status=0
    ssh "${client[@]}" via 'kill -TERM $$' 2>/dev/null || status=$?
    [[ "$status" == 255 ]]
}

# A terminal session: size, resize, Ctrl-C and the exit status of the shell.
check_terminal() {
    python3 - ssh "${client[@]}" -tt via 'sh -c "trap \"stty size\" WINCH; trap \"exit 9\" INT; stty size; while :; do sleep 0.1; done"' <<'PY'
import fcntl, os, pty, struct, sys, termios
def resize(rows, cols):
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
def expect(text):
    seen = b""
    while text not in seen:
        seen += os.read(fd, 1024)
start_r, start_w = os.pipe()
pid, fd = pty.fork()
if pid == 0:
    os.read(start_r, 1)
    os.execvp(sys.argv[1], sys.argv[1:])
resize(31, 97)
os.write(start_w, b"x")
expect(b"31 97")
resize(42, 120)
expect(b"42 120")
os.write(fd, b"\x03")
try:
    while os.read(fd, 1024):
        pass
except OSError:
    pass
sys.exit(os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]) != 9)
PY
}

check_login_shell() {
    local status=0
    printf 'tty && exit 5\n' | ssh "${client[@]}" -tt via >"$work/shell" 2>&1 || status=$?
    [[ "$status" == 5 ]] && grep -q /dev/ "$work/shell"
}

check_scp() {
    scp -q "${client[@]}" "$work/data" "via:$work/scp.up"
    scp -q "${client[@]}" "via:$work/scp.up" "$work/scp.down"
    cmp "$work/scp.down" "$work/data"
}

check_sftp() {
    printf 'put %s %s\nget %s %s\n' "$work/data" "$work/sftp.up" "$work/sftp.up" "$work/sftp.down" |
        sftp -q "${client[@]}" -b - via >/dev/null
    cmp "$work/sftp.down" "$work/data"
}

check_rsync() {
    command -v rsync >/dev/null || { echo 'rsync is not installed' >&2; return 1; }
    rsync -e "ssh ${client[*]}" "$work/data" "via:$work/rsync.up"
    cmp "$work/rsync.up" "$work/data"
}

check_forwarding() {
    local web local_port socks_port
    web="$(free_port)"; local_port="$(free_port)"; socks_port="$(free_port)"
    mkdir "$work/web"
    ln "$work/data" "$work/web/data"
    python3 -m http.server -d "$work/web" -b 127.0.0.1 "$web" >/dev/null 2>&1 &
    local server=$!
    ssh "${client[@]}" -O forward -L "$local_port:127.0.0.1:$web" via
    ssh "${client[@]}" -O forward -D "$socks_port" via
    local get=(curl -sS --fail --retry 20 --retry-delay 0 --retry-all-errors)
    "${get[@]}" "http://127.0.0.1:$local_port/data" -o "$work/L"
    "${get[@]}" --socks5-hostname "127.0.0.1:$socks_port" "http://127.0.0.1:$web/data" -o "$work/D"
    kill "$server"
    cmp "$work/L" "$work/data" && cmp "$work/D" "$work/data"
}

check_remote_forwarding_refused() {
    ! ssh "${client[@]}" -O forward -R "$(free_port):127.0.0.1:1" via 2>/dev/null
}

check_parallel_sessions() {
    local i pids=()
    for i in {1..20}; do
        ssh "${client[@]}" via "sleep 0.5; exit $i" &
        pids+=($!)
    done
    for i in {1..20}; do
        local status=0
        wait "${pids[i - 1]}" || status=$?
        [[ "$status" == "$i" ]] || return 1
    done
}

check_default_policy() {
    ssh "${client[@]}" plain true
    if printf 'exit\n' | ssh "${client[@]}" -T plain; then return 1; fi
    if ssh "${client[@]}" -W 127.0.0.1:"$target_port" plain </dev/null; then return 1; fi
}

# OpenSSH's proxy multiplexing would end the login after these.
check_refused_channels() {
    if ssh "${client[@]}" -W 127.0.0.1:1 via </dev/null; then return 1; fi
    ssh "${client[@]}" -O forward -L "$work/near.sock:$work/missing.sock" via
    if curl -s -m 5 --unix-socket "$work/near.sock" http://localhost/; then return 1; fi
}

check_unix_socket() {
    python3 - "$work/far.sock" <<'PY' &
import socket, sys
server = socket.socket(socket.AF_UNIX)
server.bind(sys.argv[1])
server.listen()
conn, _ = server.accept()
data = b""
while part := conn.recv(65536):
    data += part
conn.sendall(data[::-1])
PY
    while [[ ! -S "$work/far.sock" ]]; do sleep 0.05; done
    ssh "${client[@]}" -O forward -L "$work/unix.sock:$work/far.sock" via
    [[ "$(printf abc | socat -t 5 - "UNIX-CONNECT:$work/unix.sock")" == cba ]]
}

# A client killed in the middle of a session or transfer.
check_killed_client() {
    ssh "${client[@]}" via 'cat >/dev/null' </dev/zero &
    local pid=$!
    sleep 0.3
    kill -KILL "$pid"
    wait "$pid" 2>/dev/null || true
    ssh "${client[@]}" via true
}

check_expired_login() {
    local status=0
    ssh "${client[@]}" expired true >"$work/expired" 2>&1 </dev/null || status=$?
    [[ "$status" == 255 ]] && grep -q 'no live login to expired on the relay' "$work/expired"
}

# The checks are independent, so run them at the same time.
checks=($(compgen -A function check_))
pids=()
for check in "${checks[@]}"; do
    (set -euo pipefail; "$check") >"$work/$check.log" 2>&1 &
    pids+=($!)
done
failed=0
for i in "${!checks[@]}"; do
    if wait "${pids[i]}"; then
        printf 'ok    %s\n' "${checks[i]}"
    else
        printf 'FAIL  %s\n' "${checks[i]}"
        sed 's/^/      /' "$work/${checks[i]}.log"
        failed=1
    fi
done

# Closing the clients must leave the shared login alone, and nothing above may
# have logged in to the target a second time.
ssh "${client[@]}" -O exit via 2>/dev/null
ssh "${client[@]}" -O exit plain 2>/dev/null
sleep 0.3
if [[ "$(ssh -O check target 2>&1)" == "$login_before" ]] && ssh target true &&
    [[ "$(grep -c 'Accepted publickey' "$work/sshd.log")" == 1 ]]; then
    printf 'ok    shared login survives\n'
else
    printf 'FAIL  shared login survives\n'
    ssh -O check target || true
    failed=1
fi
exit "$failed"
