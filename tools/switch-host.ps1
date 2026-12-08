# Puts build\host-next.exe in place of the installed host, safely: not while
# a phone is watching, the installed one kept beside it as .prevN (the next
# free number), and put back when the new one does not connect to the server,
# the virtual display does not come back or the swap itself fails; the task
# is started again whatever happens. The phone's app reconnects by itself
# when it is next in front.
#
#   tools\switch-host.ps1          swaps
#   tools\switch-host.ps1 -Check   only says what it would do
param(
    [string]$Next = (Join-Path $PSScriptRoot '..\build\host-next.exe'),
    [switch]$Check
)
$ErrorActionPreference = 'Stop'
$dir = Join-Path $env:ProgramFiles 'palmdesk'
$exe = Join-Path $dir 'palmdesk-host.exe'

# The host is built without a console: its output only comes through a pipe.
# It has 15 s to answer: it answers at once unless something holds its
# display lock (a display switch, a call into Explorer that hangs), and the
# exe asked before the swap or after putting the old one back can be one
# whose own request has no time limit.
function Get-HostStatus {
    $psi = [System.Diagnostics.ProcessStartInfo]::new($exe, 'status')
    $psi.UseShellExecute = $false
    $psi.RedirectStandardOutput = $true
    $psi.StandardOutputEncoding = [System.Text.Encoding]::UTF8
    try {
        $p = [System.Diagnostics.Process]::Start($psi)
        try {
            $out = $p.StandardOutput.ReadToEndAsync()
            if (-not $p.WaitForExit(15000)) { $p.Kill(); return $null }
            $t = $out.Result
        } finally { $p.Dispose() }
    } catch { return $null }
    if (-not $t.Trim()) { return $null }
    try { return $t | ConvertFrom-Json } catch { return $null }
}
function Get-VirtualDisplay {
    # (There can be two entries of the driver, one of them without a mode.)
    # Back means wider than 1024: Windows falls back to 1024x768 when the
    # driver gives no mode.
    $v = Get-CimInstance Win32_VideoController | Where-Object { $_.Name -like '*Virtual Display*' -and $_.CurrentHorizontalResolution -gt 1024 } | Select-Object -First 1
    if (-not $v) { return '' }
    return "$($v.CurrentHorizontalResolution)x$($v.CurrentVerticalResolution)"
}
function Stop-HostNow {
    Stop-ScheduledTask -TaskName 'palmdesk-host' -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 500
    Get-Process -Name 'palmdesk-host' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
    # Its exe can be replaced once the process is gone, which takes longer
    # than a moment when a thread is in the middle of a display switch. A
    # process that has been ended is still listed for a moment, and
    # Wait-Process comes back at once for one that has ended (2026-12-07:
    # the first real swap gave up on a host that was gone a moment later):
    # look until none is listed.
    $t = [System.Diagnostics.Stopwatch]::StartNew()
    while (Get-Process -Name 'palmdesk-host' -ErrorAction SilentlyContinue) {
        if ($t.Elapsed.TotalSeconds -ge 10) { throw 'the host did not exit within 10 seconds' }
        Start-Sleep -Milliseconds 100
    }
}
# Stops the host, puts $from in its place and starts the task again. The
# task is started whatever happens on the way (the old process slow to go,
# a copy that fails, Ctrl+C): a host left stopped keeps the PC out of reach
# until someone is in front of it.
function Set-Host([string]$from) {
    try {
        Stop-HostNow
        # The exe of a process that has just gone can stay in use for a
        # moment longer: a few tries before this counts as failed.
        for ($i = 1; ; $i++) {
            try { Copy-Item -LiteralPath $from -Destination $exe -Force; break }
            catch { if ($i -ge 5) { throw }; Start-Sleep -Milliseconds 400 }
        }
    } finally {
        Start-ScheduledTask -TaskName 'palmdesk-host'
    }
}
function Wait-HostUp {
    $t = [System.Diagnostics.Stopwatch]::StartNew()
    while ($t.Elapsed.TotalSeconds -lt 30) {
        Start-Sleep -Seconds 1
        $s = Get-HostStatus
        if ($s -and $s.connected) { return $s }
    }
    return $null
}

if (-not (Test-Path -LiteralPath $Next)) { Write-Output "no $Next"; exit 1 }
$n = 1
Get-ChildItem -LiteralPath $dir -Filter 'palmdesk-host.exe.prev*' | ForEach-Object {
    if ($_.Name -match '\.prev(\d+)$' -and [int]$Matches[1] -ge $n) { $n = [int]$Matches[1] + 1 }
}
$bak = "$exe.prev$n"
$st = Get-HostStatus
if (-not $st) { Write-Output 'the host gives no status: not touching it'; exit 1 }
Write-Output "now: connected=$($st.connected) session=$($st.session) watching=$($st.watching) display=$($st.display); virtual display $(Get-VirtualDisplay)"
if ($st.session -and $st.watching) { Write-Output 'a phone is watching: not now'; exit 2 }
if ($Check) { Write-Output "would keep the installed host as $bak and put $((Resolve-Path -LiteralPath $Next).Path) in its place"; exit 0 }

Copy-Item -LiteralPath $exe -Destination $bak
$up = $null
$vd = ''
try {
    Set-Host $Next
    $up = Wait-HostUp
    $vd = Get-VirtualDisplay
} catch {
    Write-Output "switching failed: $_"
}
if ($up -and $vd) {
    Write-Output "after: connected=$($up.connected) session=$($up.session) display=$($up.display); virtual display $vd"
    Write-Output "switched; the one before is $bak"
    exit 0
}
Write-Output "the new host did not come up (connected=$($up.connected), virtual display '$vd'): putting the old one back"
try {
    Set-Host $bak
} catch {
    $why = $_
    $now = 'which one is in place is not known'
    try { $now = if ((Get-FileHash -LiteralPath $exe).Hash -eq (Get-FileHash -LiteralPath $bak).Hash) { 'the old one is in place' } else { 'the new one is still in place' } } catch { }
    Write-Output "putting the old one back failed: $why ($now; the old one is kept as $bak)"
    exit 4
}
$up = Wait-HostUp
Write-Output "the old host is back: connected=$($up.connected); virtual display $(Get-VirtualDisplay)"
exit 3
