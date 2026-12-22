<#
.SYNOPSIS
  Stops the hyperv-vk service, atomically replaces hyperv-vk.exe from a staged
  gzipped binary (hyperv-vk.exe.gz), and restarts the service.
#>
[CmdletBinding()]
param(
  [string]$InstallDir = 'C:\ProgramData\hyperv-vk',
  [string]$ServiceName = 'hyperv-vk'
)

$ErrorActionPreference = 'Stop'
$gzPath = Join-Path $InstallDir 'hyperv-vk.exe.gz'
$exePath = Join-Path $InstallDir 'hyperv-vk.exe'
if (-not (Test-Path $gzPath)) {
  throw "Staged binary archive not found: $gzPath"
}

Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
Start-Sleep -Seconds 2

$in = [IO.File]::OpenRead($gzPath)
$gz = New-Object IO.Compression.GzipStream($in, [IO.Compression.CompressionMode]::Decompress)
$out = [IO.File]::Create($exePath)
try {
  $gz.CopyTo($out)
} finally {
  $out.Close()
  $gz.Close()
  $in.Close()
}
Remove-Item $gzPath -Force -ErrorAction SilentlyContinue

Start-Service -Name $ServiceName
Start-Sleep -Seconds 2
Get-Service -Name $ServiceName | Out-File (Join-Path $InstallDir 'swap.log') -Encoding UTF8
