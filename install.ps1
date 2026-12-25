# Windows installer for formal-gates.
#
# The bootstrap keeps installed releases and the native executable as regular
# copied files. No elevated symbolic-link privilege or Developer Mode is needed.

param(
  [string]$Version = $env:FORMAL_GATES_VERSION,
  [Alias("Host")]
  [string]$TargetHost = "claude",
  [ValidateSet("global","project")]
  [string]$Scope = "global",
  [string]$Project = "",
  [switch]$Force,
  [switch]$UpgradeRuns,
  [switch]$SkipHooks
)

$ErrorActionPreference = "Stop"
if (-not $Version) { throw "Specify a release with -Version or FORMAL_GATES_VERSION before downloading" }
$stagedLauncher = $false
$pendingUpgrade = $false

$repo = "DiracSea12/formal-gates"
$os = "windows"
$arch = "amd64"
if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -ne [System.Runtime.InteropServices.Architecture]::X64) {
  $arch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
}
$suffix = "$os-$arch"
if ($suffix -ne "windows-amd64") { throw "unsupported release platform: $suffix" }
$asset = "formal-gates-$suffix.exe"
$canary = "portable-canary-$suffix.json"
$checksums = "SHA256SUMS-$suffix.txt"

$tmp = Join-Path $env:TEMP ("formal-gates-" + [guid]::NewGuid().ToString())
[IO.Directory]::CreateDirectory($tmp) | Out-Null
try {
  $release = Invoke-RestMethod "https://api.github.com/repos/$repo/releases/tags/$Version"
  $assetUrl = ($release.assets | Where-Object { $_.name -eq $asset } | Select-Object -First 1).browser_download_url
  if (-not $assetUrl) { throw "missing release asset: $asset" }

  $sourceZip = Join-Path $tmp "source.zip"
  Invoke-WebRequest "https://api.github.com/repos/$repo/zipball/$Version" -OutFile $sourceZip
  Invoke-WebRequest $assetUrl -OutFile (Join-Path $tmp $asset)
  Invoke-WebRequest "https://github.com/$repo/releases/download/$Version/$canary" -OutFile (Join-Path $tmp $canary)
  Invoke-WebRequest "https://github.com/$repo/releases/download/$Version/$checksums" -OutFile (Join-Path $tmp $checksums)

  $lines = Get-Content -LiteralPath (Join-Path $tmp $checksums)
  foreach ($file in @($asset, $canary)) {
    $check = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $tmp $file)).Hash.ToLower() + "  " + $file
    if (-not ($lines -contains $check)) { throw "checksum validation failed: $file" }
  }

  $sourceRoot = Join-Path $tmp "source"
  Expand-Archive -LiteralPath $sourceZip -DestinationPath $sourceRoot -Force
  $sourceDir = Get-ChildItem -LiteralPath $sourceRoot -Directory | Select-Object -First 1
  if (-not $sourceDir) { throw "failed to unpack source zip" }
  [IO.Directory]::CreateDirectory((Join-Path $sourceDir.FullName "bin")) | Out-Null
  $candidate = Join-Path $sourceDir.FullName "bin\formal-gates.exe"
  Copy-Item -LiteralPath (Join-Path $tmp $asset) -Destination $candidate -Force
  Remove-Item -LiteralPath $sourceZip, (Join-Path $tmp $asset), (Join-Path $tmp $canary), (Join-Path $tmp $checksums) -Force

  $installRoot = Join-Path $env:LOCALAPPDATA "formal-gates\releases\$($Version.TrimStart('v'))-$suffix"
  if ($Scope -eq "project" -and -not $Project) { throw "--project is required when --scope project is used" }
  $targetArgs = @("--host", $TargetHost, "--scope", $Scope)
  if ($Project) { $targetArgs += @("--project", $Project) }
  $consoleEncoding = [Console]::OutputEncoding
  try {
    [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
    $formalBinary = & $candidate install --print-launcher @targetArgs
  }
  finally {
    [Console]::OutputEncoding = $consoleEncoding
  }
  if ($LASTEXITCODE -ne 0 -or -not $formalBinary) { throw "release $Version did not resolve the stable launcher for this installer" }
  # Native install owns launcher replacement in its journal. The script stages
  # a verified binary only at an empty stable path for the first installation.
  [IO.Directory]::CreateDirectory([IO.Path]::GetDirectoryName($formalBinary)) | Out-Null
  if ((Test-Path -LiteralPath $formalBinary) -and -not $Force -and
      (Get-FileHash -Algorithm SHA256 -LiteralPath $formalBinary).Hash -ne (Get-FileHash -Algorithm SHA256 -LiteralPath $candidate).Hash) {
    throw "stable launcher differs from the verified release; re-run with -Force to upgrade"
  }
  if (-not (Test-Path -LiteralPath $formalBinary)) {
    Copy-Item -LiteralPath $candidate -Destination $formalBinary -Force
    $stagedLauncher = $true
  }
  $args = @("install", "--source", $sourceDir.FullName, "--release-root", $installRoot, "--binary-target", $formalBinary) + $targetArgs
  if ($Force) { $args += "--force" }
  if ($UpgradeRuns) { $args += "--upgrade-runs" }
  if ($SkipHooks) { $args += "--skip-hooks" }
  $installOwner = $formalBinary
  if ($Force -and -not $stagedLauncher) {
    # The verified release binary owns its embedded host payload. Its native
    # transaction snapshots the existing launcher before any replacement.
    $installOwner = $candidate
  }
  if ($UpgradeRuns) {
    & $installOwner @args | Tee-Object -Variable installOutput
  } else {
    & $installOwner @args
  }
  if ($LASTEXITCODE -ne 0) {
    throw "formal-gates install failed with exit code $LASTEXITCODE"
  }
  # This top-level field identifies the original candidate still awaiting a decision.
  if ($UpgradeRuns -and ($installOutput -cmatch '^  "installationCandidate": [1-9][0-9]*,?$')) {
    $pendingUpgrade = $true
    return
  }
  $stagedLauncher = $false
}
finally {
  if ($stagedLauncher -and (Test-Path -LiteralPath $formalBinary)) {
    Remove-Item -LiteralPath $formalBinary -Force
  }
  if (-not $pendingUpgrade) {
    Remove-Item -LiteralPath $tmp -Recurse -Force
  }
}
