$ErrorActionPreference = 'Stop'
$dir = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid()))).FullName
$env:AGENTSVIEW_INSTALL_DIR = $dir
$env:AGENTSVIEW_NO_MODIFY_PATH = '1'
$env:AGENTSVIEW_SKIP_CHECKSUM = '1'
$installer = Join-Path $PSScriptRoot 'install.ps1'
$dest = Join-Path $dir 'agentsview.exe'

function Invoke-WebRequest($Uri, $Method, $OutFile) {
    if ($Method -eq 'Head') {
        return @{ BaseResponse = @{ ResponseUri = [uri]'https://github.com/kenn-io/agentsview/releases/tag/v1.0.0' } }
    }
    Compress-Archive -Path "$dir/release/agentsview.exe" -DestinationPath $OutFile
}

function Test-Rollback {
    # Lose the staged file just before replacement.
    function Copy-Item($LiteralPath, $Destination) {}
    try {
        & $installer
        throw 'Expected the move of the missing source to fail'
    } catch {
        if ($_ -notlike '*Could not replace*') { throw }
        if ([IO.File]::ReadAllText($dest) -ne 'original') { throw 'Original binary was not restored' }
        if (Get-ChildItem -LiteralPath $dir -Force -Filter '*.old') { throw 'Rollback left a backup' }
    }
}

try {
    New-Item -ItemType Directory "$dir/release" | Out-Null
    [IO.File]::WriteAllText("$dir/release/agentsview.exe", 'update')
    [IO.File]::WriteAllText($dest, 'original')
    Test-Rollback
    if ($env:OS -eq 'Windows_NT') {
        Copy-Item "$env:SystemRoot\System32\ping.exe" $dest -Force
        $old = Start-Process -FilePath $dest -ArgumentList '-t 127.0.0.1' -WindowStyle Hidden -PassThru
        try {
            $output = & $installer 6>&1
            if ($old.HasExited) { throw 'Old program stopped during upgrade' }
            if ("$output" -notmatch 'daemon restart') { throw 'Expected a restart request' }
            if ([IO.File]::ReadAllText($dest) -ne 'update') { throw 'Wrong binary installed' }
            if (@(Get-ChildItem $dir -Force -Filter '*.old').Count -ne 1) { throw 'Expected one running binary backup' }
        } finally {
            if (!$old.HasExited) { $old.Kill() }
            $old.WaitForExit()
            $old.Dispose()
        }
    }
    & $installer
    if ([IO.File]::ReadAllText($dest) -ne 'update') { throw 'Wrong binary installed' }
    if (Get-ChildItem $dir -Force -Filter '*.old') { throw 'Next upgrade left backups' }
} finally {
    Remove-Item -LiteralPath $dir -Recurse -Force
}
