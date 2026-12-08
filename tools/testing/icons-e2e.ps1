# The desktop icons on the phone's screens, end to end against the installed
# host, with the simulated phone (build\phonetest.exe): the unfolded screen,
# another scaling on it, back, the folded screen at another scaling, the
# unfolded one turned, and the end of the session. After each step the
# host's log must say how it arranged the icons, none may lie off screen,
# and at the end they must be as they were. One line per check; the last
# line says how many failed.
#
# A session of the simulated phone takes the PC from whoever has it. On
# 2026-12-06 a step that began one second after the user's phone had come
# back replaced their session ("已在别处连接"), though it had looked for them
# first. So nothing is begun while the user's phone has a session at all,
# watching or waiting (a waiting one means they were here within the last
# ten minutes and come back): run this when they are away.
#
# The two screens: -Unfolded and -Folded, width and height each, or the same
# in local.ps1 beside this script, which is not checked in:
#   $Unfolded = 2200, 3000;  $Folded = 1100, 2300
# Without them the sizes below are used, which are no phone's in particular.
# A size the PC's display has not had before is added to its list, and the
# driver is loaded again for it once; with the sizes of the phone that is
# used with this PC nothing is added.
param([int[]]$Unfolded = @(), [int[]]$Folded = @())
$ErrorActionPreference = 'Stop'
$saidU, $saidF = $Unfolded, $Folded
$local = Join-Path $PSScriptRoot 'local.ps1'
if (Test-Path $local) { . $local }
if (@($saidU).Count) { $Unfolded = $saidU }
if (@($saidF).Count) { $Folded = $saidF }
if (@($Unfolded).Count -ne 2) { $Unfolded = 2200, 3000 }
if (@($Folded).Count -ne 2) { $Folded = 1100, 2300 }
$uw, $uh, $fw, $fh = "$($Unfolded[0])", "$($Unfolded[1])", "$($Folded[0])", "$($Folded[1])"
$exe = Join-Path $env:ProgramFiles 'palmdesk\palmdesk-host.exe'
$pt = Join-Path $PSScriptRoot '..\..\build\phonetest.exe'
$log = Join-Path $env:ProgramData 'palmdesk\host.log'
$dir = Join-Path $env:TEMP ('palmdesk-icons-e2e-' + (Get-Date -Format 'HHmmss'))

$script:failed = 0
function Check($name, $ok, $detail = '') { if (-not $ok) { $script:failed++ }; "{0}  {1}{2}" -f $(if ($ok) { 'ok  ' } else { 'FAIL' }), $name, $(if ($detail) { "  [$detail]" } else { '' }) }
# The host is built without a console: its output only comes through a pipe.
function Get-HostStatus { $t = (& $exe status | Out-String); if (-not $t.Trim()) { throw 'the host gives no status' }; $t | ConvertFrom-Json }
# The user's phone has a session (theirs begin with p, the test phone's with t).
function Test-UserThere { $s = Get-HostStatus; return [bool]($s.session -and $s.session.StartsWith('p')) }
function Get-LogLines { @(Get-Content -LiteralPath $log -Encoding UTF8) }
function Get-Look { ((& $exe selftest desktop | Out-String) -split "`n" | Where-Object { $_ -match 'icons, mode' } | Select-Object -First 1) }

if (-not (Test-Path -LiteralPath $pt)) { "no $pt (go build -o build\phonetest.exe ./cmd/phonetest)"; exit 1 }
if (Test-UserThere) { "the user's phone has a session: not now"; exit 2 }
$before = Get-Look
if ($before -notmatch 'mode (\d+) size (\d+), grid (\d+x\d+)') { "selftest desktop says nothing: $before"; exit 1 }
$was = $Matches[0]

New-Item -ItemType Directory -Force $dir | Out-Null
$p = (& $exe pair | Out-String)
if ($p -notmatch '(\d{9})') { "no pairing code in: $p"; exit 1 }
$o = (& $pt -dir $dir -code $Matches[1] -pair-only 2>&1 | Out-String)
if ($o -notmatch 'this test phone: (\w+)') { "pairing failed: $o"; exit 1 }
$id = $Matches[1]

$script:go = $true
function Step([string]$name, [string[]]$phoneArgs) {
    if (-not $script:go) { return }
    if (Test-UserThere) { $script:go = $false; "the user's phone has come: stopping before '$name'"; return }
    $from = (Get-LogLines).Count
    $out = (& $pt -dir $dir @phoneArgs -v 8 -t 8 2>&1 | Out-String)
    $all = Get-LogLines
    $new = if ($all.Count -gt $from) { $all[$from..($all.Count - 1)] } else { @() }
    if ($new | Where-Object { $_ -match 'session p\w+: phone ' }) { $script:go = $false; "the user's phone came during '$name': stopping" ; return }
    $fit = $new | Where-Object { $_ -match 'desktop icons(, again)?: \d+ icons' } | Select-Object -Last 1
    Check "${name}: the phone got pictures" ($out -match 'first video packet')
    Check "${name}: the icons were arranged" ([bool]$fit) ($fit -replace '^.*desktop icons', 'desktop icons')
    Check "${name}: all fit" ($fit -match ' fit at size \d+, ')
    Check "${name}: none off screen, by the log" ($fit -match '[ (]0 off screen')
    $look = Get-Look
    Check "${name}: none off screen or on another, looked at afterwards" ($look -match ', 0 off screen, 0 sharing') ($look.Trim())
}
Step "unfolded ${uw}x$uh at 175%" @('-w', $uw, '-h', $uh, '-scale', '175')
Step 'unfolded, scaling 200%' @('-w', $uw, '-h', $uh, '-scale', '200')
Step 'unfolded, scaling 175% again' @('-w', $uw, '-h', $uh, '-scale', '175')
Step "folded ${fw}x$fh at 150%" @('-w', $fw, '-h', $fh, '-scale', '150')
Step "unfolded, turned: ${uh}x$uw at 175%" @('-w', $uh, '-h', $uw, '-scale', '175')

# The end: the display back to idle and the icons as they were, unless the
# user's phone has come meanwhile (then the end is theirs).
if (Test-UserThere) {
    "the user's phone is there now: the end of the session is left to it"
} else {
    $from = (Get-LogLines).Count
    & $exe disconnect | Out-Null
    Start-Sleep -Seconds 4
    $all = Get-LogLines
    $new = if ($all.Count -gt $from) { $all[$from..($all.Count - 1)] } else { @() }
    Check 'ended: the icons were put back' ([bool]($new | Where-Object { $_ -match 'desktop icons: restored \d+ positions' }))
    $look = Get-Look
    Check 'ended: size and grid as before' ($look.Contains($was)) ("before: $was; now: " + $look.Trim())
}
& $exe forget $id | Out-Null
"forgot the test phone $id (its key is in $dir)"
if ($script:failed) { "$($script:failed) FAILED" } else { 'all passed' }
exit $script:failed
