$ErrorActionPreference = 'Stop'
$source = Join-Path $env:USERPROFILE '.codex'
$state = Join-Path $env:LOCALAPPDATA 'AgentsView-DeviceSync'
if (-not $env:AV_UPLOAD_HOST -or -not $env:AV_UPLOADER) { throw 'Device upload destination is not configured.' }
$sections = @('sessions','archived_sessions') | Where-Object { Test-Path -LiteralPath (Join-Path $source $_) -PathType Container }
if (-not $sections) { exit 75 }
$env:PATH = "$state\transport;C:\cygwin64\bin;$env:PATH"
$path = (& 'C:\cygwin64\bin\cygpath.exe' -u $state).Trim()
$shell = "$path/transport/ssh.exe -F /dev/null -i $path/device_key -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=$path/known_hosts"
Set-Location -LiteralPath $source
& 'C:\cygwin64\bin\rsync.exe' -rt --no-links '--chmod=Du=rwx,Dg=rx,Do=,Fu=rw,Fg=r,Fo=' --timeout=300 '--include=*/' '--include=rollout-*.jsonl' '--include=rollout-*.jsonl.zst' '--exclude=*' -e $shell -- @sections "$($env:AV_UPLOADER)@$($env:AV_UPLOAD_HOST):."
exit $LASTEXITCODE
