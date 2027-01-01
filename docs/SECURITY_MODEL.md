# Security Model

## Trust Boundaries

`ssh-client-relay` delegates the final SSH client to a Linux relay:

```text
client -> outer SSH -> trusted relay -> inner SSH -> target
```

The relay is fully trusted. It owns the inner SSH process, target connection,
ControlMaster socket, SSH configuration, and any target credentials available
to that process. It can observe or modify terminal data, file transfers,
forwarded traffic, and commands.

This project does not provide end-to-end confidentiality from the relay. The
outer and inner SSH connections are separate encryption boundaries.

## Authentication

The client authenticates independently to the relay. The relay then
authenticates to the target or reuses a relay-owned ControlMaster. A reusable
target session does not remove the need to secure client-to-relay access.

Recommended controls:

- Use public-key authentication for the relay.
- Disable password login on the relay when practical.
- Restrict relay account access to intended users and devices.
- Protect the relay user's SSH configuration, keys, and ControlMaster sockets.
- Keep the relay patched and monitor its login history.
- Do not share one relay Unix account among mutually untrusted users.

## Helper Protocol

The client sends a version marker, argument count, and NUL-delimited SSH
arguments to a fixed helper over the authenticated outer SSH connection. The
helper reconstructs an argument array and executes `/usr/bin/ssh` without
evaluating the arguments as shell source.

The helper is not a privilege boundary. Anyone who can log into the relay
account can invoke SSH directly with that account's permissions.

The protocol limits requests to 4096 arguments and rejects malformed frames.
The helper accepts an optional UTF-8 byte-order mark emitted by some Windows
.NET Framework stream implementations.

## Configuration

The Linux configuration file is sourced as Bash code. The installer creates it
with mode `0600`; write access to that file is equivalent to code execution as
the client user. Do not use configuration files from untrusted sources.

The Windows configuration is parsed as `KEY=value` records and does not execute
code. Protect it from modification by other users.

`REMOTE_HELPER` ultimately becomes the fixed remote command of the outer SSH
connection. Both clients validate it at runtime, and both installers accept
only a path beneath the relay home containing ASCII letters, digits, `.`, `_`,
`-`, and `/`, with no empty, `.` or `..` components. This prevents an edited
configuration or installer argument from turning the helper path into an
additional remote shell command.

## SSHFS

Relayed SSHFS gives the relay the same visibility and authority as the target
SSH client. Filesystem permissions, caching, reconnect behavior, and partial
writes retain normal SSHFS limitations. Do not treat reconnect as transactional
write recovery.

Avoid using SSHFS for concurrently written databases, virtual-machine disks,
container storage, or other lock-sensitive state.

## Forwarding

Dynamic forwarding requested with `-D` is created by the inner SSH client on
the relay and bridged back to the client with an outer `-L` forward. The relay
can observe the destination metadata and plaintext available to the SOCKS
client before any application-layer encryption.

Review the relay and target `AllowTcpForwarding`, `PermitOpen`, and firewall
policies before relying on forwarded ports.

## SSH-over-stdio

The optional bridge terminates the application's SSH session on the relay.
It checks a dedicated client public key and presents a separate host key.
Pin that identity under a distinct host label from the actual target. The
outer SSH connection still authenticates to the relay.

The bridge runs as the relay user for one outer session using stdio. It reaches
the target only through the ControlMaster socket: sessions run as `ssh`
processes on the relay, and socket connections use the ControlMaster's
stdio-forward request. Every `ssh` process is started so that it fails instead
of logging in again. A missing target master therefore fails the connection and
cannot cause an authentication prompt.

| Request from the client | Default | With `--allow` |
|---|---|---|
| Command, SFTP, connection to a Unix socket | yes | yes |
| Terminal, interactive shell, environment | no | `shell` |
| TCP connection from the target (`-L`, `-D`, `-W`) | no | `tcp` |
| Remote forwarding (`-R`) and other global requests | no | no |
| X11 and agent forwarding, other subsystems | no | no |

`--allow` is opt-in so that an upgrade does not widen existing installations,
and so that each application gets only what it needs. It is not a boundary
against the client: a command already has the target account's full permissions,
and a client with an unrestricted relay account can choose the options itself.
To enforce a target and its options, set the complete bridge command as a forced
command for that client's key in the relay's `authorized_keys`.

Any key listed in the bridge's `.authorized-key` file is accepted for every
target. Key options are refused because the bridge would not enforce them.

### Effect on the shared login

The bridge does not use the ControlMaster's proxy mode (`ssh -O proxy`).
Versions 0.2.0 and 0.3.0 did. In that mode, OpenSSH releases up to at least 10.6 keep a
channel whose opening the target refused, and abort the whole ControlMaster when
the proxy client disconnects. A missing Unix socket or a reached `MaxSessions`
limit was enough to end the shared login.

## Secrets

The project does not require target passwords in its repository or generated
configuration. Never commit passwords, private keys, MFA seeds, ControlMaster
sockets, captured protocol streams, or production host details.

GitHub Actions tests use local fake transports and require no SSH credentials.
