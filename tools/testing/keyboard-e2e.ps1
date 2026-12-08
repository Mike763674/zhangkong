# Opens the test terminal with a layout (cc: an input box like Claude Code's,
# usage: a usage panel instead), then clicks chosen rows from the emulator in
# mouse mode (PC pointer put on the row, a tap on the phone clicks there) and
# reports whether the host asked for the keyboard and whether the phone's
# keyboard came up.
#
# A click goes wherever the PC's pointer is, so nothing is tapped unless the
# test window's rows could be read and the window under the pointer is the
# test window: on 2026-12-06 this script read no rows (the host's output was
# not captured: it is a windowless program now and must be piped) and its
# taps landed in the terminal the user was working in.
param([string]$Layout = 'cc')
. (Join-Path $PSScriptRoot 'find-adb.ps1')
$sp = $PSScriptRoot
$diag = Join-Path $env:ProgramFiles 'palmdesk\palmdesk-host.exe'
$hostLog = Join-Path $env:ProgramData 'palmdesk\host.log'
Add-Type -Namespace PD -Name W4 -MemberDefinition @'
[StructLayout(LayoutKind.Sequential)] public struct PT { public int X; public int Y; }
[DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr FindWindow(string c, string t);
[DllImport("user32.dll")] public static extern bool PostMessage(IntPtr h, uint m, IntPtr w, IntPtr l);
[DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr h, IntPtr a, int x, int y, int cx, int cy, uint f);
[DllImport("user32.dll")] public static extern IntPtr WindowFromPoint(PT p);
[DllImport("user32.dll")] public static extern IntPtr GetAncestor(IntPtr h, uint f);
[DllImport("user32.dll")] public static extern bool GetCursorPos(out PT p);
[DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern int GetClassName(IntPtr h, System.Text.StringBuilder s, int n);
[DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern int GetWindowText(IntPtr h, System.Text.StringBuilder s, int n);
'@ -ErrorAction SilentlyContinue
function What($w) { $c = New-Object System.Text.StringBuilder 200; $t = New-Object System.Text.StringBuilder 200; [void][PD.W4]::GetClassName($w, $c, 200); [void][PD.W4]::GetWindowText($w, $t, 200); "$($c.ToString()) '$($t.ToString())'" }
function Close-Test { $w = [PD.W4]::FindWindow([NullString]::Value, 'palmdesk-wheel-test'); if ($w -ne [IntPtr]::Zero) { [void][PD.W4]::PostMessage($w, 0x10, [IntPtr]::Zero, [IntPtr]::Zero); Start-Sleep -Seconds 1 } }
Close-Test
Start-Process wt.exe -ArgumentList @('-w', 'new', '--maximized', '--title', 'palmdesk-wheel-test', '"C:\Program Files\nodejs\node.exe"', "`"$sp\wheel-model.js`"", "`"$env:TEMP\palmdesk-kbd-e2e.log`"", '600', $Layout)
Start-Sleep -Seconds 3
$h = [PD.W4]::FindWindow([NullString]::Value, 'palmdesk-wheel-test')
if ($h -eq [IntPtr]::Zero) { "the test window did not open: nothing is clicked"; return }
[void][PD.W4]::SetWindowPos($h, [IntPtr](-1), 0, 0, 0, 0, 0x0043) # topmost
Start-Sleep -Milliseconds 500
$term = (& $diag selftest term 2>&1 | Out-String) -split "`r?`n"
$rows = @{}
foreach ($l in $term) { if ($l -match '^\s*(\d+) \{(-?\d+) (-?\d+) (-?\d+) (-?\d+)\} "(.*)"$') { $rows[[int]$Matches[1]] = @{ x = ([int]$Matches[2] + 200); y = ([int](([int]$Matches[3] + [int]$Matches[5]) / 2)); text = $Matches[6] } } }
$term | Where-Object { $_ -match '^caret|a click asks' }
$n = $rows.Count
$isTest = ($rows.Values | Where-Object { $_.text -match 'line\s+\d+|test status line|Current session' } | Measure-Object).Count -gt 0
if ($n -lt 10 -or -not $isTest) { "the test window's rows could not be read ($n rows, its text seen: $isTest): nothing is clicked"; Close-Test; return }
if ($Layout -eq 'cc') {
  $targets = [ordered]@{ 'input row ("> ")' = $n - 3; 'rule above the input' = $n - 4; 'rule below the input' = $n - 2; 'status line' = $n - 1; 'conversation' = 5; 'blank row above the box' = $n - 5 }
} else {
  $targets = [ordered]@{ 'stats bar "11% used"' = $n - 6; '"Current session"' = $n - 7; '"Resets 5pm"' = $n - 5; '"Esc to cancel"' = $n - 1; 'row where the input was' = $n - 3 }
}
foreach ($name in $targets.Keys) {
  $r = $rows[$targets[$name]]
  if ($null -eq $r) { "== ${name}: no such row, skipped"; continue }
  # Make sure the phone keyboard is down (back hides it when it is up).
  if ((& $adb shell dumpsys input_method | Select-String 'mInputShown=true')) { & $adb shell input keyevent 4 2>&1 | Out-Null; Start-Sleep -Milliseconds 600 }
  $kb0 = (& $adb shell dumpsys input_method | Select-String 'mInputShown=(\w+)' | ForEach-Object { $_.Matches[0].Groups[1].Value } | Select-Object -First 1)
  $h0 = @(Get-Content $hostLog).Count
  & $diag selftest point $r.x $r.y 2>&1 | Out-Null
  Start-Sleep -Milliseconds 400
  $p = New-Object PD.W4+PT; [void][PD.W4]::GetCursorPos([ref]$p)
  # (This process sees scaled coordinates, the host's are physical pixels:
  # what is compared is the window under the pointer, not the numbers.)
  $under = [PD.W4]::GetAncestor([PD.W4]::WindowFromPoint($p), 2)
  if ($under -ne $h) {
    "== ${name}: the pointer is not on the test window (at $($p.X),$($p.Y), over $(What $under); the test window is $(if ([PD.W4]::FindWindow([NullString]::Value, 'palmdesk-wheel-test') -eq $h) { 'still there' } else { 'gone' })): not clicked, stopping"; break
  }
  & $adb shell input tap 540 300
  Start-Sleep -Milliseconds 1300
  $kb = (& $adb shell dumpsys input_method | Select-String 'mInputShown=(\w+)' | ForEach-Object { $_.Matches[0].Groups[1].Value } | Select-Object -First 1)
  $log = (Get-Content $hostLog | Select-Object -Skip $h0 | Where-Object { $_ -match 'keyboard:' } | ForEach-Object { ($_ -split 'keyboard: ', 2)[1] }) -join ' | '
  "== row $($targets[$name]) $name  [$($r.text.Trim())]"
  "   host: $(if ($log) { $log } else { '-' })"
  "   phone keyboard: before $kb0, after $kb"
}
if ((& $adb shell dumpsys input_method | Select-String 'mInputShown=true')) { & $adb shell input keyevent 4 2>&1 | Out-Null }
