# Walks the session screen on the emulator after a change to it: connects,
# opens each sheet, the shortcut rail, the keys at the edge and the keyboard,
# plays gestures over a test terminal on the PC (the pointer moves, a click, a
# right click, a scroll, a zoom, a drag), goes to the background and back,
# turns the PC's sound on and off, and ends the session. One line per check;
# the last line says how many failed.
#
# A click or a wheel turn goes wherever the PC's pointer is. Before each of
# them the window under the pointer must be the test terminal this script
# opened (see keyboard-e2e.ps1 for what happened without that), or the
# gestures are left out. Nothing here uses a key that would act on the PC's
# focused window: the keys at the edge and the rail are opened and looked at.
#
# It stops at once when the user's own phone connects: any phone but the
# emulator counts as the user's. Which one is the emulator has to be said:
# -Emulator and the first 6 or more characters of its id (palmdesk-host
# phones lists the ids), or the same in local.ps1 beside this script, which
# is not checked in:  $Emulator = '…'
# Unpairing gives a phone a new id (the emulator too: its walk unpairs), so
# say the new one after that: until then the emulator counts as the user's
# phone, and the script stops rather than end a session. (-UserPhone, which
# the script once wanted as well, is no longer needed: it is taken and
# ignored, as is a $UserPhone in local.ps1.)
param([string]$UserPhone = '', [string]$Emulator = '', [switch]$KeepSession)
$said = $Emulator
$local = Join-Path $PSScriptRoot 'local.ps1'
if (Test-Path $local) { . $local }
if ($said) { $Emulator = $said }
# The start of an id, and required: an empty one (or a wildcard, as it goes
# to -like) would match every phone, the user's too, and the script would
# not stop for them.
if ($Emulator -notmatch '^[0-9a-f]{6,32}$') { 'which phone is the emulator? -Emulator and the first 6 or more characters of its id (palmdesk-host phones lists them), or $Emulator in tools\testing\local.ps1 (see the top of this script)'; exit 1 }
. (Join-Path $PSScriptRoot 'find-adb.ps1')
$sp = $PSScriptRoot
$diag = Join-Path $env:ProgramFiles 'palmdesk\palmdesk-host.exe'
$hostLog = Join-Path $env:ProgramData 'palmdesk\host.log'
$model = "$env:TEMP\palmdesk-session-e2e.log"
$ui = "$env:TEMP\palmdesk-session-e2e.xml"
Add-Type -Namespace PD -Name W5 -MemberDefinition @'
[StructLayout(LayoutKind.Sequential)] public struct PT { public int X; public int Y; }
[DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr FindWindow(string c, string t);
[DllImport("user32.dll")] public static extern bool PostMessage(IntPtr h, uint m, IntPtr w, IntPtr l);
[DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr h, IntPtr a, int x, int y, int cx, int cy, uint f);
[DllImport("user32.dll")] public static extern IntPtr WindowFromPoint(PT p);
[DllImport("user32.dll")] public static extern IntPtr GetAncestor(IntPtr h, uint f);
[DllImport("user32.dll")] public static extern bool GetCursorPos(out PT p);
'@ -ErrorAction SilentlyContinue

$script:failed = 0
function Check($name, $ok, $detail = '') { if (-not $ok) { $script:failed++ }; "{0}  {1}{2}" -f $(if ($ok) { 'ok  ' } else { 'FAIL' }), $name, $(if ($detail) { "  [$detail]" } else { '' }) }
function Status { & $diag status 2>&1 | Out-String }
function Watching { (Status) -match '"watching":true' }
function LastPhone { $l = Get-Content $hostLog -Tail 800 | Select-String 'session \w+: phone (\w+)' | Select-Object -Last 1; if ($l) { $l.Matches[0].Groups[1].Value } else { '' } }
function UserThere { (Watching) -and -not ((LastPhone) -like "$Emulator*") }
function EmuOn { (Watching) -and ((LastPhone) -like "$Emulator*") }
function Dump { & $adb shell uiautomator dump /sdcard/ui.xml 2>&1 | Out-Null; & $adb pull /sdcard/ui.xml $ui 2>&1 | Out-Null; Get-Content $ui -Raw }
function Texts { [regex]::Matches((Dump), 'text="([^"]+)"') | ForEach-Object { $_.Groups[1].Value -replace '&#10;', '/' } }
function Tap($pattern) {
  $m = [regex]::Match((Dump), "text=`"$pattern`"[^>]*bounds=`"\[(\d+),(\d+)\]\[(\d+),(\d+)\]`"")
  if (-not $m.Success) { return $false }
  & $adb shell input tap (([int]$m.Groups[1].Value + [int]$m.Groups[3].Value) / 2) (([int]$m.Groups[2].Value + [int]$m.Groups[4].Value) / 2)
  return $true
}
function Dock($glyph) { $ok = Tap "$glyph&#10;[^`"]*"; Start-Sleep -Milliseconds 1200; $ok }
function Seen($pattern, $tries = 8) { foreach ($i in 1..$tries) { if (Texts | Where-Object { $_ -match $pattern }) { return $true }; Start-Sleep -Milliseconds 400 }; return $false }
function InSheet($label, $swipes = 7) { foreach ($i in 1..$swipes) { if (Tap $label) { return $true }; & $adb shell input swipe 540 1700 540 900 250; Start-Sleep -Milliseconds 600 }; return $false }
function HostSince($n0, $pattern) { @(Get-Content $hostLog | Select-Object -Skip $n0 | Where-Object { $_ -match $pattern }) }
function Lines($path) { @(Get-Content $path -ErrorAction SilentlyContinue).Count }
function Inject($s) { & $adb shell "CLASSPATH=/data/local/tmp/inject.dex app_process / Inject '$s'" 2>&1 | Out-Null }
function KbShown { [bool](& $adb shell dumpsys input_method | Select-String 'mInputShown=true') }
function Close-Test { $w = [PD.W5]::FindWindow([NullString]::Value, 'palmdesk-wheel-test'); if ($w -ne [IntPtr]::Zero) { [void][PD.W5]::PostMessage($w, 0x10, [IntPtr]::Zero, [IntPtr]::Zero); Start-Sleep -Seconds 1 } }
function Pointer { $p = New-Object PD.W5+PT; [void][PD.W5]::GetCursorPos([ref]$p); $p }
function Leave($why) { Close-Test; & $adb shell am force-stop com.palmdesk.app 2>&1 | Out-Null; $why }

if (UserThere) { "the user's phone is connected: not now"; return }
if (-not (& $adb shell 'ls /data/local/tmp/inject.dex' 2>&1 | Out-String).Contains('inject.dex')) { "no /data/local/tmp/inject.dex on the emulator (build it from Inject.java)"; return }

# ---------------------------------------------------------------- connecting
& $adb logcat -c
$h0 = Lines $hostLog
& $adb shell monkey -p com.palmdesk.app -c android.intent.category.LAUNCHER 1 2>&1 | Out-Null
Start-Sleep -Seconds 3
if (-not (EmuOn)) { if (-not (Tap '重新连接')) { [void](Tap '连接') } }
$on = $false; foreach ($i in 1..30) { Start-Sleep -Milliseconds 500; if (EmuOn) { $on = $true; break }; if (UserThere) { break } }
if (-not $on) { Leave "the emulator did not connect (the user's phone there: $(UserThere))"; return }
Start-Sleep -Seconds 3
Check 'connected' $true (HostSince $h0 'session \w+: phone' | Select-Object -Last 1 | ForEach-Object { ($_ -split 'connecting ')[1] })
Check 'the first picture was shown and the phone said so' ([bool](HostSince $h0 'phone: .*first picture')) ((HostSince $h0 'phone: .*connect \+\d+ms: first picture' | Select-Object -Last 1) -replace '^.*connect ', '')
Check 'the phone said how many pictures a second it asks for' ([bool](HostSince $h0 'phone: .*pictures a second: asking'))
Check 'the status line shows the path' (Seen '局域网直连|直连|中转|已连接' 4) ((Texts | Where-Object { $_ -match '直连|中转|已连接' } | Select-Object -First 1))

# -------------------------------------------------------------------- sheets
if (UserThere) { Leave 'the user came: stopped'; return }
[void](Dock '⊞')
Check 'apps sheet: the PC''s apps arrive' (Seen '^桌面$|^全部应用$' 12) "$(@(Texts).Count) texts"
[void](Tap '关闭'); Start-Sleep -Milliseconds 700
[void](Dock '❐')
Check 'windows sheet: the PC''s windows arrive' (Seen '点一下切到手机上|电脑上没有打开的窗口' 12)
Check 'windows sheet: the show-desktop key is there' (Seen '^显示桌面$' 2)
[void](Tap '关闭'); Start-Sleep -Milliseconds 700
[void](Dock '◐')
Check 'display sheet: opens with what it knows about the connection' (Seen '电脑屏幕 \d+×\d+' 6) ((Texts | Where-Object { $_ -match '电脑屏幕' } | Select-Object -First 1))
Check 'display sheet: the picture''s numbers come a second later' (Seen '帧/秒|画面静止' 8) ((Texts | Where-Object { $_ -match '帧/秒|画面静止' } | Select-Object -First 1))
$d0 = Lines $hostLog
Check 'display sheet: 刷新画面 is there' (InSheet '刷新画面')
Start-Sleep -Milliseconds 1500
Check 'display sheet: closed after 刷新画面' (-not (Seen '^清晰度$' 1))

# ------------------------------------------------- rail, side keys, keyboard
if (UserThere) { Leave 'the user came: stopped'; return }
[void](Dock '⌘')
Check 'shortcut rail: shows its keys' (Seen '^Ctrl$' 3)
[void](Dock '⌘')
Check 'shortcut rail: folds again' (-not (Seen '^Ctrl$' 1))
[void](Tap '›'); Start-Sleep -Milliseconds 700
Check 'keys at the edge: come out' (Seen '^粘贴$' 3)
[void](Tap '‹'); Start-Sleep -Milliseconds 700
Check 'keys at the edge: fold again' (-not (Seen '^粘贴$' 1))
[void](Dock '⌨')
Check 'keyboard key: the phone''s keyboard comes up' (KbShown)
if (KbShown) { & $adb shell input keyevent 4 2>&1 | Out-Null; Start-Sleep -Milliseconds 800 }
Check 'keyboard: goes away with back' (-not (KbShown))

# ------------------------------------------------------------------ gestures
if (UserThere) { Leave 'the user came: stopped'; return }
Close-Test
Start-Process wt.exe -ArgumentList @('-w', 'new', '--maximized', '--title', 'palmdesk-wheel-test', '"C:\Program Files\nodejs\node.exe"', "`"$sp\wheel-model.js`"", "`"$model`"", '600', 'lines')
Start-Sleep -Seconds 3
$h = [PD.W5]::FindWindow([NullString]::Value, 'palmdesk-wheel-test')
$rows = @{}
if ($h -ne [IntPtr]::Zero) {
  [void][PD.W5]::SetWindowPos($h, [IntPtr](-1), 0, 0, 0, 0, 0x0043) # topmost
  Start-Sleep -Milliseconds 500
  foreach ($l in ((& $diag selftest term 2>&1 | Out-String) -split "`r?`n")) { if ($l -match '^\s*(\d+) \{(-?\d+) (-?\d+) (-?\d+) (-?\d+)\} "(.*)"$') { $rows[[int]$Matches[1]] = @{ x = ([int]$Matches[2] + 200); y = ([int](([int]$Matches[3] + [int]$Matches[5]) / 2)); text = $Matches[6] } } }
}
$isTest = @($rows.Values | Where-Object { $_.text -match 'line\s+\d+' }).Count -gt 5
$mid = $rows[[int]($rows.Count / 2)]
# The pointer onto the middle of the test terminal; false unless it is on it.
function OnTest {
  if (-not $isTest -or $null -eq $mid) { return $false }
  & $diag selftest point $mid.x $mid.y 2>&1 | Out-Null
  Start-Sleep -Milliseconds 400
  return ([PD.W5]::GetAncestor([PD.W5]::WindowFromPoint((Pointer)), 2) -eq $h)
}
function ModelSince($n0) { @(Get-Content $model -ErrorAction SilentlyContinue | Select-Object -Skip $n0 | ForEach-Object { $_ | ConvertFrom-Json }) }
if (-not (OnTest)) {
  Check 'gestures: the test terminal is under the pointer' $false "$($rows.Count) rows read, its text seen: $isTest; gestures left out"
} else {
  $p0 = Pointer
  Inject 'd 1 300 1100; m 300 1 500 1300; u 1'; Start-Sleep -Milliseconds 600
  $p1 = Pointer
  Check 'one finger: the PC''s pointer moves' ($p1.X -ne $p0.X -or $p1.Y -ne $p0.Y) "by $($p1.X - $p0.X),$($p1.Y - $p0.Y)"

  if (OnTest) {
    $m0 = Lines $model
    & $adb shell input tap 540 1000; Start-Sleep -Milliseconds 900
    $b = ModelSince $m0 | Where-Object { $null -ne $_.btn }
    Check 'a tap: a left click on the PC' ([bool]($b | Where-Object { $_.btn -eq 0 -and $_.press })) "$(@($b).Count) button reports"
  }
  if (OnTest) {
    $m0 = Lines $model
    Inject 'd 1 400 1400; d 2 700 1400; w 100; u 1; u 2'; Start-Sleep -Milliseconds 900
    $b = ModelSince $m0 | Where-Object { $null -ne $_.btn }
    Check 'two fingers tapping: a right click' ([bool]($b | Where-Object { $_.btn -eq 2 -and $_.press })) "$(@($b).Count) button reports"
  }
  if (OnTest) {
    $m0 = Lines $model; $s0 = Lines $hostLog; & $adb logcat -c
    Inject 'd 1 220 1500; w 40; d 2 860 1520; w 80; m 600 1 220 1100 2 860 1120; w 250; u 2; w 30; u 1'; Start-Sleep -Milliseconds 2500
    $w = ModelSince $m0 | Where-Object { $null -ne $_.rows }
    $n = 0; foreach ($x in $w) { foreach ($r in $x.rows) { $n += $r } }
    Check 'two fingers moving: the terminal scrolls' (@($w).Count -gt 0) "$(@($w).Count) wheel reports, $n rows"
    Check 'two fingers moving: the phone called it a scroll' ([bool](& $adb logcat -d -s palmdesk:I 2>&1 | Select-String 'two fingers: scroll'))
    Check 'two fingers moving: the PC''s line about the scroll' ([bool](HostSince $s0 'scroll: ')) ((HostSince $s0 'scroll: ' | Select-Object -Last 1) -replace '^.*scroll: ', '' -replace ';.*$', '')
    # (The phone hands its lines over every ten seconds.)
    foreach ($i in 1..26) { if (HostSince $s0 'phone: .*scroll seen') { break }; Start-Sleep -Milliseconds 500 }
    Check 'two fingers moving: the phone''s record of the pictures' ([bool](HostSince $s0 'phone: .*scroll seen')) ((HostSince $s0 'scroll seen' | Select-Object -Last 1) -replace '^.*scroll seen: ', '' -replace ';.*$', '')
  }
  if (OnTest) {
    & $adb logcat -c
    Inject 'd 1 400 1200; d 2 680 1200; w 30; m 300 1 200 1200 2 880 1200; u 1; u 2'; Start-Sleep -Milliseconds 700
    Check 'two fingers apart: the phone called it a zoom' ([bool](& $adb logcat -d -s palmdesk:I 2>&1 | Select-String 'two fingers: zoom'))
    Inject 'd 1 200 1200; d 2 880 1200; w 30; m 300 1 400 1200 2 680 1200; u 1; u 2'; Start-Sleep -Milliseconds 700
  }
  if (OnTest) {
    $m0 = Lines $model
    Inject 'd 1 500 1300; w 800; m 400 1 600 1400; w 100; u 1'; Start-Sleep -Milliseconds 900
    $b = ModelSince $m0 | Where-Object { $null -ne $_.btn -and $_.btn -eq 0 }
    Check 'a long press and a move: the left button goes down, then up' ([bool]($b | Where-Object { $_.press }) -and [bool]($b | Where-Object { -not $_.press })) "$(@($b).Count) button reports"
  }
}
Close-Test

# ------------------------------------------------- background, sound, ending
if (UserThere) { Leave 'the user came: stopped'; return }
$b0 = Lines $hostLog
& $adb shell input keyevent KEYCODE_HOME; Start-Sleep -Seconds 3
& $adb shell monkey -p com.palmdesk.app -c android.intent.category.LAUNCHER 1 2>&1 | Out-Null; Start-Sleep -Seconds 4
Check 'to the background: the PC is told' ([bool](HostSince $b0 'app in the background'))
Check 'back in front: the PC is told, the session is the same' ([bool](HostSince $b0 'app back in front') -and (EmuOn) -and -not (HostSince $b0 'session \w+: phone'))

if (UserThere) { Leave 'the user came: stopped'; return }
$s0 = Lines $hostLog
[void](Dock '◐')
$found = InSheet '把电脑的声音传到手机（用手机的媒体音量）'
$snd = $false; foreach ($i in 1..30) { Start-Sleep -Milliseconds 500; if (HostSince $s0 'sound: on') { $snd = $true; break } }
Check 'sound on: the session connects again with a sound track' ($found -and $snd)
Start-Sleep -Seconds 2
$s1 = Lines $hostLog
[void](Dock '◐')
$found = InSheet '把电脑的声音传到手机（用手机的媒体音量）'
Start-Sleep -Seconds 2
Check 'sound off' ($found -and [bool](HostSince $s1 'sound: off'))
[void](Tap '关闭'); Start-Sleep -Milliseconds 700

if (-not $KeepSession) {
  $e0 = Lines $hostLog
  [void](Dock '✕')
  [void](Tap '结束'); Start-Sleep -Seconds 2
  Check 'ending: back on the first screen' (Seen '^连接$' 4)
  Check 'ending: the PC heard it' ([bool](HostSince $e0 'ended by the phone|ended by the user|session .* (ended|closed)')) ((HostSince $e0 'end' | Select-Object -Last 1) -replace '^\S+ \S+ \S+ ', '')
}
Check 'the app did not crash' (@(& $adb logcat -d -s AndroidRuntime:E 2>&1 | Select-String 'FATAL').Count -eq 0)
"$script:failed failed"
