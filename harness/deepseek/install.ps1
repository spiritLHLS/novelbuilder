$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$pluginVersion = '2.1.5'

[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
$server = [Environment]::GetEnvironmentVariable('NOVELBUILDER_DSH_URL')
$token = [Environment]::GetEnvironmentVariable('NOVELBUILDER_DSH_TOKEN')
if ([string]::IsNullOrWhiteSpace($server) -or [string]::IsNullOrWhiteSpace($token)) {
  throw 'Use the complete command copied from the authenticated platform.'
}
$uri = [Uri]$server
if ($uri.Scheme -ne 'https' -or $uri.UserInfo -or $uri.Query -or $uri.Fragment -or $uri.AbsolutePath -ne '/') {
  throw 'A plain HTTPS platform origin is required.'
}
$server = $server.TrimEnd('/')
$headers = @{ Authorization = "Bearer $token" }
$root = Join-Path $env:LOCALAPPDATA 'NovelBuilderDSH'
New-Item -ItemType Directory -Force -Path $root | Out-Null
$temporary = Join-Path $root ([Guid]::NewGuid().ToString() + '.tgz')
try {
  $checksum = Invoke-RestMethod -Headers $headers -Uri "$server/harness/deepseek/native.sha256" -MaximumRedirection 0
  $expected = ($checksum.Trim() -split '\s+')[0].ToLowerInvariant()
  if ($expected -notmatch '^[a-f0-9]{64}$') { throw 'Invalid plugin checksum.' }
  Invoke-WebRequest -UseBasicParsing -Headers $headers -Uri "$server/harness/deepseek/native.tgz" -OutFile $temporary -MaximumRedirection 0
  $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $temporary).Hash.ToLowerInvariant()
  if ($actual -ne $expected) { throw 'Plugin checksum mismatch. Nothing was installed.' }
  $target = Join-Path $root ("dsh-plugin-novelbuilder-" + $pluginVersion + '-' + $expected.Substring(0, 12) + '.tgz')
  Move-Item -LiteralPath $temporary -Destination $target -Force
  Write-Host ("Native DeepSeek Harness plugin v" + $pluginVersion + ' downloaded and SHA-256 verified:')
  Write-Host $target
  Write-Host 'In DSH: Plugins -> Add -> Install third-party plugin. Paste the absolute package path above and select Install.'
  Write-Host 'Select Enable now when offered. Both the bundle and its Writing workspace component must be enabled.'
  Write-Host 'For an existing directory-based install (source ending in \pkg), remove that bundle in DSH first, then install this .tgz.'
  Write-Host 'After an update, fully quit and reopen DSH to load the new Host and Client code.'
  Write-Host "Check that Plugins shows v$pluginVersion and the component is Running, then open Writing workspace in the left sidebar."
  Write-Host 'The Electron desktop profile requires installation through its own UI.'
} finally {
  if (Test-Path -LiteralPath $temporary) { Remove-Item -LiteralPath $temporary -Force }
}
