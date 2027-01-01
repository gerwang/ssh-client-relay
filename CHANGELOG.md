# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and releases use
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

## 0.4.0 - 2027-01-01

### Added

- SSH-over-stdio: `--allow shell,tcp` for interactive shells and
  client-to-target TCP connections, so that a normal SSH alias can use the relay
- Several targets per installation on Linux and Windows with `EXTRA_TARGETS`
- `RELAY_CONTROL_MASTER=auto` to open the client-to-relay master on demand in
  SSH-over-stdio mode
- Several client keys for one bridge
- Windows: `--ssh-stdio` also accepts `--allow shell,tcp`
- End-to-end test of the bridge with real OpenSSH programs

### Changed

- The reason for a missing target login reaches the client even when OpenSSH
  hides the output of its `ProxyCommand`
- The installer keeps an existing bridge key file that already lists the client

### Fixed

- **The shared login could end when a bridge client disconnected.** This
  happened after the target had refused a channel, for example because a Unix
  socket did not exist or `MaxSessions` was reached. The bridge no longer uses
  the ControlMaster proxy mode, in which OpenSSH has this defect. Users of the
  0.2.0 and 0.3.0 bridges should upgrade them.
- Windows: `--ssh-stdio` stalled when Windows OpenSSH started it as its
  `ProxyCommand`. ssh now uses the client's own standard input and output.

## 0.3.0 - 2026-12-01

### Added

- Native Windows `--ssh-stdio` support for Obsidian Remote SSH in RPC mode,
  with an optional separate relay SSH alias.
- A native Windows client executable in the release assets, with a
  SHA-256 checksum.

## 0.2.0 - 2026-12-01

### Added

- Opt-in SSH-over-stdio mode for Linux clients, including Obsidian Remote SSH
  in RPC mode. It forwards exec, SFTP, and direct Unix socket channels through
  an existing relay-owned OpenSSH ControlMaster.
- Optional bridge installation and Linux amd64 and arm64 release binaries
  with SHA-256 checksums.

## 0.1.2 - 2026-08-26

### Added

- Transactional Windows upgrades with staged validation, lock waiting, atomic
  replacement, locking-process diagnostics, and preservation on timeout

## 0.1.1 - 2026-08-26

### Added

- VS Code troubleshooting for cross-platform Settings Sync, relay hop
  diagnosis, and remote server lock conflicts
- Regression coverage for unsafe configured and installer helper paths

### Changed

- Custom remote helper directories are created from the configured path
- VS Code examples use the current exec-server bootstrap

### Security

- Linux and Windows clients now reject helper paths that could be interpreted
  as additional remote shell syntax
- Linux and Windows installers reject absolute, traversal-style, or
  shell-active helper paths before making a connection
- GitHub Actions dependencies are pinned to an immutable release commit

## 0.1.0 - 2026-07-11

### Added

- Linux SSH runtime dispatcher with direct fallback for unrelated hosts
- Native Windows client built by the PowerShell installer
- NUL-delimited helper protocol that preserves argument boundaries
- Relay-owned ControlMaster reuse
- VS Code Remote SSH dynamic-forward bridging
- Linux SSHFS wrapper with nonblocking binary stream support
- Linux and Windows installation scripts
- Cross-platform fake-transport tests and GitHub Actions workflow
- Security model, security policy, known limitations, and benchmarks
- Apache License 2.0

### Fixed

- UTF-8 BOM handling for Windows .NET Framework redirected stdin
- Windows persistent-stream buffering and bulk-transfer stalls
- Client-local access to relay-side dynamic forwarding listeners
- SSHFS disconnects caused by nonblocking stdin
