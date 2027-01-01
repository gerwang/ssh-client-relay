$ErrorActionPreference = "Stop"
$Repo = Split-Path -Parent $PSScriptRoot
$Work = Join-Path ([IO.Path]::GetTempPath()) ("ssh-client-relay-test-" + [Guid]::NewGuid())
New-Item -ItemType Directory -Path $Work | Out-Null

try {
    $Relay = Join-Path $Work "ssh-client-relay.exe"
    $FakeSsh = Join-Path $Work "fake-ssh.exe"
    Add-Type -Path (Join-Path $Repo "windows\SshClientRelay.cs") `
        -OutputAssembly $Relay -OutputType ConsoleApplication
    Add-Type -Path (Join-Path $Repo "tests\FakeSsh.cs") `
        -OutputAssembly $FakeSsh -OutputType ConsoleApplication

    $Config = Join-Path $Work "config.windows"
    @"
RELAY_HOST=relay.example
TARGET_ALIAS=compute
TARGET_HOST=compute.example.org
REMOTE_HELPER=~/.local/bin/ssh-client-relay-helper
SSH=$FakeSsh
"@ | Set-Content -LiteralPath $Config -Encoding ASCII
    $env:SSH_CLIENT_RELAY_CONFIG = $Config
    $env:TEST_ARGS = Join-Path $Work "args.bin"
    $env:TEST_STDIN = Join-Path $Work "stdin.bin"

    $Version = & $Relay --version
    if ($Version -ne "ssh-client-relay 0.4.0") { throw "version mismatch: $Version" }

    $Direct = "payload" | & $Relay other "arg with space"
    if ($Direct -ne "fake-ssh-output") { throw "direct output mismatch" }
    $Args = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_ARGS)).TrimEnd("`0").Split("`0")
    if (($Args -join "|") -ne "other|arg with space") { throw "direct argv mismatch" }

    $Stdio = "payload" | & $Relay --ssh-stdio compute
    if ($Stdio -ne "fake-ssh-output") { throw "stdio output mismatch" }
    $Args = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_ARGS)).TrimEnd("`0").Split("`0")
    $ExpectedStdio = "-x|-T|-o|BatchMode=yes|-o|StrictHostKeyChecking=yes|-o|ConnectTimeout=15|-o|ClearAllForwardings=yes|--|relay.example|~/.local/bin/ssh-client-relay-helper-stdio compute.example.org"
    if (($Args -join "|") -ne $ExpectedStdio) { throw "stdio argv mismatch" }
    $Stdin = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_STDIN))
    if ($Stdin.TrimEnd("`r", "`n") -ne "payload") { throw "stdio payload mismatch" }

    Add-Content -LiteralPath $Config -Encoding ASCII "STDIO_RELAY_HOST=stdio-relay.example"
    "payload" | & $Relay --ssh-stdio compute | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "stdio relay alias failed" }
    $Args = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_ARGS)).TrimEnd("`0").Split("`0")
    if (($Args -join "|") -ne $ExpectedStdio.Replace("|relay.example|", "|stdio-relay.example|")) {
        throw "stdio relay alias was not used"
    }

    $RelayOutput = "payload" | & $Relay -T -D 1080 compute "printf hello"
    if ($RelayOutput -ne "fake-ssh-output") { throw "relay output mismatch" }
    $Args = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_ARGS)).TrimEnd("`0").Split("`0")
    $ExpectedOuter = "-x|-T|-L|1080:127.0.0.1:1080|relay.example|~/.local/bin/ssh-client-relay-helper"
    if (($Args -join "|") -ne $ExpectedOuter) { throw "outer argv mismatch: $($Args -join '|')" }

    [byte[]]$Data = [IO.File]::ReadAllBytes($env:TEST_STDIN)
    $Offset = 0
    if ($Data.Length -ge 3 -and $Data[0] -eq 0xEF -and $Data[1] -eq 0xBB -and $Data[2] -eq 0xBF) { $Offset = 3 }
    $Fields = New-Object Collections.Generic.List[string]
    for ($i = 0; $i -lt 7; $i++) {
        $End = [Array]::IndexOf($Data, [byte]0, $Offset)
        if ($End -lt 0) { throw "missing framed field $i" }
        $Fields.Add([Text.Encoding]::UTF8.GetString($Data, $Offset, $End - $Offset))
        $Offset = $End + 1
    }
    $ExpectedFields = @("SSH_CLIENT_RELAY_ARGS_V1", "5", "-T", "-D", "1080", "compute.example.org", "printf hello")
    if (($Fields -join "|") -ne ($ExpectedFields -join "|")) { throw "frame mismatch: $($Fields -join '|')" }
    $Payload = [Text.Encoding]::UTF8.GetString($Data, $Offset, $Data.Length - $Offset).TrimEnd("`r", "`n")
    if ($Payload -ne "payload") { throw "payload mismatch: $Payload" }

    "x" | & $Relay -D1081 compute true | Out-Null
    $Args = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_ARGS)).TrimEnd("`0").Split("`0")
    if ($Args -notcontains "1081:127.0.0.1:1081") { throw "attached -D was not bridged" }

    # Several targets. The config above, without them, must stay valid.
    Add-Content -LiteralPath $Config -Encoding ASCII `
        -Value "EXTRA_TARGETS=storage=storage.internal gpu=gpu"
    function Get-FramedArguments {
        $Fields = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_STDIN)).TrimStart([char]0xFEFF).Split("`0")
        return ($Fields[2..([int]$Fields[1] + 1)] -join "|")
    }
    "x" | & $Relay storage ls compute gpu storage | Out-Null
    $Framed = Get-FramedArguments
    if ($Framed -ne "storage.internal|ls|compute|gpu|storage.internal") { throw "extra target mismatch: $Framed" }
    "x" | & $Relay compute true | Out-Null
    $Framed = Get-FramedArguments
    if ($Framed -ne "compute.example.org|true") { throw "first target mismatch: $Framed" }

    "SSH-2.0-test" | & $Relay --ssh-stdio --allow "shell,tcp" storage | Out-Null
    $Args = [Text.Encoding]::UTF8.GetString([IO.File]::ReadAllBytes($env:TEST_ARGS)).TrimEnd("`0").Split("`0")
    if ($Args[-2] -ne "stdio-relay.example" -or
        $Args[-1] -ne "~/.local/bin/ssh-client-relay-helper-stdio --allow shell,tcp storage.internal") {
        throw "SSH stdio options mismatch: $($Args -join '|')"
    }
    # In a UTF-8 console, .NET would put a byte-order mark before the stream.
    # PowerShell's own pipe does the same, so the input comes from a file.
    $StreamFile = Join-Path $Work "stream.bin"
    [byte[]]$Sent = 0..255 * 400
    [IO.File]::WriteAllBytes($StreamFile, $Sent)
    $PreviousInputEncoding = [Console]::InputEncoding
    [Console]::InputEncoding = New-Object Text.UTF8Encoding($true)
    try { cmd.exe /c "`"`"$Relay`" --ssh-stdio compute < `"$StreamFile`"`"" | Out-Null }
    finally { [Console]::InputEncoding = $PreviousInputEncoding }
    [byte[]]$Data = [IO.File]::ReadAllBytes($env:TEST_STDIN)
    if ([Convert]::ToBase64String($Data) -ne [Convert]::ToBase64String($Sent)) {
        throw "SSH stdio stream was altered: $($Data.Length) bytes, $($Data[0..5] -join ' ')"
    }

    # Windows OpenSSH gives its ProxyCommand overlapped pipes, which behave
    # differently from the pipes and files above.
    $OpenSsh = Join-Path $env:SystemRoot "System32\OpenSSH\ssh.exe"
    if (Test-Path -LiteralPath $OpenSsh) {
        Remove-Item -LiteralPath $env:TEST_STDIN
        $env:TEST_BANNER = "SSH-2.0-OpenSSH_9.9"
        $ProxyCommand = "ProxyCommand=" + $Relay.Replace("\", "/") + " --ssh-stdio compute"
        $Client = Start-Process $OpenSsh -PassThru -WindowStyle Hidden -ArgumentList `
            "-T -F none -o BatchMode=yes -o `"$ProxyCommand`" user@test.invalid true"
        try {
            if (-not $Client.WaitForExit(10000)) {
                taskkill.exe /T /F /PID $Client.Id | Out-Null
                throw "SSH stdio stalled below Windows OpenSSH"
            }
        }
        finally { Remove-Item Env:TEST_BANNER }
        if (-not (Test-Path -LiteralPath $env:TEST_STDIN) -or
            [int][IO.File]::ReadAllText($env:TEST_STDIN) -lt 500) {
            throw "SSH stdio lost the key exchange of Windows OpenSSH"
        }
    }
    else { Write-Host "Windows OpenSSH not found: its ProxyCommand test was skipped" }

    $PreviousErrorActionPreference = $ErrorActionPreference
    $ErrorActionPreference = "SilentlyContinue"
    & $Relay --ssh-stdio other 2>$null | Out-Null
    $UnknownExit = $LASTEXITCODE
    & $Relay --ssh-stdio --allow "shell;command" compute 2>$null | Out-Null
    $UnsafeAllowExit = $LASTEXITCODE
    $ErrorActionPreference = $PreviousErrorActionPreference
    if ($UnknownExit -ne 64 -or $UnsafeAllowExit -ne 64) { throw "invalid SSH stdio request was accepted" }

    . (Join-Path $Repo "windows\InstallExecutable.ps1")
    $Installed = Join-Path $Work "installed.exe"
    $Staged = Join-Path $Work "staged.exe"
    [IO.File]::WriteAllText($Installed, "old")
    [IO.File]::WriteAllText($Staged, "new")
    $Lock = [IO.File]::Open($Installed, [IO.FileMode]::Open,
        [IO.FileAccess]::Read, [IO.FileShare]::Read)
    try {
        $FailedForLock = $false
        try {
            Install-RelayExecutable -StagedPath $Staged `
                -DestinationPath $Installed -WaitForExitSeconds 0
        }
        catch [IO.IOException] {
            $FailedForLock = $true
        }
        if (-not $FailedForLock) { throw "locked replacement unexpectedly succeeded" }
        if ([IO.File]::ReadAllText($Staged) -ne "new") { throw "staged file was not preserved" }
    }
    finally {
        $Lock.Dispose()
    }
    Install-RelayExecutable -StagedPath $Staged `
        -DestinationPath $Installed -WaitForExitSeconds 0
    if ([IO.File]::ReadAllText($Installed) -ne "new") { throw "atomic replacement failed" }

    @"
RELAY_HOST=relay.example
TARGET_ALIAS=compute
TARGET_HOST=compute.example.org
REMOTE_HELPER=~/../unsafe;command
SSH=$FakeSsh
"@ | Set-Content -LiteralPath $Config -Encoding ASCII
    $PreviousErrorActionPreference = $ErrorActionPreference
    $ErrorActionPreference = "SilentlyContinue"
    & $Relay compute true 2>$null | Out-Null
    $UnsafeClientExit = $LASTEXITCODE

    & powershell.exe -NoProfile -ExecutionPolicy Bypass `
        -File (Join-Path $Repo "install-windows.ps1") `
        relay.example compute compute.example.org `
        -RemoteHelper "../unsafe;command" 2>$null | Out-Null
    $UnsafeInstallerExit = $LASTEXITCODE
    $ErrorActionPreference = $PreviousErrorActionPreference
    if ($UnsafeClientExit -ne 70) { throw "unsafe configured helper path was accepted" }
    if ($UnsafeInstallerExit -eq 0) { throw "unsafe installer helper path was accepted" }
    $global:LASTEXITCODE = 0

    Write-Host "Windows tests passed"
}
finally {
    Remove-Item -LiteralPath $Work -Recurse -Force -ErrorAction SilentlyContinue
}
