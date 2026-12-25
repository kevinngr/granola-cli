# Installs the granola CLI on Windows from a GitHub release:
#
#   irm https://raw.githubusercontent.com/kevinngr/granola-cli/main/scripts/install.ps1 | iex
#
# It downloads the binary for this machine, checks it against the release's
# checksums, and puts it on your PATH.
#
#   $env:GRANOLA_VERSION   release tag to install, e.g. v0.1.0 (default: latest)
#   $env:GRANOLA_BIN_DIR   where to put the binary
#                          (default: %LOCALAPPDATA%\Programs\granola)
#   $env:GRANOLA_AUTO_SYNC on or off: answers the auto sync question, so it
#                          is not asked (see the end of this script)
$ErrorActionPreference = 'Stop'

if ($env:GRANOLA_AUTO_SYNC -and $env:GRANOLA_AUTO_SYNC -notin @('on', 'off')) {
    throw "GRANOLA_AUTO_SYNC is on or off, not `"$($env:GRANOLA_AUTO_SYNC)`"."
}

$repo = 'kevinngr/granola-cli'
$binDir = if ($env:GRANOLA_BIN_DIR) { $env:GRANOLA_BIN_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\granola' }
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$asset = "granola-windows-$arch.exe"
$files = @($asset, 'checksums.txt')

$tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("granola-" + [System.Guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    $base = if ($env:GRANOLA_VERSION) { "https://github.com/$repo/releases/download/$($env:GRANOLA_VERSION)" } else { "https://github.com/$repo/releases/latest/download" }
    $downloaded = $true
    try {
        # Windows PowerShell 5 does not offer TLS 1.2 unless asked.
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
        $ProgressPreference = 'SilentlyContinue'
        foreach ($file in $files) {
            Invoke-WebRequest -UseBasicParsing -Uri "$base/$file" -OutFile (Join-Path $tmp $file)
        }
    }
    catch {
        $downloaded = $false
    }
    # The GitHub CLI is the fallback: it also reaches a fork or mirror that is
    # not public, with the account it is signed in to.
    if (-not $downloaded -and (Get-Command gh -ErrorAction SilentlyContinue)) {
        $ghArgs = @('release', 'download')
        if ($env:GRANOLA_VERSION) { $ghArgs += $env:GRANOLA_VERSION }
        $ghArgs += @('--repo', $repo, '--pattern', $asset, '--pattern', 'checksums.txt', '--dir', $tmp, '--clobber')
        & gh @ghArgs
        $downloaded = ($LASTEXITCODE -eq 0)
    }
    if (-not $downloaded) {
        throw "Could not download $asset and checksums.txt. Check your connection, and that the release exists: https://github.com/$repo/releases"
    }

    # Verify the binary against the release checksums before installing it.
    $expected = $null
    foreach ($line in Get-Content (Join-Path $tmp 'checksums.txt')) {
        $parts = $line -split '\s+', 2
        if ($parts.Count -eq 2 -and $parts[1].TrimStart('*') -eq $asset) { $expected = $parts[0] }
    }
    if (-not $expected) { throw "checksums.txt has no entry for $asset." }
    $actual = (Get-FileHash -Algorithm SHA256 (Join-Path $tmp $asset)).Hash
    if ($actual -ne $expected) {
        throw "Checksum mismatch for ${asset}: the download is corrupt or was tampered with."
    }

    New-Item -ItemType Directory -Force -Path $binDir | Out-Null
    $target = Join-Path $binDir 'granola.exe'
    Move-Item -Force (Join-Path $tmp $asset) $target
    Write-Output "Installed $(& $target version) to $target"

    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    if (($userPath -split ';') -notcontains $binDir) {
        [Environment]::SetEnvironmentVariable('Path', "$userPath;$binDir", 'User')
        Write-Output "Added $binDir to your PATH. Open a new terminal to use it."
    }

    # granola setup stores the answer to one question: whether to turn on
    # auto sync, which makes granola meetings and granola search check Granola
    # for new meetings before they answer. It asks only a person at a
    # terminal, and only until they have answered once. GRANOLA_AUTO_SYNC
    # answers in the person's place. A release from before auto sync has no
    # setup command.
    if ((& $target commands) -match '"setup"') {
        & $target setup
        if ($LASTEXITCODE -ne 0) { throw 'granola setup failed.' }
    }
    elseif ($env:GRANOLA_AUTO_SYNC) {
        Write-Output 'This release has no auto sync, so GRANOLA_AUTO_SYNC was ignored.'
    }
    Write-Output 'Next: granola auth login'
}
finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
