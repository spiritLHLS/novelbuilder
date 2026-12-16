export function harnessInstallCommand(origin: string): string {
  const quoted = `'${origin.replace(/'/g, "''")}'`
  // Ask for credentials at execution time; never place the browser's bearer
  // token or a password in clipboard text or PowerShell history.
  return `& { $ErrorActionPreference='Stop'; $b=${quoted}; $c=Get-Credential -Message 'Platform sign-in'; if (!$c) { return }; $a=$null; try { $j=@{username=$c.UserName;password=$c.GetNetworkCredential().Password}|ConvertTo-Json -Compress; $a=Invoke-RestMethod -Method Post -Uri "$b/api/auth/login" -ContentType 'application/json' -Body $j -MaximumRedirection 0; $env:NOVELBUILDER_DSH_URL=$b; $env:NOVELBUILDER_DSH_TOKEN=$a.token; $s=Invoke-RestMethod -Headers @{Authorization="Bearer $($a.token)"} -Uri "$b/harness/deepseek/install.ps1" -MaximumRedirection 0; & ([scriptblock]::Create($s)) } finally { if ($a -and $a.token) { try { Invoke-RestMethod -Method Post -Headers @{Authorization="Bearer $($a.token)"} -Uri "$b/api/auth/logout" -MaximumRedirection 0 | Out-Null } catch {} }; Remove-Item Env:NOVELBUILDER_DSH_TOKEN,Env:NOVELBUILDER_DSH_URL -ErrorAction SilentlyContinue; $j=$null; $c=$null; $a=$null } }`
}
