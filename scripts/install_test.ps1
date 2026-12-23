$ErrorActionPreference = 'Stop'
$binaryName = 'agentsview.exe'

# Load only the replacement function. Running the script would install a release.
$errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile(
    (Join-Path $PSScriptRoot 'install.ps1'), [ref]$null, [ref]$errors)
if ($errors) { throw $errors[0] }
$definition = $ast.Find({
    param($node)
    $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and
        $node.Name -eq 'Install-AgentsviewBinary'
}, $false)
. ([scriptblock]::Create($definition.Extent.Text))

function Test-Rollback {
    $dir = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid()))).FullName
    try {
        $dest = Join-Path $dir $binaryName
        [IO.File]::WriteAllText($dest, 'original')
        try {
            Install-AgentsviewBinary (Join-Path $dir 'missing.exe') $dir
            throw 'Expected the move of the missing source to fail'
        } catch [IO.FileNotFoundException] {
            if ([IO.File]::ReadAllText($dest) -ne 'original') { throw 'Original binary was not restored' }
            if (Get-ChildItem -LiteralPath $dir -Force -Filter '*.old') { throw 'Rollback left a backup' }
        }
    } finally {
        Remove-Item -LiteralPath $dir -Recurse -Force
    }
}

function Test-RunningUpgrade {
    $dir = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid()))).FullName
    try {
        $dest = Join-Path $dir $binaryName
        $source = Join-Path $dir 'update.exe'
        Copy-Item "$env:SystemRoot\System32\ping.exe" $dest
        [IO.File]::WriteAllText($source, 'update')
        $old = Start-Process -FilePath $dest -ArgumentList '-t 127.0.0.1' -WindowStyle Hidden -PassThru
        try {
            $restart = Install-AgentsviewBinary $source $dir
            if ($old.HasExited) { throw 'Old program stopped during upgrade' }
            if ($restart -isnot [bool] -or !$restart) { throw 'Expected a restart request' }
            if ([IO.File]::ReadAllText($dest) -ne 'update') { throw 'Wrong binary installed' }
            $backups = @(Get-ChildItem -LiteralPath $dir -Force -Filter '*.old')
            if ($backups.Count -ne 1) { throw 'Expected one running binary backup' }
        } finally {
            if (!$old.HasExited) { $old.Kill() }
            $old.WaitForExit()
            $old.Dispose()
        }

        [IO.File]::WriteAllText($source, 'next')
        $restart = Install-AgentsviewBinary $source $dir
        if ($restart -isnot [bool] -or $restart) { throw 'Unexpected restart request after exit' }
        if (Get-ChildItem -LiteralPath $dir -Force -Filter '*.old') { throw 'Next upgrade left backups' }
    } finally {
        Remove-Item -LiteralPath $dir -Recurse -Force
    }
}

Test-Rollback
Test-RunningUpgrade
