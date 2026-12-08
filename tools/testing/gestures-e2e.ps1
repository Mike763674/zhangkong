# Injects two-finger gestures into the emulator (connected to the PC in mouse
# mode, PC pointer over the wheel-model test terminal) and reports, per
# gesture: the phone's decision (logcat), the host's scroll log line, and what
# the test terminal received (wheel rows, button presses).
param([string[]]$Only)
. (Join-Path $PSScriptRoot 'find-adb.ps1')
$sp = $PSScriptRoot
$model = "$env:TEMP\palmdesk-wheel-e2e.log"
$hostLog = 'C:\ProgramData\palmdesk\host.log'
$cases = [ordered]@{
  'A two hands, 2nd finger 150ms late, 1st already moving' = 'd 1 200 1700; m 150 1 200 1640; d 2 880 1650; m 60 1 200 1610; m 400 1 200 1010 2 880 1050; m 60 2 880 1000; u 1; u 2'
  'B two hands, slow 400px, stop, lift'                    = 'd 1 220 1500; w 40; d 2 860 1520; w 80; m 1500 1 220 1100 2 860 1120; w 250; u 2; w 30; u 1'
  'B2 two hands, slow 400px down, stop, lift'              = 'd 1 220 1100; w 40; d 2 860 1120; w 80; m 1500 1 220 1500 2 860 1520; w 250; u 2; w 30; u 1'
  'C fingers in a column, one lags 100ms'                  = 'd 1 540 1800; d 2 540 1300; w 50; m 100 1 540 1680; m 400 1 540 1180 2 540 800; m 100 2 540 680; u 1; u 2'
  'F hold 700ms, then 2nd finger, scroll'                  = 'd 1 300 1600; w 700; d 2 800 1600; w 30; m 400 1 300 1100 2 800 1100; u 1; u 2'
  'G two-finger tap'                                       = 'd 1 400 1400; d 2 700 1400; w 100; u 1; u 2'
  'D pinch apart'                                          = 'd 1 400 1200; d 2 680 1200; w 30; m 300 1 200 1200 2 880 1200; u 1; u 2'
  'E one finger still, other moves away'                   = 'd 1 300 1500; d 2 600 1200; w 30; m 400 2 900 900; w 50; u 2; u 1'
}
foreach ($name in $cases.Keys) {
  if ($Only -and -not ($Only | Where-Object { $name.StartsWith($_ + ' ') })) { continue }
  & $adb logcat -c
  $m0 = @(Get-Content $model -ErrorAction SilentlyContinue).Count
  $h0 = @(Get-Content $hostLog).Count
  $s = $cases[$name]
  & $adb shell "CLASSPATH=/data/local/tmp/inject.dex app_process / Inject '$s'" 2>&1 | Out-Null
  Start-Sleep -Milliseconds 2500
  $phone = (& $adb logcat -d -s palmdesk:I 2>&1 | Select-String 'two fingers' | ForEach-Object { ($_ -split 'two fingers: ')[1] }) -join ' | '
  $hostLines = (Get-Content $hostLog | Select-Object -Skip $h0 | Where-Object { $_ -match 'scroll:|ending|keyboard' } | ForEach-Object { ($_ -split '\] ', 2)[1] }) -join ' | '
  $rows = 0; $reports = 0; $buttons = @()
  foreach ($x in (Get-Content $model -ErrorAction SilentlyContinue | Select-Object -Skip $m0)) {
    $o = $x | ConvertFrom-Json
    if ($null -ne $o.rows) { $reports++; foreach ($r in $o.rows) { $rows += $r } } else { $buttons += "btn$($o.btn)$(if ($o.press) {'down'} else {'up'})" }
  }
  "== $name"
  "   phone: $(if ($phone) { $phone } else { '(no two-finger decision)' })"
  "   host:  $(if ($hostLines) { $hostLines } else { '-' })"
  "   app:   $reports wheel reports, $rows rows; buttons: $(if ($buttons) { $buttons -join ',' } else { 'none' })"
}

